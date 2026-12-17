package scheduler

import (
	"dormcheck/database"
	"dormcheck/logic/student"
	"log"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var refreshMu sync.Mutex
var studentRefreshGroup singleflight.Group

func refreshOneStudent(stu database.Student) {
	// The daily refresher and the activity auditor can encounter the same
	// expired session concurrently. Share that login rather than submitting twice.
	_, _, _ = studentRefreshGroup.Do(stu.StuID, func() (interface{}, error) {
		return refreshStudentSession(stu, false), nil
	})
}

func refreshStudentSession(stu database.Student, force bool) string {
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
	if err := student.EnsureStudentHasEligibleBinding(current.StuID); err != nil {
		return "skipped"
	}
	var bound int64
	if err := database.DB.Model(&database.UserStudent{}).Where("stu_id = ?", current.StuID).Count(&bound).Error; err != nil {
		return "failed"
	}
	if bound == 0 {
		return "skipped"
	}
	refresh := student.RefreshStudentSession
	if force {
		refresh = student.RefreshStudentSessionOnce
	}
	if _, err := refresh(current.StuID, current.Cookies); err != nil {
		log.Printf("会话恢复未完成: 学号=%s: %v", current.StuID, err)
		return "failed"
	}
	return "success"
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
