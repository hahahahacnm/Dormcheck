package scheduler

import (
	"crypto/sha1"
	"dormcheck/database"
	"dormcheck/logic/student"
	"encoding/binary"
	"log"
	"time"
)

// preheatTarget places each task in a deterministic lane 5–15 minutes before
// its scheduled run. It never probes accounts without a runnable task.
func preheatTarget(task database.Task, now time.Time) (time.Time, bool) {
	for offset := time.Duration(0); offset <= 20*time.Minute; offset += time.Minute {
		start, end, day, ok := student.TaskWindowBounds(task, now.Add(offset))
		if !ok {
			continue
		}
		clock, err := time.Parse("15:04", task.SignTime)
		if err != nil {
			return time.Time{}, false
		}
		run := time.Date(day.Year(), day.Month(), day.Day(), clock.Hour(), clock.Minute(), 0, 0, now.Location())
		if run.Before(start) {
			run = run.Add(24 * time.Hour)
		}
		if run.After(end) || !now.Before(run) {
			continue
		}
		hash := sha1.Sum([]byte(task.StuID + run.Format(time.RFC3339)))
		lead := 5*time.Minute + time.Duration(binary.BigEndian.Uint16(hash[:2])%601)*time.Second
		if !now.Before(run.Add(-lead)) {
			return run, true
		}
	}
	return time.Time{}, false
}

// StartSessionPreheater checks a session once per upcoming task time, rather
// than keeping all accounts online. A successful business query is sufficient;
// only an actual SSO response causes the shared recovery function to log in.
func StartSessionPreheater() {
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		slots := make(chan struct{}, 3)
		checked := make(map[string]time.Time)
		var tasks []database.Task
		var loadedAt time.Time
		for now := range ticker.C {
			for key, until := range checked {
				if now.After(until) {
					delete(checked, key)
				}
			}
			if now.Sub(loadedAt) >= 30*time.Second {
				if err := database.DB.Where(`enabled = TRUE AND (activity_state IN ('', 'normal') OR activity_override = TRUE)
					AND EXISTS (SELECT 1 FROM students s WHERE s.stu_id = tasks.stu_id AND s.auth_status <> 'locked')`).Order("sign_time ASC").Find(&tasks).Error; err != nil {
					log.Printf("查询会话预热任务失败: %v", err)
					continue
				}
				loadedAt = now
			}
			// One request per tick keeps background work low priority and
			// spreads the login load instead of creating an opening-time burst.
			for _, task := range tasks {
				run, ok := preheatTarget(task, now)
				key := task.StuID + ":" + run.Format(time.RFC3339)
				if !ok || !checked[key].IsZero() {
					continue
				}
				acquired := false
				select {
				case slots <- struct{}{}:
					acquired = true
				default:
				}
				if !acquired {
					break
				}
				checked[key] = run.Add(time.Minute)
				if err := student.EnsureStudentNotBanned(task.StuID); err != nil {
					<-slots
					continue
				}
				if err := student.EnsureStudentHasEligibleBinding(task.StuID); err != nil {
					<-slots
					continue
				}
				go func(stuID string) {
					defer func() { <-slots }()
					if _, err := student.GetStudentActivityListWithSessionRecovery(stuID); err != nil {
						log.Printf("任务前会话检查暂未完成，执行时仍将兜底: 学号=%s: %v", stuID, err)
					}
				}(task.StuID)
				break
			}
		}
	}()
}
