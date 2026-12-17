package student

import (
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"dormcheck/utils"
	"errors"
	"fmt"
)

// GetStudentActivityList 查询某个学号的可签到活动
func GetStudentActivityList(stuID string) ([]schoollogin.Activity, error) {
	// 查数据库获取 cookies
	student, err := database.GetStudentByStuID(stuID)
	if err != nil {
		return nil, fmt.Errorf("未找到学号信息: %v", err)
	}

	cookies, err := utils.DeserializeCookies(student.Cookies)
	if err != nil {
		return nil, fmt.Errorf("cookie 解析失败: %w", err)
	}
	if len(cookies) == 0 {
		return nil, schoollogin.ErrSessionExpired
	}

	// 发起请求
	activities, err := schoollogin.GetActivityList(cookies)
	if err != nil {
		return nil, fmt.Errorf("获取活动失败: %w", err)
	}

	return activities, nil
}

// GetStudentActivityListWithSessionRecovery is used by interactive requests.
// When the saved session has expired, it logs in again once with the stored
// password and retries the activity query.
func GetStudentActivityListWithSessionRecovery(stuID string) ([]schoollogin.Activity, error) {
	activities, err := GetStudentActivityList(stuID)
	if err == nil || !errors.Is(err, schoollogin.ErrSessionExpired) {
		return activities, err
	}
	student, loadErr := database.GetStudentByStuID(stuID)
	if loadErr != nil {
		return nil, err
	}
	if _, refreshErr := RefreshStudentSession(stuID, student.Cookies); refreshErr != nil {
		return nil, fmt.Errorf("%w；自动重新登录失败: %v", err, refreshErr)
	}
	return GetStudentActivityList(stuID)
}
