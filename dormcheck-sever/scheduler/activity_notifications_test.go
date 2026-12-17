package scheduler

import (
	"dormcheck/database"
	"testing"
)

func TestActivityNoticesOnlyUseTaskNotificationEmail(t *testing.T) {
	// No database is needed: bound account addresses are never consulted.
	task := database.Task{StuID: "test", Name: "student", ActivityID: "100"}
	if got := activityNoticesForTask(task, "issue"); len(got) != 0 {
		t.Fatal("task with no notification email must remain silent")
	}
	task.NotifyEmail = " notify@example.invalid "
	got := activityNoticesForTask(task, "issue")
	if len(got) != 1 || got[0].Email != "notify@example.invalid" || got[0].StuID != task.StuID {
		t.Fatal("notice recipient or student identity incorrect")
	}
}
