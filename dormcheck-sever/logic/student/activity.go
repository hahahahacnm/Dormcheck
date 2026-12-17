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

	return getActivityListUsingCookies(student.Cookies)
}

func getActivityListUsingCookies(serialized string) ([]schoollogin.Activity, error) {
	cookies, err := utils.DeserializeCookies(serialized)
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
	account, loadErr := database.GetStudentByStuID(stuID)
	if loadErr != nil {
		return nil, loadErr
	}
	if account.AuthStatus == "locked" {
		return nil, errors.New("学生账号已锁定，请更新绑定信息并验证")
	}
	if err := EnsureStudentNotBanned(stuID); err != nil {
		return nil, err
	}
	if err := EnsureStudentHasEligibleBinding(stuID); err != nil {
		return nil, err
	}
	// Keep the exact cookie used by the failed request. Reloading it before
	// recovery can mistake another request's new cookie for the expired one.
	activities, err := getActivityListUsingCookies(account.Cookies)
	if err == nil || !errors.Is(err, schoollogin.ErrSessionExpired) {
		return activities, err
	}
	if _, refreshErr := RefreshStudentSession(stuID, account.Cookies); refreshErr != nil {
		return nil, fmt.Errorf("暂时无法获取活动列表: %w", refreshErr)
	}
	return GetStudentActivityList(stuID)
}
