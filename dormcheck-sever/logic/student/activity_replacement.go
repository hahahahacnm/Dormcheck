package student

import (
	"crypto/sha256"
	"dormcheck/config"
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// PrepareActivityReplacement preserves location and notification settings.
// The caller supplies either this student's list or a validated group sample.
func PrepareActivityReplacement(task *database.Task, activityID string, activities []schoollogin.Activity, now time.Time) error {
	for _, activity := range activities {
		if strconv.Itoa(activity.ID) != activityID {
			continue
		}
		if activity.SignType != 1 || activity.QRCodeType != 0 {
			return errors.New("所选活动不支持定位托管")
		}
		start, end := activity.ForeachpStarttime, activity.ForeachpEndtime
		if start == "" {
			start = activity.DesignateStarttime
		}
		if end == "" {
			end = activity.DesignateEndtime
		}
		signTime := AutomaticSignTime(start, end)
		if signTime == "" {
			return errors.New("活动执行时段无效")
		}
		parseDate := func(value string) time.Time {
			for _, layout := range []string{
				"2006-01-02", "2006/01/02", "2006-1-2", "2006/1/2",
				time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05",
			} {
				if parsed, err := time.ParseInLocation(layout, strings.TrimSpace(value), now.Location()); err == nil {
					return parsed
				}
			}
			return time.Time{}
		}
		endDate := parseDate(activity.ForeachpEndday)
		if endDate.IsZero() {
			return errors.New("无法识别所选活动有效期")
		}
		deadline := endDate
		if endDate.Hour() == 0 && endDate.Minute() == 0 && endDate.Second() == 0 && endDate.Nanosecond() == 0 {
			deadline = endDate.AddDate(0, 0, 1)
		}
		if !now.Before(deadline) {
			return errors.New("所选活动已过期")
		}
		if strings.TrimSpace(activity.ForeachpStartday) != "" {
			startDate := parseDate(activity.ForeachpStartday)
			if startDate.IsZero() || !startDate.Before(deadline) {
				return errors.New("所选活动起止日期无效")
			}
		}
		task.ActivityID, task.ActivityName, task.ActivityCollege = activityID, activity.Name, activity.Collegeview
		task.ActivityTimeRange, task.SignTime = start+"-"+end, signTime
		task.ActivityStartDate, task.ActivityEndDate = activity.ForeachpStartday, activity.ForeachpEndday
		task.SignType, task.QRCodeType, task.SignMode = activity.SignType, activity.QRCodeType, "定位签到"
		task.MaxRetry = config.GetInt("task_max_retries", 3) + 1
		return nil
	}
	return errors.New("目标活动不在查询账号可见的活动列表中")
}

func TaskReplacementFingerprint(task database.Task) [32]byte {
	data, _ := json.Marshal(task)
	return sha256.Sum256(data)
}

// ApplyActivityReplacements commits the frozen queue atomically. No upstream
// requests are made while holding database locks.
func ApplyActivityReplacements(originals, replacements []database.Task, actorID int) error {
	if len(originals) == 0 || len(originals) != len(replacements) {
		return errors.New("替换队列无效")
	}
	return database.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '5s'").Error; err != nil {
			return err
		}
		var actor database.User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&actor, actorID).Error; err != nil {
			return errors.New("管理员身份无效")
		}
		if !database.IsAdminRole(actor.Role) || (actor.Banned && (actor.BanExpiresAt == nil || actor.BanExpiresAt.After(time.Now()))) {
			return errors.New("管理员权限已变化，请重新登录")
		}
		studentIDs := make([]string, 0, len(originals))
		for _, task := range originals {
			studentIDs = append(studentIDs, task.StuID)
		}
		var accounts []database.Student
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("stu_id IN ?", studentIDs).Order("stu_id").Find(&accounts).Error; err != nil {
			return err
		}
		// Serialize this short commit with new tasks, worker claims and other
		// administrators, so mappings cannot consume one another's output.
		if err := tx.Exec("LOCK TABLE tasks IN SHARE ROW EXCLUSIVE MODE").Error; err != nil {
			return err
		}
		sources, expected := map[string]bool{}, map[uint][32]byte{}
		for _, task := range originals {
			sources[task.ActivityID] = true
			expected[task.ID] = TaskReplacementFingerprint(task)
		}
		ids := make([]string, 0, len(sources))
		for id := range sources {
			ids = append(ids, id)
		}
		var current []database.Task
		if err := tx.Where("activity_id IN ?", ids).Order("id").Find(&current).Error; err != nil {
			return err
		}
		if len(current) != len(originals) {
			return errors.New("原活动任务队列已变化，请重新校验")
		}
		for _, task := range current {
			if hash, ok := expected[task.ID]; !ok || hash != TaskReplacementFingerprint(task) || task.RunningAt != nil {
				return fmt.Errorf("任务 %d 已变化或正在执行，请重新校验", task.ID)
			}
		}
		if len(accounts) != len(uniqueStudentIDs(originals)) {
			return errors.New("学生账号已变化，请重新校验")
		}
		for _, account := range accounts {
			if account.AuthStatus == "locked" {
				return fmt.Errorf("学生 %s 已锁定", account.StuID)
			}
			var eligible int64
			if err := tx.Table("user_students us").Joins("JOIN users u ON u.id = us.user_id").
				Where("us.stu_id = ? AND (u.banned = FALSE OR u.ban_expires_at <= ?)", account.StuID, time.Now()).Count(&eligible).Error; err != nil {
				return err
			}
			if eligible == 0 {
				return fmt.Errorf("学生 %s 没有正常绑定用户", account.StuID)
			}
		}
		for i := range originals {
			// A preview made just before midnight must not install an activity
			// that expired while the administrator was reviewing it.
			evidence := schoollogin.Activity{
				Name: replacements[i].ActivityName, Collegeview: replacements[i].ActivityCollege,
				ForeachpStartday: replacements[i].ActivityStartDate, ForeachpEndday: replacements[i].ActivityEndDate,
				SignType: replacements[i].SignType, QRCodeType: replacements[i].QRCodeType,
			}
			evidence.ID, _ = strconv.Atoi(replacements[i].ActivityID)
			// Metadata has already been normalized, including the daily time range.
			clocks := strings.Split(replacements[i].ActivityTimeRange, "-")
			if len(clocks) != 2 {
				return errors.New("目标活动时段无效，请重新校验")
			}
			evidence.ForeachpStarttime, evidence.ForeachpEndtime = clocks[0], clocks[1]
			if err := PrepareActivityReplacement(&replacements[i], replacements[i].ActivityID, []schoollogin.Activity{evidence}, time.Now()); err != nil {
				return fmt.Errorf("目标活动已变化：%w", err)
			}
			if _, err := updateTaskTx(tx, originals[i].ID, actorID, &replacements[i], true); err != nil {
				return fmt.Errorf("任务 %d 替换失败：%w", originals[i].ID, err)
			}
		}
		return nil
	})
}

func uniqueStudentIDs(tasks []database.Task) map[string]bool {
	ids := make(map[string]bool)
	for _, task := range tasks {
		ids[task.StuID] = true
	}
	return ids
}
