package routes

import (
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"dormcheck/logic/student"
	"errors"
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
	return student.PrepareActivityReplacement(task, activityID, activities, time.Now())
}
