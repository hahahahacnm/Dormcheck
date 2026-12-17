// scheduler/sign_worker.go
package scheduler

import (
	"crypto/sha1"
	"dormcheck/config"
	"dormcheck/database"
	"dormcheck/logic/student"
	"encoding/binary"
	"fmt"
	"log"
	"sort"
	"time"
)

// StartWorker continuously dispatches due tasks with bounded concurrency. New
// deadlines are reloaded while slow requests are still running, rather than
// waiting for an entire batch to finish before scanning again.
func StartWorker() {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	runSignDispatcher(ticker.C, GetPendingTasks, student.ExecuteSignTask, func() int {
		return config.GetInt("task_batch_size", 10)
	})
}

func runSignDispatcher(ticks <-chan time.Time, load func() ([]database.Task, error), execute func(*database.Task) error, concurrency func() int) {
	type completedTask struct {
		id       uint
		activity string
	}
	completed := make(chan completedTask, 100)
	active := make(map[uint]bool)
	byActivity := make(map[string]int)
	var queue []database.Task
	var loadedAt time.Time
	for {
		select {
		case result := <-completed:
			delete(active, result.id)
			byActivity[result.activity]--
		case now, open := <-ticks:
			if !open {
				return
			}
			if now.Sub(loadedAt) >= 5*time.Second {
				tasks, err := load()
				if err != nil {
					log.Printf("查询任务失败: %v", err)
					loadedAt = now
					continue
				}
				queue = queue[:0]
				for _, task := range tasks {
					if !active[task.ID] && isTaskDue(task, now) {
						queue = append(queue, task)
					}
				}
				sort.SliceStable(queue, func(i, j int) bool {
					_, a, _, _ := student.TaskWindowBounds(queue[i], now)
					_, b, _, _ := student.TaskWindowBounds(queue[j], now)
					if !a.Equal(b) {
						return a.Before(b)
					}
					return queue[i].RetryCount < queue[j].RetryCount
				})
				loadedAt = now
			}
			limit := concurrency()
			if limit < 1 {
				limit = 1
			}
			if limit > 100 {
				limit = 100
			}
			if len(active) >= limit {
				continue
			}
			for i, item := range queue {
				// A single activity cannot monopolize the entire station's requests.
				if active[item.ID] || byActivity[item.ActivityID] >= 5 {
					continue
				}
				task := item
				queue = append(queue[:i], queue[i+1:]...)
				active[task.ID] = true
				byActivity[task.ActivityID]++
				go func() {
					defer func() { completed <- completedTask{task.ID, task.ActivityID} }()
					if err := execute(&task); err != nil {
						log.Printf("执行任务失败: task=%d activity=%s: %v", task.ID, task.ActivityID, err)
					}
				}()
				break
			}
		}
	}
}

// GetPendingTasks 获取所有待签到任务
func GetPendingTasks() ([]database.Task, error) {
	now := time.Now()
	lastAttemptCutoff := now.Add(-time.Minute)

	var tasks []database.Task

	err := database.DB.
		Table("tasks AS t").Select("t.*").
		Where(`
			t.enabled = ? AND
			EXISTS (SELECT 1 FROM students s WHERE s.stu_id = t.stu_id AND s.auth_status <> 'locked') AND
			(t.running_at IS NULL OR t.running_at < ?) AND
			(t.activity_state IN ('', 'normal') OR t.activity_override = TRUE) AND
			NOT EXISTS (SELECT 1 FROM student_bans sb WHERE sb.stu_id = t.stu_id AND (sb.expires_at IS NULL OR sb.expires_at > ?)) AND
			EXISTS (SELECT 1 FROM user_students owner JOIN users owner_user ON owner_user.id = owner.user_id
				WHERE owner.stu_id = t.stu_id AND
				(owner_user.banned = FALSE OR (owner_user.ban_expires_at IS NOT NULL AND owner_user.ban_expires_at <= ?))) AND
			t.exec_status != ? AND
			t.retry_count < ? AND
			(t.executed_at IS NULL OR t.executed_at <= ?)
		`, true, now.Add(-student.TaskClaimStaleAfter), now, now, "success", config.GetInt("task_max_retries", 3)+1, lastAttemptCutoff).
		Order(`CASE WHEN EXISTS (SELECT 1 FROM user_students us JOIN users u ON u.id = us.user_id WHERE us.stu_id = t.stu_id AND u.role IN (0, 2, 3) AND (u.banned = FALSE OR (u.ban_expires_at IS NOT NULL AND u.ban_expires_at <= NOW()))) THEN 0 ELSE 1 END, t.sign_time ASC, t.id ASC`).
		Find(&tasks).Error

	return tasks, err
}

func isTaskDue(task database.Task, now time.Time) bool {
	windowStart, _, windowDay, ok := student.TaskWindowBounds(task, now)
	if !ok {
		return false
	}
	base, err := time.ParseInLocation("15:04", task.SignTime, now.Location())
	if err != nil {
		return false
	}
	scheduled := time.Date(windowDay.Year(), windowDay.Month(), windowDay.Day(), base.Hour(), base.Minute(), 0, 0, now.Location())
	if scheduled.Before(windowStart) {
		scheduled = scheduled.Add(24 * time.Hour)
	}
	seed := sha1.Sum([]byte(fmt.Sprintf("%d:%s", task.ID, windowDay.Format("2006-01-02"))))
	spread := int(binary.BigEndian.Uint16(seed[:2]))
	jitter := time.Duration(spread%61-30) * time.Second
	return !now.Before(scheduled.Add(jitter))
}
