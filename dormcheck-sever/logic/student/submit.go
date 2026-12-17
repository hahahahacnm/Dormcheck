package student

import (
	"dormcheck/config"
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"dormcheck/utils"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var ErrTaskAlreadyRunning = errors.New("任务正在执行，请稍后查看结果")
var ErrTaskResultNotSaved = errors.New("任务执行结果未能保存")

// TaskClaimStaleAfter leaves enough budget for bounded sign retries plus an
// on-demand CAPTCHA login without another worker claiming the same task.
const TaskClaimStaleAfter = 10 * time.Minute

var signRetryDelays = []time.Duration{time.Second, 2 * time.Second}

type signSubmitResult struct {
	isOK      bool
	msg       string
	retryable bool
	err       error
}

type signSubmitFunc func(cookies []*http.Cookie) signSubmitResult

type signSessionRefreshFunc func(staleCookies string) ([]*http.Cookie, error)

func isSessionExpiredMessage(msg string) bool {
	msg = strings.TrimSpace(msg)
	for _, keyword := range []string{
		"未登录", "请登录", "重新登录", "登录已过期", "登录过期", "登录失效", "登录已失效",
		"会话已失效", "会话过期", "身份认证失效", "认证已过期",
	} {
		if strings.Contains(msg, keyword) {
			return true
		}
	}
	return false
}

// submitWithSessionRecovery submits a sign-in request, refreshes the upstream
// session once when SSO rejects the saved cookie, and retries temporary upstream
// failures a bounded number of times.
func submitWithSessionRecovery(stuID string, cookies []*http.Cookie, cookieString string, submit signSubmitFunc, refresh signSessionRefreshFunc, wait func(time.Duration)) (bool, string, error) {
	refreshed := false
	retries := 0
	for {
		result := submit(cookies)
		sessionExpired := (result.err != nil && errors.Is(result.err, schoollogin.ErrSessionExpired)) ||
			(result.err == nil && !result.isOK && isSessionExpiredMessage(result.msg))
		if sessionExpired {
			if refreshed {
				if result.err != nil {
					return false, "", fmt.Errorf("%w；自动重新登录后会话仍未恢复", result.err)
				}
				return false, "", fmt.Errorf("微学工会话已失效，自动重新登录后仍提示: %s", result.msg)
			}
			if refresh == nil {
				if result.err != nil {
					return false, "", result.err
				}
				return false, "", fmt.Errorf("微学工会话已失效: %s", result.msg)
			}
			log.Printf("🔐 学号 %s 登录状态已失效，尝试自动重新登录...", stuID)
			freshCookies, refreshErr := refresh(cookieString)
			if refreshErr != nil || len(freshCookies) == 0 {
				if refreshErr == nil {
					refreshErr = errors.New("未获取到新的 Cookie")
				}
				log.Printf("⚠️ 学号 %s 自动重新登录失败: %v", stuID, refreshErr)
				if result.err != nil {
					return false, "", fmt.Errorf("%w；自动重新登录失败: %v", result.err, refreshErr)
				}
				return false, "", fmt.Errorf("微学工会话已失效；自动重新登录失败: %v", refreshErr)
			}
			log.Printf("✅ 学号 %s 自动重新登录成功，重试本次签到", stuID)
			cookies = freshCookies
			cookieString = utils.SerializeCookies(freshCookies)
			refreshed = true
			retries = 0
			continue
		}
		if result.err != nil {
			if result.retryable && retries < len(signRetryDelays) {
				delay := signRetryDelays[retries] + time.Duration(rand.Int64N(int64(time.Second)))
				retries++
				log.Printf("🔁 学号 %s 签到请求暂时失败（第 %d 次重试，%s 后）: %v", stuID, retries, delay, result.err)
				wait(delay)
				continue
			}
			return false, "", result.err
		}
		return result.isOK, result.msg, nil
	}
}

// ExecuteSignTask 执行一次签到任务，并更新状态和错误信息
func ExecuteSignTask(task *database.Task) error {
	return executeSignTaskLocked(task, false)
}

func ExecuteSignTaskNow(task *database.Task) error {
	return executeSignTaskLocked(task, true)
}

func executeSignTaskLocked(task *database.Task, manual bool) error {
	if err := EnsureStudentNotBanned(task.StuID); err != nil {
		return err
	}
	if err := EnsureStudentHasEligibleBinding(task.StuID); err != nil {
		return err
	}
	claimedAt := time.Now().UTC().Truncate(time.Microsecond)
	claim := database.DB.Model(&database.Task{}).
		Where("id = ? AND (running_at IS NULL OR running_at < ?)", task.ID, claimedAt.Add(-TaskClaimStaleAfter)).
		Update("running_at", claimedAt)
	if claim.Error != nil {
		return claim.Error
	}
	if claim.RowsAffected == 0 {
		return ErrTaskAlreadyRunning
	}
	defer func() {
		if err := database.DB.Model(&database.Task{}).Where("id = ? AND running_at = ?", task.ID, claimedAt).
			Update("running_at", nil).Error; err != nil {
			log.Printf("释放任务执行标记失败: task=%d: %v", task.ID, err)
		}
		if err := database.DB.Where("id = ? AND cancel_after_run = TRUE AND running_at IS NULL", task.ID).Delete(&database.Task{}).Error; err != nil {
			log.Printf("清理等待执行结束后取消的任务失败: task=%d: %v", task.ID, err)
		}
	}()
	if err := database.DB.First(task, task.ID).Error; err != nil {
		return err
	}
	if task.CancelAfterRun {
		return errors.New("该任务已被取消")
	}
	if task.ActivityState == "upstream_disabled" {
		return errors.New(task.ActivityIssue)
	}
	now := time.Now()
	if !IsTaskWithinExecutionWindow(*task, now) {
		return ErrManualRunOutsideWindow
	}
	account, accountErr := database.GetStudentByStuID(task.StuID)
	if accountErr != nil {
		return accountErr
	}
	if err := EnsureStudentNotBanned(task.StuID); err != nil {
		return err
	}
	if account.AuthStatus == "locked" {
		return errors.New("学生账号连续三天认证失败，任务已锁定；请更新密码并重新验证绑定")
	}
	if !manual {
		if !task.Enabled || (task.ActivityState != "" && task.ActivityState != "normal" && !task.ActivityOverride) ||
			task.ExecStatus == "success" || task.RetryCount >= config.GetInt("task_max_retries", 3)+1 ||
			(!task.ExecutedAt.IsZero() && now.Sub(task.ExecutedAt) < time.Minute) {
			return nil
		}
		if err := EnsureStudentCanEnableTasks(task.StuID); err != nil {
			return err
		}
	}
	return executeSignTask(task, manual)
}

func executeSignTask(task *database.Task, manual bool) error {
	var updateAndReturn = func(status string, errMsg string) error {
		now := time.Now()
		updates := map[string]interface{}{}
		if manual {
			updates["last_manual_at"] = now
			updates["last_manual_status"] = status
			updates["last_manual_error"] = errMsg
		}
		// A failed manual attempt must not change the automatic retry budget,
		// cooldown or a previous successful automatic result.
		if !manual || status == "success" {
			updates["exec_status"] = status
			updates["last_error"] = errMsg
			updates["executed_at"] = now
			task.ExecStatus, task.LastError, task.ExecutedAt = status, errMsg, now
		}
		if !manual {
			task.RetryCount++
			updates["retry_count"] = task.RetryCount
		}
		result := database.DB.Model(&database.Task{}).Where("id = ? AND running_at = ?", task.ID, task.RunningAt).Updates(updates)
		if result.Error != nil {
			return fmt.Errorf("%w: %v", ErrTaskResultNotSaved, result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrTaskResultNotSaved
		}
		if manual {
			task.LastManualAt, task.LastManualStatus, task.LastManualError = &now, status, errMsg
		}

		maxAttempts := config.GetInt("task_max_retries", 3) + 1
		if shouldSendSignNotice(status, manual, task.RetryCount, maxAttempts) {
			sendSignNotice(task, status, errMsg, now, maxAttempts)
		}

		if errMsg != "" {
			return fmt.Errorf("%s", errMsg)
		}
		return nil
	}

	// 查询学生信息
	var stu database.Student
	if err := database.DB.First(&stu, "stu_id = ?", task.StuID).Error; err != nil {
		return updateAndReturn("failed", fmt.Sprintf("找不到学号 %s 对应的学生信息", task.StuID))
	}

	// 解析 cookie
	cookieString := stu.Cookies
	var cookies []*http.Cookie
	if stu.Cookies != "" {
		parsed, err := utils.DeserializeCookies(stu.Cookies)
		if err != nil {
			return updateAndReturn("failed", fmt.Sprintf("cookie 解析失败: %v", err))
		}
		cookies = parsed
	}
	if len(cookies) == 0 {
		freshCookies, refreshErr := RefreshStudentSession(task.StuID, stu.Cookies)
		if refreshErr != nil {
			return updateAndReturn("failed", fmt.Sprintf("用户未登录或 Cookie 缺失；自动重新登录失败: %v", refreshErr))
		}
		cookies = freshCookies
		cookieString = utils.SerializeCookies(cookies)
	}

	isOK, msg, err := submitWithSessionRecovery(
		task.StuID, cookies, cookieString,
		func(c []*http.Cookie) signSubmitResult { return postSignin(task, c) },
		func(staleCookies string) ([]*http.Cookie, error) {
			return RefreshStudentSession(task.StuID, staleCookies)
		},
		time.Sleep,
	)
	if err != nil {
		return updateAndReturn("failed", err.Error())
	}

	if isOK || msg == "该活动已经签到成功" {
		return updateAndReturn("success", "")
	}
	if strings.TrimSpace(msg) == "" {
		msg = "第三方平台未返回失败原因"
	}
	if isActivityDisabledMessage(msg) {
		return stopDisabledActivity(task, msg, manual)
	}
	return updateAndReturn("failed", msg)
}

// Only explicit activity lifecycle errors are terminal. Authentication expiry,
// network errors and the end of today's sign-in window are not evidence of this.
func isActivityDisabledMessage(msg string) bool {
	for _, marker := range []string{
		"活动已过期", "活动已经过期", "活动已结束", "活动已经结束",
		"活动已停用", "活动已关闭", "活动不存在", "活动已删除", "活动已被删除",
		"活动已失效", "活动已被停用", "活动已被关闭",
		"无权参加该活动", "无权限参加该活动", "不在该活动参与范围内",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func stopDisabledActivity(task *database.Task, upstream string, manual bool) error {
	now := time.Now()
	issue := fmt.Sprintf("微学工明确返回当前活动不可用：%s。任务已暂停，不再重试。请检查是否已发布新的活动；同名或相似名称的活动可能具有不同 ID，请核对后在详情中更换活动。", upstream)
	updates := map[string]interface{}{
		"enabled": false, "activity_state": "upstream_disabled", "activity_issue": issue,
		"activity_checked_at": now, "activity_auto_paused": task.Enabled || task.ActivityAutoPaused,
		"activity_override": false,
	}
	if manual {
		updates["last_manual_at"], updates["last_manual_status"], updates["last_manual_error"] = now, "failed", issue
	} else {
		updates["exec_status"], updates["last_error"], updates["executed_at"] = "failed", issue, now
	}
	result := database.DB.Model(&database.Task{}).
		Where("id = ? AND running_at = ? AND activity_id = ? AND activity_state <> ?", task.ID, task.RunningAt, task.ActivityID, "upstream_disabled").
		Updates(updates)
	if result.Error != nil {
		return fmt.Errorf("%w: %v", ErrTaskResultNotSaved, result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrTaskResultNotSaved
	}
	// Persist the terminal state before sending; subsequent dispatcher ticks
	// cannot produce either another request or a repeated failure notification.
	if !manual && strings.TrimSpace(task.NotifyEmail) != "" {
		go func(snapshot database.Task) {
			if err := utils.SendActivityUnavailableEmail(snapshot.NotifyEmail, snapshot.Name, snapshot.StuID, snapshot.ActivityID, snapshot.ActivityName, upstream, now); err != nil {
				log.Printf("发送活动停用通知失败: task=%d: %v", snapshot.ID, err)
			}
		}(*task)
	}
	return errors.New(issue)
}

func postSignin(task *database.Task, cookies []*http.Cookie) signSubmitResult {
	// Recheck before each actual network attempt, including after slow login
	// recovery or backoff. Never submit a queued/retried request after closing.
	if !IsTaskWithinExecutionWindow(*task, time.Now()) {
		return signSubmitResult{err: ErrManualRunOutsideWindow}
	}
	form := url.Values{
		"ActivityId":     {task.ActivityID},
		"ReasonText":     {""},
		"guidValue":      {""},
		"address":        {task.Address},
		"longitudeGaoDe": {fmt.Sprintf("%.6f", task.Longitude)},
		"latitudeGaoDe":  {fmt.Sprintf("%.5f", task.Latitude)},
		"RType":          {"1"},
	}
	req, err := http.NewRequest("POST", schoollogin.SubmitSigninURL, strings.NewReader(form.Encode()))
	if err != nil {
		return signSubmitResult{err: fmt.Errorf("请求构造失败: %v", err)}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "Mozilla/5.0")

	var cookieStrs []string
	for _, ck := range cookies {
		cookieStrs = append(cookieStrs, ck.Name+"="+ck.Value)
	}
	req.Header.Set("Cookie", strings.Join(cookieStrs, "; "))

	client := schoollogin.NewSchoolClient()
	resp, err := client.Do(req)
	if err != nil {
		return signSubmitResult{retryable: true, err: fmt.Errorf("请求发送失败: %v", err)}
	}
	body, err := schoollogin.ReadPlatformResponse(resp)
	if err != nil {
		if errors.Is(err, schoollogin.ErrSessionExpired) {
			return signSubmitResult{err: err}
		}
		return signSubmitResult{retryable: errors.Is(err, schoollogin.ErrPlatformTemporary), err: err}
	}

	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		return signSubmitResult{retryable: true, err: fmt.Errorf("响应解析失败: %v", err)}
	}
	isOK, _ := result["isok"].(bool)
	msg, _ := result["msg"].(string)
	if !isOK && strings.TrimSpace(msg) == "" {
		msg = "第三方平台未返回失败原因"
	}
	return signSubmitResult{isOK: isOK, msg: msg}
}

// Each automatic run has one success notification, or a first and final
// failure notification. When only one attempt is allowed, those are the same
// failure event and must produce just one message.
func shouldSendSignNotice(status string, manual bool, attempt, maxAttempts int) bool {
	if manual {
		return false
	}
	if status == "success" {
		return true
	}
	return status == "failed" && (attempt == 1 || attempt >= maxAttempts)
}

// signNoticeRecipients returns only the notification address explicitly set on the task.
func signNoticeRecipients(task *database.Task) []string {
	if email := strings.TrimSpace(task.NotifyEmail); email != "" {
		return []string{email}
	}
	return nil
}

// sendSignNotice sends an automatic task result after the result was saved.
func sendSignNotice(task *database.Task, status, errMsg string, sentAt time.Time, maxAttempts int) {
	recipients := signNoticeRecipients(task)
	if len(recipients) == 0 {
		log.Printf("签到通知无收件人，跳过: task=%d", task.ID)
		return
	}
	go func(taskID uint, studentName, studentID, activityName, status, failure string, attempt, maxAttempts int, to []string, at time.Time) {
		seen := map[string]bool{}
		for _, recipient := range to {
			recipient = strings.TrimSpace(recipient)
			key := strings.ToLower(recipient)
			if recipient == "" || seen[key] {
				continue
			}
			seen[key] = true
			if err := utils.SendSignResultEmail(recipient, studentName, studentID, activityName, status == "success", failure, at, attempt, maxAttempts); err != nil {
				log.Printf("发送签到结果邮件失败: task=%d: %v", taskID, err)
			}
		}
	}(task.ID, task.Name, task.StuID, task.ActivityName, status, errMsg, task.RetryCount, maxAttempts, recipients, sentAt)
}
