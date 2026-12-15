package routes

import (
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"testing"
	"time"
)

func TestReplacementActivityUsesVerifiedMetadata(t *testing.T) {
	activity := schoollogin.Activity{
		ID: 200, Name: "新活动", SignType: 1,
		ForeachpStarttime: "20:00:00", ForeachpEndtime: "23:00:00",
		ForeachpEndday: time.Now().AddDate(0, 0, 10).Format("2006-01-02"),
	}
	task := database.Task{StuID: "test-student", ActivityID: "100", ActivityName: "旧活动"}
	if err := loadReplacementActivityFromList(&task, "200", []schoollogin.Activity{activity}); err != nil {
		t.Fatal(err)
	}
	if task.ActivityID != "200" || task.ActivityName != "新活动" || task.SignTime != "20:05" || task.SignMode != "定位签到" || task.StuID != "test-student" {
		t.Fatalf("replacement metadata or schedule incorrect")
	}
	for _, kind := range []string{"missing", "qrcode", "expired", "unknown-date", "missing-time"} {
		t.Run(kind, func(t *testing.T) {
			candidate := activity
			switch kind {
			case "missing":
				candidate.ID = 201
			case "qrcode":
				candidate.QRCodeType = 1
			case "expired":
				candidate.ForeachpEndday = "2000-01-01"
			case "unknown-date":
				candidate.ForeachpEndday = ""
			case "missing-time":
				candidate.ForeachpEndtime = ""
			}
			if err := loadReplacementActivityFromList(&database.Task{}, "200", []schoollogin.Activity{candidate}); err == nil {
				t.Fatal("invalid replacement accepted")
			}
		})
	}
}
