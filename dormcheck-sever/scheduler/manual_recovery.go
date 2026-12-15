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
	Running    bool       `json:"running"`
	Stage      string     `json:"stage"`
	Total      int        `json:"total"`
	Success    int        `json:"success"`
	Failed     int        `json:"failed"`
	Skipped    int        `json:"skipped"`
	Message    string     `json:"message"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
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
	select {
	case recoveryRequested <- struct{}{}:
	default:
	}
	recovery.status = RecoveryStatus{Running: true, Stage: "preflight", StartedAt: time.Now(), Message: "正在检查验证码与 AI 服务"}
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
	select {
	case <-recoveryRequested:
	default:
	}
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
	var students []database.Student
	if err := database.DB.Where("stu_id IN (SELECT stu_id FROM user_students) AND auth_status <> ?", "locked").Find(&students).Error; err != nil {
		recoveryUpdate(func(s *RecoveryStatus) {
			s.Stage = "failed"
			s.Message = "读取学生账号失败，请检查数据库状态"
		})
		return
	}
	recoveryUpdate(func(s *RecoveryStatus) {
		s.Stage = "refreshing"
		s.Total = len(students)
		s.Message = "正在刷新 Cookie"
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
	for _, stu := range students {
		jobs <- stu
	}
	close(jobs)
	wg.Wait()
	recoveryUpdate(func(s *RecoveryStatus) {
		s.Stage = "activities"
		s.Message = "Cookie 刷新结束，正在重新检查活动"
	})
	auditActivities(nil)
	recoveryUpdate(func(s *RecoveryStatus) {
		s.Stage = "completed"
		s.Message = "恢复流程已结束；活动同步结果请查看活动状态及服务器日志。失败账号保留旧 Cookie，锁定账号须重新验证绑定"
	})
	log.Printf("管理员 Cookie 恢复完成: actor=%d", actorID)
}
