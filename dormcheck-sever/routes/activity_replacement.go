package routes

import (
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"dormcheck/logic/student"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

type activityMapping struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type replacementSample struct {
	StuID string `json:"stu_id"`
	Error string `json:"error,omitempty"`
}

type replacementGroup struct {
	From      string              `json:"from"`
	To        string              `json:"to"`
	OldName   string              `json:"old_name"`
	NewName   string              `json:"new_name"`
	TimeRange string              `json:"time_range"`
	StartDate string              `json:"start_date"`
	EndDate   string              `json:"end_date"`
	Count     int                 `json:"count"`
	Samples   []replacementSample `json:"samples"`
	Error     string              `json:"error,omitempty"`
}

type activityReplacementJob struct {
	ID        string             `json:"id"`
	Stage     string             `json:"stage"`
	Message   string             `json:"message"`
	Groups    []replacementGroup `json:"groups"`
	CreatedAt time.Time          `json:"created_at"`
	ExpiresAt time.Time          `json:"expires_at"`
	actorID   int
	originals []database.Task
	updates   []database.Task
}

var replacementJobs = struct {
	sync.Mutex
	job *activityReplacementJob
}{}

// One bounded job per server; no per-student login fanout. The snapshot and
// confirmation token are intentionally invalidated by service restarts.
func registerActivityReplacementRoutes(admin fiber.Router) {
	admin.Get("/activity-replacement-options/:activity_id", func(c *fiber.Ctx) error {
		sourceID := c.Params("activity_id")
		var account database.Student
		now := time.Now()
		err := database.DB.Table("students").Select("students.*").
			Joins("JOIN tasks t ON t.stu_id = students.stu_id").
			Where(`t.activity_id = ? AND students.auth_status <> 'locked'
				AND NOT EXISTS (SELECT 1 FROM student_bans sb WHERE sb.stu_id = students.stu_id AND (sb.expires_at IS NULL OR sb.expires_at > ?))
				AND EXISTS (SELECT 1 FROM user_students us JOIN users u ON u.id = us.user_id WHERE us.stu_id = students.stu_id AND (u.banned = FALSE OR u.ban_expires_at <= ?))`, sourceID, now, now).
			Order("students.last_login DESC, students.stu_id").First(&account).Error
		if err != nil {
			return c.Status(400).JSON(fiber.Map{"error": "原活动没有可用于查询的正常账号"})
		}
		list, err := student.GetStudentActivityListWithSessionRecovery(account.StuID)
		if err != nil {
			return c.Status(400).JSON(fiber.Map{"error": "查询候选活动失败：" + err.Error()})
		}
		options := []fiber.Map{}
		for _, activity := range list {
			if strconv.Itoa(activity.ID) == sourceID {
				continue
			}
			var task database.Task
			if student.PrepareActivityReplacement(&task, strconv.Itoa(activity.ID), []schoollogin.Activity{activity}, now) != nil {
				continue
			}
			options = append(options, fiber.Map{
				"id": task.ActivityID, "name": task.ActivityName, "college": task.ActivityCollege,
				"time_range": task.ActivityTimeRange, "start_date": task.ActivityStartDate, "end_date": task.ActivityEndDate,
			})
		}
		c.Set(fiber.HeaderCacheControl, "no-store")
		return c.JSON(fiber.Map{"sample_stu_id": account.StuID, "activities": options})
	})
	admin.Post("/activity-replacements", func(c *fiber.Ctx) error {
		var body struct {
			Mappings []activityMapping `json:"mappings"`
		}
		if c.BodyParser(&body) != nil {
			return c.Status(400).JSON(fiber.Map{"error": "请求参数无效"})
		}
		if err := validateActivityMappings(body.Mappings); err != nil {
			return c.Status(400).JSON(fiber.Map{"error": err.Error()})
		}
		replacementJobs.Lock()
		defer replacementJobs.Unlock()
		old := replacementJobs.job
		if old != nil && (old.Stage == "checking" || old.Stage == "applying" || (old.Stage == "ready" && time.Now().Before(old.ExpiresAt))) {
			return c.Status(409).JSON(fiber.Map{"error": "已有批量替换正在校验或等待确认，请完成或取消后再试"})
		}
		now := time.Now()
		job := &activityReplacementJob{
			ID: uuid.NewString(), Stage: "checking", Message: "正在按原活动分组抽样校验",
			CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute),
			actorID: c.Locals("userID").(int), Groups: []replacementGroup{},
		}
		replacementJobs.job = job
		go checkActivityReplacement(job.ID, body.Mappings)
		c.Set(fiber.HeaderCacheControl, "no-store")
		return c.Status(202).JSON(job)
	})
	admin.Get("/activity-replacements/:id", func(c *fiber.Ctx) error {
		replacementJobs.Lock()
		defer replacementJobs.Unlock()
		job := replacementJobs.job
		if job == nil || job.ID != c.Params("id") || job.actorID != c.Locals("userID").(int) {
			return c.Status(404).JSON(fiber.Map{"error": "校验记录不存在，请重新校验"})
		}
		if job.Stage == "ready" && time.Now().After(job.ExpiresAt) {
			job.Stage, job.Message = "expired", "校验已过期，请重新校验"
			job.originals, job.updates = nil, nil
		}
		c.Set(fiber.HeaderCacheControl, "no-store")
		return c.JSON(job)
	})
	admin.Delete("/activity-replacements/:id", func(c *fiber.Ctx) error {
		replacementJobs.Lock()
		defer replacementJobs.Unlock()
		job := replacementJobs.job
		if job == nil || job.ID != c.Params("id") || job.actorID != c.Locals("userID").(int) {
			return c.SendStatus(404)
		}
		if job.Stage == "applying" {
			return c.Status(409).JSON(fiber.Map{"error": "正在提交，不能取消"})
		}
		job.Stage, job.Message = "cancelled", "已取消"
		job.originals, job.updates = nil, nil
		return c.JSON(job)
	})
	admin.Post("/activity-replacements/:id/confirm", func(c *fiber.Ctx) error {
		replacementJobs.Lock()
		defer replacementJobs.Unlock()
		job := replacementJobs.job
		if job == nil || job.ID != c.Params("id") || job.actorID != c.Locals("userID").(int) {
			return c.SendStatus(404)
		}
		if job.Stage != "ready" || time.Now().After(job.ExpiresAt) {
			return c.Status(409).JSON(fiber.Map{"error": "校验尚未通过或已过期，请重新校验"})
		}
		job.Stage, job.Message = "applying", "正在提交，任一冲突都会整批回滚"
		go applyActivityReplacement(job.ID)
		return c.Status(202).JSON(job)
	})
}

func validateActivityMappings(mappings []activityMapping) error {
	if len(mappings) == 0 || len(mappings) > 20 {
		return errors.New("每批请填写 1 至 20 组活动替换")
	}
	from, to := map[string]bool{}, map[string]bool{}
	for _, pair := range mappings {
		for _, id := range []string{pair.From, pair.To} {
			value, err := strconv.Atoi(id)
			if err != nil || value <= 0 || strconv.Itoa(value) != id {
				return errors.New("活动 ID 必须为正整数")
			}
		}
		if pair.From == pair.To || from[pair.From] || to[pair.To] {
			return errors.New("活动必须一对一替换，原活动和目标活动均不可重复")
		}
		from[pair.From], to[pair.To] = true, true
	}
	for id := range from {
		if to[id] {
			return errors.New("同一批次不支持链式或循环替换，请分别操作")
		}
	}
	return nil
}

func publishReplacementCheck(id, stage, message string, groups []replacementGroup, originals, updates []database.Task) {
	replacementJobs.Lock()
	defer replacementJobs.Unlock()
	job := replacementJobs.job
	if job == nil || job.ID != id || job.Stage != "checking" {
		return
	}
	job.Stage, job.Message, job.Groups = stage, message, groups
	job.originals, job.updates = originals, updates
	// Evidence has a bounded lifetime, measured from the beginning of sampling.
	// A slow or unavailable upstream cannot yield an indefinitely valid preview.
}

func replacementCheckActive(id string) bool {
	replacementJobs.Lock()
	defer replacementJobs.Unlock()
	return replacementJobs.job != nil && replacementJobs.job.ID == id && replacementJobs.job.Stage == "checking" &&
		time.Now().Before(replacementJobs.job.ExpiresAt)
}

func checkActivityReplacement(id string, mappings []activityMapping) {
	checkActivityReplacementWithQuery(id, mappings, student.GetStudentActivityListWithSessionRecovery, time.Sleep)
}

func checkActivityReplacementWithQuery(id string, mappings []activityMapping, query func(string) ([]schoollogin.Activity, error), wait func(time.Duration)) {
	var originals []database.Task
	sourceIDs := make([]string, 0, len(mappings))
	for _, pair := range mappings {
		sourceIDs = append(sourceIDs, pair.From)
	}
	if err := database.DB.Where("activity_id IN ?", sourceIDs).Order("id").Limit(5001).Find(&originals).Error; err != nil {
		publishReplacementCheck(id, "failed", "读取任务失败", nil, nil, nil)
		return
	}
	if len(originals) > 5000 {
		publishReplacementCheck(id, "failed", "单批最多替换 5000 个任务，请拆分原活动组", nil, nil, nil)
		return
	}
	bySource := map[string][]database.Task{}
	stuIDs := []string{}
	seenStudents := map[string]bool{}
	for _, task := range originals {
		bySource[task.ActivityID] = append(bySource[task.ActivityID], task)
		if !seenStudents[task.StuID] {
			stuIDs = append(stuIDs, task.StuID)
			seenStudents[task.StuID] = true
		}
	}
	var accounts []database.Student
	if len(stuIDs) > 0 {
		if err := database.DB.Select("stu_id", "last_login", "auth_status").Where("stu_id IN ?", stuIDs).Find(&accounts).Error; err != nil {
			publishReplacementCheck(id, "failed", "读取学生状态失败", nil, nil, nil)
			return
		}
	}
	accountByID := map[string]database.Student{}
	for _, account := range accounts {
		accountByID[account.StuID] = account
	}
	// Query only database state for the full queue. This does not call the school.
	var blocked []string
	if len(stuIDs) > 0 {
		err := database.DB.Table("students s").Select("s.stu_id").
			Where("s.stu_id IN ?", stuIDs).
			Where(`s.auth_status = 'locked' OR EXISTS (SELECT 1 FROM student_bans sb WHERE sb.stu_id = s.stu_id AND (sb.expires_at IS NULL OR sb.expires_at > ?)) OR
				NOT EXISTS (SELECT 1 FROM user_students us JOIN users u ON u.id = us.user_id WHERE us.stu_id = s.stu_id AND (u.banned = FALSE OR u.ban_expires_at <= ?))`, time.Now(), time.Now()).
			Pluck("s.stu_id", &blocked).Error
		if err != nil {
			publishReplacementCheck(id, "failed", "检查学生限制失败", nil, nil, nil)
			return
		}
	}
	blockedIDs := map[string]bool{}
	for _, stuID := range blocked {
		blockedIDs[stuID] = true
	}
	groups := make([]replacementGroup, 0, len(mappings))
	updates := make([]database.Task, 0, len(originals))
	cache := map[string][]schoollogin.Activity{}
	queryErrors := map[string]error{}
	allValid := true
	for _, pair := range mappings {
		tasks := bySource[pair.From]
		group := replacementGroup{From: pair.From, To: pair.To, Count: len(tasks), Samples: []replacementSample{}}
		if len(tasks) == 0 {
			group.Error = "原活动没有已挂载任务"
		} else {
			group.OldName = tasks[0].ActivityName
		}
		for _, task := range tasks {
			if task.RunningAt != nil || task.CancelAfterRun {
				group.Error = fmt.Sprintf("任务 %d 正在执行或取消中，请稍后重试", task.ID)
				break
			}
			if _, exists := accountByID[task.StuID]; !exists || blockedIDs[task.StuID] {
				group.Error = fmt.Sprintf("学号 %s 已锁定、被封禁或无正常绑定用户；未执行替换", task.StuID)
				break
			}
		}
		if group.Error == "" {
			var duplicates int64
			err := database.DB.Model(&database.Task{}).Where("activity_id = ? AND stu_id IN (SELECT stu_id FROM tasks WHERE activity_id = ?)", pair.To, pair.From).Count(&duplicates).Error
			if err != nil || duplicates > 0 {
				group.Error = "读取重复任务失败，或队列中已有学生挂载目标活动"
			}
		}
		var reference database.Task
		var targetList []schoollogin.Activity
		if group.Error == "" {
			for _, stuID := range selectReplacementSamples(tasks, accountByID, 3) {
				if !replacementCheckActive(id) {
					publishReplacementCheck(id, "expired", "校验已取消或超时，请重新校验", groups, nil, nil)
					return
				}
				list, cached := cache[stuID]
				err := queryErrors[stuID]
				if !cached && err == nil {
					// At most three accounts per original activity, sequentially;
					// recovery reuses the shared session lock and upstream limiter.
					list, err = query(stuID)
					if err != nil {
						queryErrors[stuID] = err
					} else {
						cache[stuID] = list
					}
					wait(time.Second)
				}
				var prepared database.Task
				if err == nil {
					err = student.PrepareActivityReplacement(&prepared, pair.To, list, time.Now())
				}
				if err == nil && len(group.Samples) > 0 && student.TaskReplacementFingerprint(reference) != student.TaskReplacementFingerprint(prepared) {
					err = errors.New("样本返回的目标活动信息不一致")
				}
				sample := replacementSample{StuID: stuID}
				if err != nil {
					sample.Error = err.Error()
					group.Error = "抽样未通过，请核对目标活动和学生所属范围"
				} else {
					reference, targetList = prepared, list
				}
				group.Samples = append(group.Samples, sample)
			}
		}
		if group.Error == "" {
			group.NewName, group.TimeRange = reference.ActivityName, reference.ActivityTimeRange
			group.StartDate, group.EndDate = reference.ActivityStartDate, reference.ActivityEndDate
			for _, task := range tasks {
				prepared := task
				if err := student.PrepareActivityReplacement(&prepared, pair.To, targetList, time.Now()); err != nil {
					group.Error = err.Error()
					break
				}
				updates = append(updates, prepared)
			}
		}
		if group.Error != "" {
			allValid = false
		}
		groups = append(groups, group)
	}
	if !allValid {
		publishReplacementCheck(id, "failed", "校验未通过，所有任务均未修改", groups, nil, nil)
		return
	}
	// originals are ordered by task ID; updates were assembled by source group.
	sort.Slice(updates, func(i, j int) bool { return updates[i].ID < updates[j].ID })
	if !replacementCheckActive(id) {
		publishReplacementCheck(id, "expired", "校验已超时，请重新校验", groups, nil, nil)
		return
	}
	publishReplacementCheck(id, "ready", "抽样通过，请核对新旧活动。抽样不代表逐学生可见性验证；确认后整批提交。", groups, originals, updates)
}

func selectReplacementSamples(tasks []database.Task, accounts map[string]database.Student, limit int) []string {
	ids, seen := []string{}, map[string]bool{}
	for _, task := range tasks {
		if !seen[task.StuID] {
			ids = append(ids, task.StuID)
			seen[task.StuID] = true
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := accounts[ids[i]].LastLogin, accounts[ids[j]].LastLogin
		if a.Equal(b) {
			return ids[i] < ids[j]
		}
		return a.After(b)
	})
	result, cohorts, selected := []string{}, map[string]bool{}, map[string]bool{}
	// The admission-year prefix is used only to spread samples, never to infer
	// permission. Fill remaining slots with the most recently valid sessions.
	for _, id := range ids {
		prefix := id
		if len(prefix) > 4 {
			prefix = prefix[:4]
		}
		if !cohorts[prefix] && len(result) < limit {
			result = append(result, id)
			cohorts[prefix], selected[id] = true, true
		}
	}
	for _, id := range ids {
		if len(result) >= limit {
			break
		}
		if !selected[id] {
			result = append(result, id)
			selected[id] = true
		}
	}
	return result
}

func applyActivityReplacement(id string) {
	replacementJobs.Lock()
	job := replacementJobs.job
	if job == nil || job.ID != id || job.Stage != "applying" {
		replacementJobs.Unlock()
		return
	}
	originals, updates, actorID := job.originals, job.updates, job.actorID
	replacementJobs.Unlock()
	err := student.ApplyActivityReplacements(originals, updates, actorID)
	replacementJobs.Lock()
	defer replacementJobs.Unlock()
	if err != nil {
		job.Stage, job.Message = "failed", "整批未修改："+err.Error()
		log.Printf("管理员活动批量替换失败: actor=%d job=%s error=%v", actorID, id, err)
	} else {
		job.Stage, job.Message = "done", fmt.Sprintf("已替换 %d 个任务，保留地点和通知邮箱", len(originals))
		parts := []string{}
		for _, group := range job.Groups {
			parts = append(parts, group.From+"→"+group.To)
		}
		log.Printf("管理员活动批量替换完成: actor=%d job=%s tasks=%d mappings=%s", actorID, id, len(originals), strings.Join(parts, ","))
	}
	job.originals, job.updates = nil, nil
}
