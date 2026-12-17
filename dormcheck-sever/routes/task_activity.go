package routes

import (
	"dormcheck/config"
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"dormcheck/logic/student"
	"errors"
	"strconv"
	"time"
)

func loadReplacementActivity(task *database.Task, activityID string) error {
	activities, err := student.GetStudentActivityListWithSessionRecovery(task.StuID)
	if err != nil {
		return errors.New("读取活动失败，请检查学生登录状态后重试")
	}
	return loadReplacementActivityFromList(task, activityID, activities)
}

func loadReplacementActivityFromList(task *database.Task, activityID string, activities []schoollogin.Activity) error {
	for _, activity := range activities {
		if strconv.Itoa(activity.ID) != activityID {
			continue
		}
		if activity.SignType != 1 || activity.QRCodeType > 0 {
			return errors.New("所选活动不支持定位托管")
		}
		start, end := activity.ForeachpStarttime, activity.ForeachpEndtime
		if start == "" {
			start = activity.DesignateStarttime
		}
		if end == "" {
			end = activity.DesignateEndtime
		}
		if start == "" || end == "" {
			return errors.New("活动未返回完整执行时段")
		}
		task.SignTime = automaticSignTime(start + "-" + end)
		if task.SignTime == "" {
			return errors.New("活动执行时间无效")
		}
		// Replacements must have a recognizable, unexpired validity period.
		valid := false
		for _, layout := range []string{"2006-01-02", "2006/01/02", "2006-1-2", "2006/1/2", time.RFC3339, "2006-01-02 15:04:05"} {
			date, e := time.ParseInLocation(layout, activity.ForeachpEndday, time.Local)
			if e == nil {
				if date.Format("2006-01-02") < time.Now().Format("2006-01-02") {
					return errors.New("所选活动已过期")
				}
				valid = true
				break
			}
		}
		if !valid {
			return errors.New("无法识别所选活动有效期，请等待上游信息恢复")
		}
		task.ActivityID, task.ActivityName, task.ActivityCollege = activityID, activity.Name, activity.Collegeview
		task.ActivityTimeRange = start + "-" + end
		task.ActivityStartDate, task.ActivityEndDate = activity.ForeachpStartday, activity.ForeachpEndday
		task.SignType, task.QRCodeType, task.SignMode = activity.SignType, activity.QRCodeType, "定位签到"
		task.MaxRetry = config.GetInt("task_max_retries", 3) + 1
		return nil
	}
	return errors.New("所选活动不存在或不属于该学生")
}
