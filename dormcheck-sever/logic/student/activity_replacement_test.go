package student

import (
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestActivityLifecycleMessagesAreNotNetworkOrDailyWindowFailures(t *testing.T) {
	for _, message := range []string{"该活动已过期", "活动已经结束，无法提交", "该活动已被停用", "活动不存在", "无权限参加该活动"} {
		if !isActivityDisabledMessage(message) {
			t.Errorf("missed explicit activity failure: %s", message)
		}
	}
	for _, message := range []string{"登录已过期", "Cookie 已过期", "签到时间已结束", "当前不在签到时间", "网络超时", "请求参数无效", "该活动已经签到成功"} {
		if isActivityDisabledMessage(message) {
			t.Errorf("temporary/session/daily-window result classified as retired: %s", message)
		}
	}
	requests, waits := 0, 0
	ok, msg, err := submitWithSessionRecovery("test", nil, "", func(_ []*http.Cookie) signSubmitResult {
		requests++
		return signSubmitResult{msg: "该活动已过期"}
	}, nil, func(time.Duration) { waits++ })
	if err != nil || ok || msg != "该活动已过期" || requests != 1 || waits != 0 {
		t.Fatal("explicit lifecycle rejection must return without request retries")
	}
}

func TestReplacementValidityBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local)
	base := schoollogin.Activity{ID: 300, Name: "new", SignType: 1, ForeachpStarttime: "21:00", ForeachpEndtime: "23:00"}
	for _, item := range []struct {
		name, start, end string
		valid            bool
	}{
		{"date-inclusive", "", "2026-12-18", true},
		{"upstream-midnight-inclusive", "", "2026-12-18T00:00:00", true},
		{"exact-timestamp-expired", "", "2026-12-18T09:00:00", false},
		{"old-date", "", "2026-12-17", false},
		{"invalid-start", "unrecognized", "2026-12-20", false},
		{"reversed-period", "2027-01-01", "2026-12-20", false},
		{"future-period", "2026-12-20", "2026-12-31", true},
	} {
		t.Run(item.name, func(t *testing.T) {
			activity := base
			activity.ForeachpStartday, activity.ForeachpEndday = item.start, item.end
			task := database.Task{Address: "preserve", NotifyEmail: "preserve@example.invalid"}
			err := PrepareActivityReplacement(&task, "300", []schoollogin.Activity{activity}, now)
			if (err == nil) != item.valid {
				t.Fatalf("valid=%v error=%v", item.valid, err)
			}
			if task.Address != "preserve" || task.NotifyEmail != "preserve@example.invalid" {
				t.Fatal("replacement changed task-specific settings")
			}
		})
	}
}

// Opt-in integration tests always create a fresh schema on the explicitly
// supplied PostgreSQL server. They never load .env or call the school/mail APIs.
func replacementTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("DORMCHECK_REPLACEMENT_TEST_DSN")
	if dsn == "" {
		t.Skip("set DORMCHECK_REPLACEMENT_TEST_DSN to an isolated PostgreSQL instance")
	}
	root, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("replacement_test_%d", time.Now().UnixNano())
	if err := root.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme != "postgres" {
		t.Fatal("test DSN must be a postgres URL")
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := gorm.Open(postgres.Open(u.String()), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	previous := database.DB
	database.DB = db
	t.Cleanup(func() {
		database.DB = previous
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
		_ = root.Exec("DROP SCHEMA " + schema + " CASCADE").Error
		rootSQL, _ := root.DB()
		_ = rootSQL.Close()
	})
	if err := db.AutoMigrate(&database.User{}, &database.Student{}, &database.UserStudent{}, &database.Task{}, &database.StudentBan{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func seedReplacementTasks(t *testing.T, db *gorm.DB, count int) []database.Task {
	t.Helper()
	if err := db.Exec("TRUNCATE user_students, tasks, students, student_bans, users RESTART IDENTITY CASCADE").Error; err != nil {
		t.Fatal(err)
	}
	actor := database.User{ID: 1, Username: "test-admin", Email: "test@example.invalid", Password: "unused", Role: database.RoleAdmin}
	if err := db.Create(&actor).Error; err != nil {
		t.Fatal(err)
	}
	tasks := []database.Task{}
	for i := 0; i < count; i++ {
		stuID := fmt.Sprintf("test-%04d", i)
		if err := db.Create(&database.Student{StuID: stuID, Password: "unused", LastLogin: time.Now(), AuthStatus: "valid"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&database.UserStudent{UserID: 1, StuID: stuID}).Error; err != nil {
			t.Fatal(err)
		}
		source := "100"
		if i%2 == 1 {
			source = "200"
		}
		task := database.Task{
			StuID: stuID, ActivityID: source, ActivityName: "old", ActivityState: "upstream_disabled",
			ActivityAutoPaused: i%2 == 0, Enabled: false, Address: "preserved", Longitude: 105, Latitude: 28,
			NotifyEmail: "notify@example.invalid", RetryCount: 2, ExecStatus: "failed", LastError: "old failure",
		}
		if err := db.Create(&task).Error; err != nil {
			t.Fatal(err)
		}
		tasks = append(tasks, task)
	}
	if err := db.Order("id").Find(&tasks).Error; err != nil {
		t.Fatal(err)
	}
	return tasks
}

func preparedTestReplacements(t *testing.T, tasks []database.Task) []database.Task {
	t.Helper()
	result := append([]database.Task(nil), tasks...)
	for i := range result {
		id := 300
		if result[i].ActivityID == "200" {
			id = 400
		}
		target := schoollogin.Activity{ID: id, Name: "new", SignType: 1, ForeachpStarttime: "21:00", ForeachpEndtime: "23:00", ForeachpEndday: time.Now().AddDate(0, 1, 0).Format("2006-01-02")}
		if err := PrepareActivityReplacement(&result[i], fmt.Sprint(id), []schoollogin.Activity{target}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func TestActivityReplacementPostgresAtomicity(t *testing.T) {
	db := replacementTestDB(t)
	t.Run("two-mappings-preserve-settings-and-manual-pause", func(t *testing.T) {
		tasks := seedReplacementTasks(t, db, 4)
		if err := ApplyActivityReplacements(tasks, preparedTestReplacements(t, tasks), 1); err != nil {
			t.Fatal(err)
		}
		var current []database.Task
		if err := db.Order("id").Find(&current).Error; err != nil {
			t.Fatal(err)
		}
		for i, task := range current {
			want := "300"
			if i%2 == 1 {
				want = "400"
			}
			if task.ActivityID != want || task.Address != tasks[i].Address || task.NotifyEmail != tasks[i].NotifyEmail ||
				task.Enabled != tasks[i].ActivityAutoPaused || task.ExecStatus != "pending" || task.RetryCount != 0 || task.ActivityState != "normal" {
				t.Fatalf("mapping or preserved settings incorrect for task %d", task.ID)
			}
		}
	})
	for _, scenario := range []string{"edited", "running", "new-task", "duplicate-target", "student-ban", "credential-lock", "user-ban", "admin-demoted"} {
		t.Run(scenario, func(t *testing.T) {
			tasks := seedReplacementTasks(t, db, 4)
			updates := preparedTestReplacements(t, tasks)
			last := tasks[len(tasks)-1]
			var err error
			switch scenario {
			case "edited":
				err = db.Model(&last).Update("address", "changed-after-preview").Error
			case "running":
				err = db.Model(&last).Update("running_at", time.Now()).Error
			case "new-task":
				err = db.Create(&database.Task{StuID: "new-student", ActivityID: "100"}).Error
			case "duplicate-target":
				err = db.Create(&database.Task{StuID: last.StuID, ActivityID: updates[len(updates)-1].ActivityID}).Error
			case "student-ban":
				err = db.Create(&database.StudentBan{StuID: last.StuID, BannedAt: time.Now(), BannedBy: 1}).Error
			case "credential-lock":
				err = db.Model(&database.Student{}).Where("stu_id = ?", last.StuID).Update("auth_status", "locked").Error
			case "user-ban":
				err = db.Model(&database.User{}).Where("id = 1").Update("banned", true).Error
			case "admin-demoted":
				err = db.Model(&database.User{}).Where("id = 1").Update("role", database.RoleUser).Error
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := ApplyActivityReplacements(tasks, updates, 1); err == nil {
				t.Fatal("conflicting batch was accepted")
			}
			for _, original := range tasks {
				var current database.Task
				if err := db.First(&current, original.ID).Error; err != nil || current.ActivityID != original.ActivityID {
					t.Fatal("batch was partially committed")
				}
			}
		})
	}
}

func TestDisabledActivityPersistsWithoutConsumingRetryBudget(t *testing.T) {
	db := replacementTestDB(t)
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprint("manual=", manual), func(t *testing.T) {
			tasks := seedReplacementTasks(t, db, 1)
			task := tasks[0]
			now := time.Now().UTC().Truncate(time.Microsecond)
			if err := db.Model(&task).Updates(map[string]interface{}{"activity_state": "normal", "enabled": true, "running_at": now, "notify_email": ""}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.First(&task, task.ID).Error; err != nil {
				t.Fatal(err)
			}
			if err := stopDisabledActivity(&task, "该活动已过期", manual); err == nil {
				t.Fatal("expected a user-visible reason")
			}
			var current database.Task
			if err := db.First(&current, task.ID).Error; err != nil {
				t.Fatal(err)
			}
			if current.Enabled || current.ActivityState != "upstream_disabled" || current.RetryCount != task.RetryCount ||
				current.ActivityOverride || !current.ActivityAutoPaused || !strings.Contains(current.ActivityIssue, "不同 ID") {
				t.Fatal("terminal state or retry budget incorrect")
			}
			if manual && current.LastManualStatus != "failed" {
				t.Fatal("manual failure not recorded")
			}
			if err := stopDisabledActivity(&task, "该活动已过期", manual); !errors.Is(err, ErrTaskResultNotSaved) {
				t.Fatal("repeated retirement must not be saved/notified twice")
			}
			if err := db.Model(&current).Update("running_at", nil).Error; err != nil {
				t.Fatal(err)
			}
			if err := ExecuteSignTaskNow(&current); err == nil || !strings.Contains(err.Error(), "微学工") {
				t.Fatal("retired activity accepted a manual retry")
			}
		})
	}
}
