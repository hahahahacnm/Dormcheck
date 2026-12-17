package routes

import (
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestActivityReplacementMappingsAreOneToOne(t *testing.T) {
	if err := validateActivityMappings([]activityMapping{{"100", "300"}, {"200", "400"}}); err != nil {
		t.Fatal(err)
	}
	for name, pairs := range map[string][]activityMapping{
		"empty":            nil,
		"same":             {{"100", "100"}},
		"duplicate-source": {{"100", "300"}, {"100", "400"}},
		"duplicate-target": {{"100", "300"}, {"200", "300"}},
		"chain":            {{"100", "200"}, {"200", "300"}},
		"cycle":            {{"100", "200"}, {"200", "100"}},
		"invalid-id":       {{"1 OR 1=1", "300"}},
		"noncanonical":     {{"0100", "300"}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateActivityMappings(pairs); err == nil {
				t.Fatal("invalid mapping accepted")
			}
		})
	}
}

func TestSixHundredTasksUseOnlyThreeDiverseSamples(t *testing.T) {
	tasks := []database.Task{}
	accounts := map[string]database.Student{}
	now := time.Now()
	for i := 0; i < 600; i++ {
		id := fmt.Sprintf("%d%010d", 2023+i%3, i)
		tasks = append(tasks, database.Task{StuID: id, ActivityID: "100"})
		accounts[id] = database.Student{StuID: id, LastLogin: now.Add(-time.Duration(i) * time.Minute)}
	}
	samples := selectReplacementSamples(tasks, accounts, 3)
	if len(samples) != 3 {
		t.Fatalf("600 tasks produced %d samples", len(samples))
	}
	cohorts := map[string]bool{}
	for _, id := range samples {
		cohorts[id[:4]] = true
	}
	if len(cohorts) != 3 {
		t.Fatal("samples did not cover available admission-year prefixes")
	}
	if got := selectReplacementSamples(tasks[:1], accounts, 3); len(got) != 1 {
		t.Fatal("a single student must not be sampled repeatedly")
	}
}

func TestSampledReplacementPipelinePostgres(t *testing.T) {
	dsn := os.Getenv("DORMCHECK_REPLACEMENT_TEST_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL test DSN")
	}
	root, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("replacement_routes_test_%d", time.Now().UnixNano())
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
	oldDB := database.DB
	database.DB = db
	t.Cleanup(func() {
		database.DB = oldDB
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
		_ = root.Exec("DROP SCHEMA " + schema + " CASCADE").Error
		rootSQL, _ := root.DB()
		_ = rootSQL.Close()
		replacementJobs.Lock()
		replacementJobs.job = nil
		replacementJobs.Unlock()
	})
	if err := db.AutoMigrate(&database.User{}, &database.Student{}, &database.UserStudent{}, &database.Task{}, &database.StudentBan{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&database.User{ID: 1, Username: "test-admin", Email: "test@example.invalid", Password: "unused", Role: database.RoleAdmin}).Error; err != nil {
		t.Fatal(err)
	}
	var accounts []database.Student
	var bindings []database.UserStudent
	var tasks []database.Task
	for i := 0; i < 600; i++ {
		stuID := fmt.Sprintf("%d%010d", 2023+i%3, i)
		accounts = append(accounts, database.Student{StuID: stuID, Password: "unused", LastLogin: time.Now(), AuthStatus: "valid"})
		bindings = append(bindings, database.UserStudent{StuID: stuID, UserID: 1})
		tasks = append(tasks, database.Task{StuID: stuID, ActivityID: "100", Address: "preserved", ActivityState: "upstream_disabled", ActivityAutoPaused: true})
	}
	for _, rows := range []interface{}{&accounts, &bindings, &tasks} {
		if err := db.CreateInBatches(rows, 200).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, scenario := range []string{"invisible-sample", "inconsistent-metadata", "valid-600-task-batch"} {
		t.Run(scenario, func(t *testing.T) {
			job := &activityReplacementJob{ID: scenario, Stage: "checking", ExpiresAt: time.Now().Add(time.Minute), actorID: 1}
			replacementJobs.Lock()
			replacementJobs.job = job
			replacementJobs.Unlock()
			requests := 0
			queried := map[string]bool{}
			checkActivityReplacementWithQuery(job.ID, []activityMapping{{"100", "300"}}, func(stuID string) ([]schoollogin.Activity, error) {
				requests++
				queried[stuID] = true
				target := schoollogin.Activity{ID: 300, Name: "new", SignType: 1, ForeachpStarttime: "21:00", ForeachpEndtime: "23:00", ForeachpEndday: time.Now().AddDate(0, 1, 0).Format("2006-01-02")}
				if scenario == "invisible-sample" && requests == 2 {
					return []schoollogin.Activity{}, nil
				}
				if scenario == "inconsistent-metadata" && requests == 2 {
					target.Name = "conflicting-title"
				}
				return []schoollogin.Activity{target}, nil
			}, func(time.Duration) {})
			if requests != 3 || len(queried) != 3 {
				t.Fatalf("600 tasks required %d requests across %d students; want exactly 3", requests, len(queried))
			}
			if scenario != "valid-600-task-batch" {
				if job.Stage != "failed" {
					t.Fatal("unreliable samples allowed a preview")
				}
			} else {
				if job.Stage != "ready" || len(job.updates) != 600 || len(job.Groups) != 1 || job.Groups[0].Count != 600 {
					t.Fatalf("unexpected preview: stage=%s message=%s", job.Stage, job.Message)
				}
			}
			var changed int64
			if err := db.Model(&database.Task{}).Where("activity_id <> ?", "100").Count(&changed).Error; err != nil || changed != 0 {
				t.Fatal("preview must not modify tasks")
			}
			if scenario == "valid-600-task-batch" {
				job.Stage = "applying"
				start := time.Now()
				applyActivityReplacement(job.ID)
				t.Logf("600-task atomic database commit took %s", time.Since(start))
				if job.Stage != "done" {
					t.Fatalf("batch failed: %s", job.Message)
				}
				if err := db.Model(&database.Task{}).Where("activity_id = ? AND address = ? AND enabled = TRUE", "300", "preserved").Count(&changed).Error; err != nil || changed != 600 {
					t.Fatal("full queue was not replaced with settings preserved")
				}
			}
		})
	}
}
