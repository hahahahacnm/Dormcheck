// logic/student/task.go
package student

import (
	"dormcheck/database"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SaveTask 尝试保存签到任务，重复可更新
func SaveTask(userID int, task *database.Task) error {
	if err := EnsureStudentNotBanned(task.StuID); err != nil {
		return err
	}
	// A task is shared by every user bound to this student account.
	if err := EnsureStudentCanEnableTasks(task.StuID); err != nil {
		return err
	}
	task.Enabled = true
	task.ExecStatus = "pending"
	task.ActivityState = "normal"
	task.ActivityIssue = ""
	task.ActivityAutoPaused = false
	task.ActivityOverride = false
	task.RetryCount = 0
	task.LastError = ""
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		var studentRecord database.Student
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&studentRecord, "stu_id = ?", task.StuID).Error; err != nil {
			return err
		}
		if studentRecord.AuthStatus == "locked" {
			return errors.New("学生账号已锁定，请更新密码并重新验证绑定")
		}
		if ban, err := database.GetActiveStudentBan(tx, task.StuID, time.Now()); err == nil {
			return errors.New(database.StudentBanMessage(*ban))
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var binding database.UserStudent
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ? AND stu_id = ?", userID, task.StuID).First(&binding).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errors.New("permission denied")
			}
			return err
		}
		result := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "stu_id"}, {Name: "activity_id"}},
			Where:   clause.Where{Exprs: []clause.Expression{clause.Eq{Column: clause.Column{Table: "tasks", Name: "running_at"}, Value: nil}}},
			DoUpdates: clause.AssignmentColumns([]string{
				"name", "activity_name", "activity_college", "sign_mode", "activity_time_range",
				"activity_start_date", "activity_end_date", "sign_type", "qr_code_type",
				"address", "longitude", "latitude", "sign_time", "notify_email", "max_retry",
			}),
		}).Create(task)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrTaskAlreadyRunning
		}
		return nil
	}); err != nil {
		return err
	}
	return database.DB.Where("stu_id = ? AND activity_id = ?", task.StuID, task.ActivityID).First(task).Error
}

func UpdateTask(taskID uint, userID int, updates *database.Task) (*database.Task, error) {
	return UpdateTaskWithAccess(taskID, userID, updates, false)
}

func UpdateTaskWithAccess(taskID uint, userID int, updates *database.Task, admin bool) (*database.Task, error) {
	var task *database.Task
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		task, err = updateTaskTx(tx, taskID, userID, updates, admin)
		return err
	})
	return task, err
}

func updateTaskTx(tx *gorm.DB, taskID uint, userID int, updates *database.Task, admin bool) (*database.Task, error) {
	var existing database.Task
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&existing, taskID).Error; err != nil {
		return nil, err
	}
	if existing.RunningAt != nil {
		return nil, ErrTaskAlreadyRunning
	}
	var account database.Student
	if err := tx.First(&account, "stu_id = ?", existing.StuID).Error; err != nil {
		return nil, err
	}
	if ban, err := database.GetActiveStudentBan(tx, existing.StuID, time.Now()); err == nil {
		return nil, errors.New(database.StudentBanMessage(*ban))
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	var bindCount int64
	if err := tx.Model(&database.UserStudent{}).Where("user_id = ? AND stu_id = ?", userID, existing.StuID).Count(&bindCount).Error; err != nil {
		return nil, err
	}
	if bindCount == 0 && !admin {
		return nil, errors.New("permission denied")
	}

	if updates.StuID != existing.StuID {
		return nil, errors.New("不能将共享任务转移到其他学生")
	}
	changes := map[string]interface{}{
		"address": updates.Address, "longitude": updates.Longitude, "latitude": updates.Latitude,
		"sign_time": updates.SignTime, "max_retry": updates.MaxRetry, "notify_email": updates.NotifyEmail,
		"activity_name": updates.ActivityName, "activity_college": updates.ActivityCollege,
		"sign_mode": updates.SignMode, "activity_time_range": updates.ActivityTimeRange,
		"activity_start_date": updates.ActivityStartDate, "activity_end_date": updates.ActivityEndDate,
		"sign_type": updates.SignType, "qr_code_type": updates.QRCodeType,
	}
	if updates.Name != "" {
		changes["name"] = updates.Name
	}
	if updates.ActivityID != existing.ActivityID {
		if account.AuthStatus == "locked" {
			return nil, errors.New("学生账号已锁定，请更新密码并重新验证绑定")
		}
		var duplicates int64
		if err := tx.Model(&database.Task{}).Where("stu_id = ? AND activity_id = ?", existing.StuID, updates.ActivityID).Count(&duplicates).Error; err != nil {
			return nil, err
		}
		if duplicates > 0 {
			return nil, errors.New("该学生已有所选活动的任务，请修改已有任务")
		}
		changes["activity_id"] = updates.ActivityID
		changes["exec_status"], changes["retry_count"], changes["last_error"] = "pending", 0, ""
		changes["executed_at"] = time.Time{}
		changes["last_manual_at"], changes["last_manual_status"], changes["last_manual_error"] = nil, "", ""
		changes["activity_state"], changes["activity_issue"] = "normal", ""
		changes["activity_checked_at"] = time.Now()
		changes["activity_auto_paused"], changes["activity_override"] = false, false
		changes["enabled"] = existing.Enabled || existing.ActivityAutoPaused
	}
	query := tx.Model(&database.Task{}).Where("id = ? AND running_at IS NULL AND activity_id = ?", taskID, existing.ActivityID)
	if !admin {
		query = query.Where("stu_id IN (SELECT stu_id FROM user_students WHERE user_id = ?)", userID)
	}
	result := query.Updates(changes)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, ErrTaskAlreadyRunning
	}
	return &existing, tx.First(&existing, taskID).Error
}
