package scheduler

import (
	"dormcheck/config"
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"dormcheck/logic/student"
	"dormcheck/utils"
	"errors"
	"log"
	"sync"
	"time"
)

type RecoveryStatus struct {
	Running           bool       `json:"running"`
	Stage             string     `json:"stage"`
	Total             int        `json:"total"`
	Success           int        `json:"success"`
	Failed            int        `json:"failed"`
	Skipped           int        `json:"skipped"`
	Message           string     `json:"message"`
	StartedAt         time.Time  `json:"started_at"`
	FinishedAt        *time.Time `json:"finished_at"`
	RefreshDeadlineAt *time.Time `json:"refresh_deadline_at"`
}

var recovery struct {
	sync.Mutex
	status RecoveryStatus
}

func GetRecoveryStatus() RecoveryStatus {
	recovery.Lock()
	defer recovery.Unlock()
	return recovery.status
}

// Admission is synchronous so repeated requests cannot enqueue duplicate batches.
func StartManualRecovery(actorID int) (RecoveryStatus, error) {
	recovery.Lock()
	defer recovery.Unlock()
	if recovery.status.Running {
		return recovery.status, errors.New("恢复任务正在运行，请查看当前进度")
	}
	recovery.status = RecoveryStatus{Running: true, Stage: "waiting", StartedAt: time.Now(), Message: "等待现有 Cookie 刷新完成，不中断尚未尝试的账号"}
	go runManualRecovery(actorID)
	return recovery.status, nil
}

func recoveryUpdate(fn func(*RecoveryStatus)) {
	recovery.Lock()
	defer recovery.Unlock()
	fn(&recovery.status)
}

func runManualRecovery(actorID int) {
	refreshMu.Lock()
	defer refreshMu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			log.Printf("管理员恢复任务异常: actor=%d", actorID)
			recoveryUpdate(func(s *RecoveryStatus) {
				s.Stage = "failed"
				s.Message = "恢复任务异常终止，请检查服务器日志"
			})
		}
		recoveryUpdate(func(s *RecoveryStatus) {
			now := time.Now()
			s.Running = false
			s.FinishedAt = &now
		})
	}()
	log.Printf("管理员启动 Cookie 恢复: actor=%d", actorID)
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	dayEnd := dayStart.AddDate(0, 0, 1)
	var students []database.Student
	if err := database.DB.Where(`stu_id IN (SELECT stu_id FROM user_students)
		AND auth_status <> 'locked' AND last_login < ?
		AND ((cookie_refresh_failed_at >= ? AND cookie_refresh_failed_at < ?)
			OR (auth_last_failure_at >= ? AND auth_last_failure_at < ?))
		AND NOT EXISTS (SELECT 1 FROM student_bans b WHERE b.stu_id = students.stu_id
			AND (b.expires_at IS NULL OR b.expires_at > ?))`,
		dayStart, dayStart, dayEnd, dayStart, dayEnd, now).
		Order("stu_id ASC").Find(&students).Error; err != nil {
		recoveryUpdate(func(s *RecoveryStatus) {
			s.Stage = "failed"
			s.Message = "读取今日刷新失败账号失败，请检查数据库状态"
		})
		return
	}
	if len(students) == 0 {
		recoveryUpdate(func(s *RecoveryStatus) {
			s.Stage = "completed"
			s.Message = "没有需要补刷的账号：仅处理今日已刷新失败、尚未成功且未锁定、未封禁的已绑定学生"
		})
		return
	}
	recoveryUpdate(func(s *RecoveryStatus) {
		s.Stage = "preflight"
		s.Total = len(students)
		s.Message = "正在检查验证码与 AI 服务"
	})
	// Fail before touching accounts when the shared CAPTCHA/AI dependency is down.
	image, _, err := schoollogin.GetValidateCodeBase64()
	if err == nil {
		_, err = utils.RecognizeCaptcha(image)
	}
	if err != nil {
		recoveryUpdate(func(s *RecoveryStatus) {
			s.Stage = "failed"
			s.Message = "验证码或 AI 服务检查失败，请检查模型、接口及网络配置后重试；尚未刷新学生账号"
		})
		return
	}
	recoveryUpdate(func(s *RecoveryStatus) {
		s.Stage = "refreshing"
		deadline := time.Now().Add(time.Hour)
		s.RefreshDeadlineAt = &deadline
		s.Message = "按一小时窗口均匀补刷今日失败账号；今日已成功的账号自动跳过"
	})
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
				outcome := "skipped"
				if student.EnsureStudentNotBanned(stu.StuID) == nil {
					value, err, _ := studentRefreshGroup.Do(stu.StuID, func() (interface{}, error) {
						return refreshStudentSession(stu, true), nil
					})
					if err != nil {
						outcome = "failed"
					} else if result, ok := value.(string); ok {
						outcome = result
					}
				}
				recoveryUpdate(func(s *RecoveryStatus) {
					switch outcome {
					case "success":
						s.Success++
					case "failed":
						s.Failed++
					default:
						s.Skipped++
					}
				})
			}
		}()
	}
	// An unbuffered queue and a gap after every dispatch prevent either the
	// worker limit or slow upstream responses from creating a catch-up burst.
	paceCookieRecovery(len(students), time.Hour/time.Duration(len(students)), func(i int) {
		jobs <- students[i]
	}, time.Sleep)
	close(jobs)
	wg.Wait()
	recoveryUpdate(func(s *RecoveryStatus) {
		s.Stage = "activities"
		s.Message = "Cookie 刷新结束，正在重新检查活动"
	})
	// Recovery owns its login budget; activity sync must only use saved Cookies.
	auditActivitiesWithCookieRefresh(nil, false)
	recoveryUpdate(func(s *RecoveryStatus) {
		s.Stage = "completed"
		s.Message = "补刷及活动检查已结束；失败账号保留旧 Cookie，本批次不连续重试；锁定账号须重新验证绑定"
	})
	log.Printf("管理员 Cookie 恢复完成: actor=%d", actorID)
}

// LastLogin already records success across scheduled refreshes and rebindings.
// Credential failures from older releases are also trustworthy failure markers.
func eligibleForCookieRecovery(stu database.Student, dayStart time.Time) bool {
	if stu.AuthStatus == "locked" || !stu.LastLogin.Before(dayStart) {
		return false
	}
	dayEnd := dayStart.AddDate(0, 0, 1)
	failedToday := func(at *time.Time) bool {
		return at != nil && !at.Before(dayStart) && at.Before(dayEnd)
	}
	return failedToday(stu.CookieRefreshFailedAt) || failedToday(stu.AuthLastFailureAt)
}

func paceCookieRecovery(total int, interval time.Duration, dispatch func(int), wait func(time.Duration)) {
	for i := 0; i < total; i++ {
		if i > 0 {
			wait(interval)
		}
		dispatch(i)
	}
}
