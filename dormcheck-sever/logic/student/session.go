package student

import (
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"dormcheck/utils"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type studentSessionLock struct {
	mu   sync.Mutex
	refs int
}

var studentSessionLocks = struct {
	sync.Mutex
	locks map[string]*studentSessionLock
}{
	locks: make(map[string]*studentSessionLock),
}

// LockStudentSession serializes session refreshes for one student across all
// workers. The returned function must be called to release the lock.
func LockStudentSession(stuID string) func() {
	studentSessionLocks.Lock()
	entry := studentSessionLocks.locks[stuID]
	if entry == nil {
		entry = &studentSessionLock{}
		studentSessionLocks.locks[stuID] = entry
	}
	entry.refs++
	studentSessionLocks.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		studentSessionLocks.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(studentSessionLocks.locks, stuID)
		}
		studentSessionLocks.Unlock()
	}
}

// Limit concurrent on-demand school logins so expired sessions detected by a
// task batch do not create a burst against the upstream platform.
var onDemandLoginSlots = make(chan struct{}, 4)

var sessionLoginHealth struct {
	sync.Mutex
	failures int
	until    time.Time
}

func checkSessionLoginHealth(now time.Time) error {
	sessionLoginHealth.Lock()
	defer sessionLoginHealth.Unlock()
	if now.Before(sessionLoginHealth.until) {
		return fmt.Errorf("%w，请稍后再试", schoollogin.ErrPlatformTemporary)
	}
	return nil
}

func recordSessionLoginHealth(err error, now time.Time) {
	sessionLoginHealth.Lock()
	defer sessionLoginHealth.Unlock()
	if errors.Is(err, schoollogin.ErrPlatformTemporary) {
		sessionLoginHealth.failures++
		if sessionLoginHealth.failures >= 2 {
			sessionLoginHealth.until = now.Add(2 * time.Minute)
		}
	} else if err == nil {
		sessionLoginHealth.failures = 0
		sessionLoginHealth.until = time.Time{}
	}
}

func acquireOnDemandLoginSlot() func() {
	onDemandLoginSlots <- struct{}{}
	return func() { <-onDemandLoginSlots }
}

// RefreshStudentSession logs in again with the stored password after the
// school platform rejects the saved session. staleCookies is the cookie string
// used by the failed request. If another worker has already refreshed the
// session, the newer stored cookie is reused without logging in again.
func RefreshStudentSession(stuID, staleCookies string) ([]*http.Cookie, error) {
	unlock := LockStudentSession(stuID)
	defer unlock()
	return refreshStudentSessionLocked(stuID, staleCookies)
}

func refreshStudentSessionLocked(stuID, staleCookies string) ([]*http.Cookie, error) {
	return refreshStudentSessionWithLogin(stuID, staleCookies, LoginWithoutBind)
}

// RefreshStudentSessionOnce lets a paced administrative batch reuse exactly
// the same locks, failure classification and conditional persistence while
// owning its own retry schedule.
func RefreshStudentSessionOnce(stuID, staleCookies string) ([]*http.Cookie, error) {
	unlock := LockStudentSession(stuID)
	defer unlock()
	return refreshStudentSessionWithLogin(stuID, staleCookies, LoginWithoutBindOnce)
}

func refreshStudentSessionWithLogin(stuID, staleCookies string, login func(string, string) ([]*http.Cookie, error)) ([]*http.Cookie, error) {
	current, err := database.GetStudentByStuID(stuID)
	if err != nil {
		return nil, fmt.Errorf("读取学生信息失败: %w", err)
	}
	if current.AuthStatus == "locked" {
		return nil, errors.New("学生账号连续三天认证失败，任务已锁定；请更新密码并重新验证绑定")
	}
	if err := EnsureStudentNotBanned(stuID); err != nil {
		return nil, err
	}
	if err := EnsureStudentHasEligibleBinding(stuID); err != nil {
		return nil, err
	}

	// Another task may have refreshed the session while this request was in
	// flight. Reuse its result instead of submitting a second login.
	if current.Cookies != "" && current.Cookies != staleCookies {
		cookies, err := utils.DeserializeCookies(current.Cookies)
		if err == nil && len(cookies) > 0 {
			log.Printf("♻️ 学号 %s 会话已由其他任务刷新，复用最新 Cookie", stuID)
			return cookies, nil
		}
	}

	if strings.TrimSpace(current.Password) == "" {
		return nil, errors.New("学生账号缺少保存的密码，无法自动重新登录")
	}
	// A confirmed credential error cannot be repaired by repeatedly submitting
	// the same saved password. User re-verification bypasses this path and can
	// clear the error immediately; automatic attempts resume on the next day.
	now := time.Now()
	if current.AuthLastFailureAt != nil &&
		current.AuthLastFailureAt.In(now.Location()).Format("2006-01-02") == now.Format("2006-01-02") {
		return nil, errors.New("学生账号验证失败，请更新绑定信息")
	}
	// Share failed refresh results as well as successful ones. Otherwise every
	// waiting task would repeat the same captcha/login after obtaining the lock.
	if current.CookieRefreshFailedAt != nil && now.Sub(*current.CookieRefreshFailedAt) < 2*time.Minute {
		return nil, fmt.Errorf("%w，请稍后再试", schoollogin.ErrPlatformTemporary)
	}

	release := acquireOnDemandLoginSlot()
	defer release()
	if err := checkSessionLoginHealth(time.Now()); err != nil {
		return nil, err
	}
	cookies, loginErr := login(current.StuID, current.Password)
	recordSessionLoginHealth(loginErr, time.Now())
	if loginErr != nil || len(cookies) == 0 {
		failureMessage := "微学工登录未返回 Cookie"
		if loginErr != nil {
			failureMessage = loginErr.Error()
		}
		log.Printf("⚠️ 自动重新登录失败: 学号=%s，错误=%s", stuID, failureMessage)
		now := time.Now()
		if result := database.DB.Model(&database.Student{}).
			Where("stu_id = ? AND last_login <= ? AND password = ?", stuID, current.LastLogin, current.Password).
			Update("cookie_refresh_failed_at", now); result.Error != nil {
			log.Printf("记录会话刷新失败时间失败: 学号=%s，错误=%v", stuID, result.Error)
		}
		if IsStudentCredentialFailure(failureMessage) {
			shouldNotify, locked := RecordStudentCredentialFailure(*current, failureMessage)
			if locked {
				failureMessage += "；连续三天认证失败，已停止自动刷新并锁定全部任务。请更新密码并重新验证绑定，验证通过后才可恢复。"
			}
			if shouldNotify {
				SendStudentCredentialFailureNotice(*current, failureMessage)
			}
		}
		if loginErr != nil {
			return nil, fmt.Errorf("学生会话恢复失败: %w", loginErr)
		}
		return nil, errors.New(failureMessage)
	}

	serialized := utils.SerializeCookies(cookies)
	result := database.DB.Model(&database.Student{}).
		Where("stu_id = ? AND cookies = ? AND password = ? AND auth_status <> ?", stuID, current.Cookies, current.Password, "locked").
		Updates(map[string]interface{}{
			"cookies":                  serialized,
			"last_login":               time.Now(),
			"auth_status":              "valid",
			"cookie_refresh_failed_at": nil,
			"auth_failed_at":           nil,
			"auth_error":               "",
			"auth_notice_sent_at":      nil,
			"auth_failure_days":        0,
			"auth_last_failure_at":     nil,
			"auth_notice_count":        0,
		})
	if result.Error != nil {
		return nil, fmt.Errorf("保存自动重新登录结果失败: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		latest, loadErr := database.GetStudentByStuID(stuID)
		if loadErr != nil {
			return nil, fmt.Errorf("读取刷新后的学生信息失败: %w", loadErr)
		}
		if latest.AuthStatus == "locked" {
			return nil, errors.New("学生账号连续三天认证失败，任务已锁定；请更新密码并重新验证绑定")
		}
		if latest.Cookies != "" && latest.Cookies != current.Cookies {
			if latestCookies, err := utils.DeserializeCookies(latest.Cookies); err == nil && len(latestCookies) > 0 {
				return latestCookies, nil
			}
		}
		return nil, errors.New("保存自动重新登录结果失败：学生信息已被并发更新")
	}

	log.Printf("✅ 学号 %s 会话已自动重新登录并更新 Cookie", stuID)
	RestoreTasksAfterStudentReverification(stuID)
	return cookies, nil
}

// IsStudentCredentialFailure distinguishes wrong passwords from temporary
// CAPTCHA, AI or network failures. Only credential failures count toward lock.
func IsStudentCredentialFailure(message string) bool {
	message = strings.ToLower(message)
	for _, keyword := range []string{
		"用户名或密码错误", "用户名或者密码错误", "账号或密码错误", "账户或密码错误", "用户不存在或密码错误",
		"密码错误", "密码不正确", "密码已过期", "密码过期", "密码过于简单", "账号不存在", "账户不存在", "用户不存在",
		"账号已锁定", "账户已锁定", "incorrect password", "invalid password", "incorrect username or password", "user does not exist",
	} {
		if strings.Contains(message, strings.ToLower(keyword)) {
			return true
		}
	}
	return false
}

// RecordStudentCredentialFailure only counts distinct consecutive calendar days
// with confirmed credential failures. Lock the student row to serialize failures
// with successful re-binding.
func RecordStudentCredentialFailure(stu database.Student, failureMessage string) (shouldNotify, locked bool) {
	now := time.Now()
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		var current database.Student
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, "stu_id = ?", stu.StuID).Error; err != nil {
			return err
		}
		if current.LastLogin.After(stu.LastLogin) || current.AuthStatus == "locked" {
			return nil
		}
		days, freshDay := CredentialFailureDays(now, current.AuthLastFailureAt, current.AuthFailureDays)
		if days == 1 && freshDay {
			current.AuthFailedAt = &now
		}
		current.AuthFailureDays = days
		current.AuthLastFailureAt = &now
		current.AuthError = failureMessage
		locked = days >= 3
		shouldNotify = freshDay && current.AuthNoticeCount < 3 &&
			(current.AuthNoticeSentAt == nil || current.AuthNoticeSentAt.In(now.Location()).Format("2006-01-02") != now.Format("2006-01-02"))
		if shouldNotify {
			current.AuthNoticeSentAt = &now
			current.AuthNoticeCount++
		}
		current.AuthStatus = "invalid"
		if locked {
			current.AuthStatus = "locked"
		}
		if err := tx.Save(&current).Error; err != nil {
			return err
		}
		if locked {
			return tx.Model(&database.Task{}).Where("stu_id = ? AND enabled = TRUE", stu.StuID).
				Updates(map[string]interface{}{"enabled": false, "auth_auto_paused": true}).Error
		}
		return nil
	})
	if err != nil {
		log.Printf("保存学生账号异常状态失败: %s: %v", stu.StuID, err)
		return false, false
	}
	return shouldNotify, locked
}

func CredentialFailureDays(now time.Time, previous *time.Time, days int) (int, bool) {
	if previous != nil {
		last := previous.In(now.Location()).Format("2006-01-02")
		if last == now.Format("2006-01-02") {
			return days, false
		}
		if last == now.AddDate(0, 0, -1).Format("2006-01-02") && days > 0 {
			return days + 1, true
		}
	}
	return 1, true
}

func SendStudentCredentialFailureNotice(stu database.Student, failureMessage string) {
	var bindings []database.UserStudent
	if err := database.DB.Where("stu_id = ?", stu.StuID).Find(&bindings).Error; err != nil {
		log.Printf("查询失效学生绑定关系失败: 学号=%s，错误=%v", stu.StuID, err)
		return
	}
	seen := make(map[int]struct{}, len(bindings))
	for _, binding := range bindings {
		if _, exists := seen[binding.UserID]; exists {
			continue
		}
		seen[binding.UserID] = struct{}{}
		var account database.User
		if err := database.DB.First(&account, binding.UserID).Error; err != nil {
			log.Printf("查询失效学生所属用户失败: UserID=%d，错误=%v", binding.UserID, err)
			continue
		}
		if err := utils.SendAccountErrorEmail(account.Email, stu.Name, stu.StuID, failureMessage, time.Now()); err != nil {
			log.Printf("学生账号失效邮件发送失败: UserID=%d，错误=%v", account.ID, err)
		} else {
			log.Printf("已发送学生账号失效提醒: UserID=%d，学号=%s", account.ID, stu.StuID)
		}
	}
}

func RestoreTasksAfterStudentReverification(stuID string) {
	result := database.DB.Model(&database.Task{}).
		Where("stu_id = ? AND (auth_auto_paused = TRUE OR activity_auto_paused = TRUE) AND activity_state = ? AND EXISTS (SELECT 1 FROM students s WHERE s.stu_id = tasks.stu_id AND s.auth_status = 'valid')", stuID, "normal").
		Updates(map[string]interface{}{"enabled": true, "auth_auto_paused": false, "activity_auto_paused": false})
	if result.Error != nil {
		log.Printf("学生重新验证后恢复任务失败: %s: %v", stuID, result.Error)
	} else if result.RowsAffected > 0 {
		log.Printf("学生重新验证成功，已恢复学号 %s 的 %d 个任务", stuID, result.RowsAffected)
	}
}
