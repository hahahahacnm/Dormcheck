package scheduler

import (
	"dormcheck/config"
	"dormcheck/database"
	"dormcheck/logic/student"
	"dormcheck/utils"
	"log"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// StartCookieRefresher refreshes each unique student account once daily at the configured time.
func StartCookieRefresher() {
	go refreshStudentCookies()
	startConfiguredDailyJob("cookie_refresh_time", "18:00", false, refreshStudentCookies)
}

var refreshMu sync.Mutex
var studentRefreshGroup singleflight.Group

func refreshStudentCookies() {
	// Queue behind recovery rather than dropping a daily batch or interrupting
	// its unattempted students. The persisted markers filter completed accounts.
	refreshMu.Lock()
	defer refreshMu.Unlock()
	log.Println("🔄 正在刷新所有学生 cookies...")

	var students []database.Student
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if err := database.DB.Where("stu_id IN (SELECT stu_id FROM user_students) AND auth_status <> 'locked' AND last_login < ? AND (auth_last_failure_at IS NULL OR auth_last_failure_at < ?) AND (cookie_refresh_failed_at IS NULL OR cookie_refresh_failed_at < ?)", dayStart, dayStart, dayStart).Find(&students).Error; err != nil {
		log.Printf("❌ 查询学生失败: %v", err)
		return
	}

	if len(students) == 0 {
		return
	}
	workers := config.GetInt("cookie_refresh_concurrency", 3)
	if workers < 1 {
		workers = 1
	}
	if workers > 20 {
		workers = 20
	}
	jobs := make(chan database.Student)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for stu := range jobs {
				refreshOneStudent(stu)
			}
		}()
	}
	interval := time.Hour / time.Duration(len(students))
	for i, stu := range students {
		jobs <- stu
		if i < len(students)-1 {
			time.Sleep(interval)
		}
	}
	close(jobs)
	wg.Wait()
	log.Println("✅ 所有学生 cookies 刷新完成")
}

func refreshOneStudent(stu database.Student) {
	// The daily refresher and the activity auditor can encounter the same
	// expired session concurrently. Share that login rather than submitting twice.
	_, _, _ = studentRefreshGroup.Do(stu.StuID, func() (interface{}, error) {
		return refreshStudentSession(stu, false), nil
	})
}

func refreshStudentSession(stu database.Student, force bool) string {
	unlock := student.LockStudentSession(stu.StuID)
	defer unlock()
	var current database.Student
	if err := database.DB.First(&current, "stu_id = ?", stu.StuID).Error; err != nil {
		return "skipped"
	}
	if current.AuthStatus == "locked" || current.LastLogin.After(stu.LastLogin) {
		return "skipped"
	}
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if !current.LastLogin.Before(dayStart) {
		return "skipped"
	}
	if force && !eligibleForCookieRecovery(current, dayStart) {
		return "skipped"
	}
	if !force && current.AuthLastFailureAt != nil && !current.AuthLastFailureAt.Before(dayStart) {
		return "skipped"
	}
	if !force && current.CookieRefreshFailedAt != nil && !current.CookieRefreshFailedAt.Before(dayStart) {
		return "skipped"
	}
	if err := student.EnsureStudentNotBanned(current.StuID); err != nil {
		return "skipped"
	}
	var bound int64
	if err := database.DB.Model(&database.UserStudent{}).Where("stu_id = ?", current.StuID).Count(&bound).Error; err != nil {
		return "failed"
	}
	if bound == 0 {
		return "skipped"
	}
	stu = current
	login := student.LoginWithoutBind
	if force {
		login = student.LoginWithoutBindOnce
	}
	cookies, err := login(stu.StuID, stu.Password)

	// ===== 登录失败或 cookies 为空 =====
	if err != nil || cookies == nil || len(cookies) == 0 {
		failureMessage := "微学工登录未返回 Cookie"
		if err != nil {
			failureMessage = err.Error()
		}
		log.Printf("⚠️ 登录失败: 学号=%s，错误=%s", stu.StuID, failureMessage)
		failedAt := time.Now()
		if result := database.DB.Model(&database.Student{}).
			Where("stu_id = ? AND last_login <= ? AND password = ?", stu.StuID, stu.LastLogin, stu.Password).
			Update("cookie_refresh_failed_at", failedAt); result.Error != nil {
			log.Printf("记录 Cookie 刷新失败时间失败: %v", result.Error)
		}

		// 网络、验证码或 AI 暂时故障不标成密码失效；仅凭证类失败累计失效时长。
		if isStudentCredentialFailure(failureMessage) {
			shouldNotify, locked := recordStudentCredentialFailure(stu, failureMessage)
			if locked {
				failureMessage += "；连续三天认证失败，已停止自动刷新并锁定全部任务。请更新密码并重新验证绑定，验证通过后才可恢复。"
			}
			if shouldNotify {
				sendStudentCredentialFailureNotice(stu, failureMessage)
			}
		}

		// 登录失败 → 不更新 cookies，保留旧值
		return "failed"
	}

	// ===== 登录成功才更新 cookies =====
	stu.Cookies = utils.SerializeCookies(cookies)
	stu.AuthStatus = "valid"
	stu.AuthFailedAt = nil
	stu.AuthError = ""
	stu.AuthNoticeSentAt = nil
	result := database.DB.Model(&database.Student{}).
		Where("stu_id = ? AND last_login <= ? AND auth_status <> ?", stu.StuID, stu.LastLogin, "locked").
		Updates(map[string]interface{}{
			"cookies": stu.Cookies, "last_login": time.Now(), "auth_status": "valid",
			"cookie_refresh_failed_at": nil,
			"auth_failed_at":           nil, "auth_error": "", "auth_notice_sent_at": nil,
			"auth_failure_days": 0, "auth_last_failure_at": nil, "auth_notice_count": 0,
		})
	if result.Error != nil {
		log.Printf("❌ 保存失败: 学号=%s, 错误=%v", stu.StuID, result.Error)
		return "failed"
	} else if result.RowsAffected > 0 {
		log.Printf("✅ 学号 %s cookies 已更新", stu.StuID)
		restoreTasksAfterStudentReverification(stu.StuID)
		return "success"
	} else {
		log.Printf("跳过过期的 cookies 刷新结果: 学号=%s", stu.StuID)
	}
	return "skipped"
}

func isStudentCredentialFailure(message string) bool {
	return student.IsStudentCredentialFailure(message)
}

// Only distinct consecutive calendar days with confirmed credential failures count.
// Lock the student row to serialize failures with successful re-binding.
func recordStudentCredentialFailure(stu database.Student, failureMessage string) (shouldNotify, locked bool) {
	return student.RecordStudentCredentialFailure(stu, failureMessage)
}

func credentialFailureDays(now time.Time, previous *time.Time, days int) (int, bool) {
	return student.CredentialFailureDays(now, previous, days)
}

func sendStudentCredentialFailureNotice(stu database.Student, failureMessage string) {
	student.SendStudentCredentialFailureNotice(stu, failureMessage)
}

// Reconcile tasks belonging to locked student accounts.
func StartInvalidAccountTaskDisabler() {
	go func() {
		disableExpiredInvalidAccountTasks()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			disableExpiredInvalidAccountTasks()
		}
	}()
}

func disableExpiredInvalidAccountTasks() {
	// Reconcile locked accounts without elapsed-time locking or login requests.
	var students []database.Student
	if err := database.DB.Where("auth_status = ? AND EXISTS (SELECT 1 FROM tasks t WHERE t.stu_id = students.stu_id AND t.enabled = TRUE)", "locked").Find(&students).Error; err != nil {
		log.Printf("查询锁定账号失败: %v", err)
		return
	}
	for _, stu := range students {
		lockTasksForInvalidStudent(stu.StuID)
	}
}

func restoreTasksAfterStudentReverification(stuID string) {
	student.RestoreTasksAfterStudentReverification(stuID)
}

func lockTasksForInvalidStudent(stuID string) {
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		var account database.Student
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&account, "stu_id = ?", stuID).Error; err != nil {
			return err
		}
		if account.AuthStatus != "locked" {
			return nil
		}
		return tx.Model(&database.Task{}).Where("stu_id = ? AND enabled = TRUE", stuID).
			Updates(map[string]interface{}{"enabled": false, "auth_auto_paused": true}).Error
	})
	if err != nil {
		log.Printf("锁定学生任务失败: %s: %v", stuID, err)
	}
}
