package webui

import (
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/a-h/templ"

	"git.nite07.com/nite/workbuddy-gateway/internal/store"
	"git.nite07.com/nite/workbuddy-gateway/internal/tasks"
)

const (
	// taskRunLimit caps each record table. The store retains the newest 500
	// runs; twenty rows per table is what an operator can scan at a glance.
	taskRunLimit = 20
	// taskBatchWindow is how far apart two records of the same kind may sit and
	// still be one batch. A scheduled run walks the account list with a gap
	// between accounts, so its rows spread over a few minutes.
	taskBatchWindow = 10 * time.Minute
)

// taskConfigReadOnly is the exact statement the settings dialog and its save
// response both carry: the configuration has no write path from the UI this
// round, and the page says so instead of faking a save.
const taskConfigReadOnly = "执行时间当前由配置文件 tasks.hours 决定，界面编辑未接入。"

// taskKind is one schedulable task as the page describes it. The wording about
// scope and failure handling matches what internal/tasks actually does; where
// the scheduler has no filtering, the card does not claim any.
type taskKind struct {
	Key     string
	Name    string
	Desc    string
	Scope   string
	Policy  string
	Credits string
}

// taskKindOrder fixes the page order: check-in, activity, keep-alive.
var taskKindOrder = []taskKind{
	{
		Key:     "checkin",
		Name:    "每日签到",
		Desc:    "对每个参与任务的账号调用一次签到接口，成功后积分入账。",
		Scope:   "全部参与任务的账号（标记为跳过任务的凭据除外）",
		Policy:  "失败只记录在执行记录里，不触发冷却",
		Credits: "按上游当日签到奖励，通常 +800",
	},
	{
		Key:     "activity",
		Name:    "活跃上报",
		Desc:    "上报客户端活跃状态，避免账号被判为长期不活跃。",
		Scope:   "全部参与任务的账号",
		Policy:  "失败只记录在执行记录里，不触发冷却",
		Credits: "无积分变化",
	},
	{
		Key:     "keepalive",
		Name:    "令牌保活",
		Desc:    "刷新访问令牌，延长凭证有效期。",
		Scope:   "全部参与任务的账号",
		Policy:  "刷新失败记为失败，账号需要重新登录",
		Credits: "无积分变化",
	},
}

// taskKinds indexes taskKindOrder by key; it is the closed set behind
// /ui/tasks/{key}, so an unknown key is a 404 rather than a silent no-op.
var taskKinds = func() map[string]taskKind {
	m := make(map[string]taskKind, len(taskKindOrder))
	for _, kind := range taskKindOrder {
		m[kind.Key] = kind
	}
	return m
}()

// taskCard is one task card. Hours, Badge and Last are rendered strings so the
// template stays markup.
type taskCard struct {
	Key   string
	Name  string
	Desc  string
	Hours []string
	Wired bool
	Badge string
	Class string
	Last  string
}

// taskRunRow is one row of either record table.
type taskRunRow struct {
	At       time.Time
	TaskKey  string
	TaskName string
	Account  string
	Name     string
	OK       bool
	Elapsed  string
	Detail   string
	Delta    int64
	HasDelta bool
}

// taskConfigView is the read-only execution-settings dialog body.
type taskConfigView struct {
	Key       string
	Name      string
	Desc      string
	Hours     []string
	HoursText string
	Stagger   string
	Scope     string
	Policy    string
	Credits   string
	Notice    string
}

// fillTasks builds the tasks page: three cards, the two record tables and the
// empty states that explain a missing history. Every gap is stated in place
// instead of being rendered as a zero.
func (s *Server) fillTasks(data *page) {
	statuses := s.opts.Pool.Snapshot()
	names := make(map[string]string, len(statuses))
	for _, st := range statuses {
		names[st.UID] = st.Nickname
	}
	data.TaskStagger = "—"
	if s.opts.Tasks != nil {
		data.TaskStagger = fmt.Sprintf("0–%d 分钟", int(tasks.Stagger.Minutes()))
	}

	var all []store.Run
	switch {
	case s.opts.Store == nil:
		data.TaskRunEmpty = "执行记录未启用"
		data.TaskRunDetail = "服务端没有配置存储，执行记录无法写入。"
		data.TaskCheckinEmpty = "执行记录未启用"
		data.TaskCheckinDetail = "服务端没有配置存储，签到记录不可用。"
	default:
		runs, err := s.opts.Store.Runs(0)
		if err != nil {
			log.Printf("ERR: [ui] read runs: %v", err)
			data.TaskRunEmpty = "读取执行记录失败"
			data.TaskRunDetail = err.Error()
			data.TaskCheckinEmpty = "读取执行记录失败"
			data.TaskCheckinDetail = err.Error()
			break
		}
		all = runs
		if len(all) == 0 {
			data.TaskRunEmpty = "还没有执行记录"
			data.TaskRunDetail = "任务每次执行完都会写入一条；点卡片上的「立即执行」跑一次。"
		}
	}

	// The cards look at the full retained history: the newest run of a kind may
	// be older than the rows the tables show.
	cards := make([]taskCard, 0, len(taskKindOrder))
	for _, kind := range taskKindOrder {
		card := taskCard{
			Key: kind.Key, Name: kind.Name, Desc: kind.Desc,
			Badge: "未接入", Class: "uk-badge-secondary",
		}
		if s.opts.Tasks != nil {
			hours := s.opts.Tasks.Hours(kind.Key)
			card.Hours = formatTaskHours(hours)
			card.Wired = true
			if len(hours) > 0 {
				card.Badge, card.Class = "已排程", ""
			} else {
				card.Badge, card.Class = "未排程", "uk-badge-secondary"
			}
		}
		card.Last = lastRunText(all, kind.Key)
		cards = append(cards, card)
	}
	data.TaskCards = cards

	data.TaskRuns = taskRows(all, names, "", taskRunLimit)
	checkins := taskRows(all, names, "checkin", taskRunLimit)
	data.TaskCheckins = checkins
	if data.TaskCheckinEmpty == "" && len(checkins) == 0 {
		data.TaskCheckinEmpty = "还没有签到记录"
		data.TaskCheckinDetail = "签到任务每执行一次，这里就多一行；积分变化按账号池余额的前后差计算。"
	}
}

// taskRows maps store records onto table rows, newest first. An empty task
// keeps every kind.
func taskRows(runs []store.Run, names map[string]string, task string, limit int) []taskRunRow {
	out := make([]taskRunRow, 0, limit)
	for _, run := range runs {
		if task != "" && run.Task != task {
			continue
		}
		if len(out) == limit {
			break
		}
		out = append(out, taskRunRow{
			At:       run.At,
			TaskKey:  run.Task,
			TaskName: taskLabel(run.Task),
			Account:  run.Account,
			Name:     taskAccountName(names, run.Account),
			OK:       run.OK,
			Elapsed:  formatElapsed(run.Elapsed),
			Detail:   run.Detail,
			Delta:    run.Delta,
			HasDelta: run.Delta != 0,
		})
	}
	return out
}

// lastRunText describes the newest run of one kind plus how that batch went.
// The counts cover the records that belong to the same batch, so a run over
// twelve accounts reads "成功 11 个账号" instead of "成功 1 个账号".
func lastRunText(runs []store.Run, task string) string {
	var newest *store.Run
	for i := range runs {
		if runs[i].Task == task {
			newest = &runs[i]
			break
		}
	}
	if newest == nil {
		return "上次执行：— · 还没有执行记录"
	}
	ok, failed := 0, 0
	for _, run := range runs {
		if run.Task != task || !sameBatch(newest.At, run.At) {
			continue
		}
		if run.OK {
			ok++
		} else {
			failed++
		}
	}
	out := fmt.Sprintf("上次执行：%s · 成功 %d 个账号", newest.At.Format("01-02 15:04"), ok)
	if failed > 0 {
		out += fmt.Sprintf(" · 失败 %d 个", failed)
	}
	return out
}

// sameBatch reports whether at belongs to the batch that started at base.
func sameBatch(base, at time.Time) bool {
	gap := base.Sub(at)
	return gap >= 0 && gap <= taskBatchWindow
}

// formatTaskHours renders configured hours as clock labels.
func formatTaskHours(hours []int) []string {
	out := make([]string, 0, len(hours))
	for _, hour := range hours {
		out = append(out, fmt.Sprintf("%02d:00", hour))
	}
	return out
}

// formatElapsed renders a run duration at the precision that matters for the
// magnitude: a single call is milliseconds, a whole batch is seconds.
func formatElapsed(ms int64) string {
	switch {
	case ms < 1000:
		return fmt.Sprintf("%dms", ms)
	case ms < 60_000:
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	default:
		return fmt.Sprintf("%dm%02ds", ms/60_000, (ms%60_000)/1000)
	}
}

// taskLabel turns a stored task key into its display name. An unknown key is
// shown as-is rather than guessed.
func taskLabel(task string) string {
	if kind, ok := taskKinds[task]; ok {
		return kind.Name
	}
	return task
}

// taskAccountName resolves a uid to the pool's nickname, falling back to the
// uid when the account is gone or unnamed.
func taskAccountName(names map[string]string, uid string) string {
	if name := names[uid]; name != "" {
		return name
	}
	return uid
}

// taskConfigOf fills the read-only settings dialog for one kind.
func (s *Server) taskConfigOf(kind taskKind) taskConfigView {
	view := taskConfigView{
		Key: kind.Key, Name: kind.Name, Desc: kind.Desc,
		Scope: kind.Scope, Policy: kind.Policy, Credits: kind.Credits,
		Stagger: "未接入",
	}
	if s.opts.Tasks != nil {
		hours := formatTaskHours(s.opts.Tasks.Hours(kind.Key))
		view.Hours = hours
		view.HoursText = strings.Join(hours, " / ")
		view.Stagger = fmt.Sprintf("0–%d 分钟（按「日期 + 任务名」派生，重启后不变）",
			int(tasks.Stagger.Minutes()))
	}
	return view
}

// taskRun answers the run button: one real execution of the kind, then the
// record tables and the alert slot are patched. The run is synchronous so the
// tables the operator sees already contain its rows; the alert says how it
// went instead of leaving a "started" that never resolves.
func (s *Server) taskRun(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	kind, ok := taskKinds[r.PathValue("key")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	notice := ""
	if s.opts.Tasks == nil {
		notice = "立即执行未接入：服务端没有把任务执行器交给管理界面。"
	} else if sum, err := s.opts.Tasks.RunKind(r.Context(), kind.Key); err != nil {
		log.Printf("WARN: [ui] run %s: %v", kind.Key, err)
		notice = fmt.Sprintf("执行%s失败：%v", kind.Name, err)
	} else {
		notice = fmt.Sprintf("已完成%s：%d 个账号，成功 %d 个，失败 %d 个。",
			kind.Name, sum.Accounts, sum.OK, sum.Failed)
	}
	if !wantsDatastar(r) {
		http.Redirect(w, r, "/ui/tasks", http.StatusSeeOther)
		return
	}
	data := s.pageData(r, "任务")
	s.fillTasks(&data)
	data.TaskNotice = notice
	s.patchTasks(w, data)
}

// taskConfig opens the execution-settings dialog for one kind.
func (s *Server) taskConfig(w http.ResponseWriter, r *http.Request) {
	kind, ok := taskKinds[r.PathValue("key")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !wantsDatastar(r) {
		http.Redirect(w, r, "/ui/tasks", http.StatusSeeOther)
		return
	}
	data := s.pageData(r, "任务")
	data.TaskConfig = s.taskConfigOf(kind)
	s.patchTaskConfig(w, data)
}

// taskConfigSave answers the dialog's save button. The configuration has no
// write path for hours or jitter this round, so the handler states that
// instead of pretending the edit landed.
func (s *Server) taskConfigSave(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	kind, ok := taskKinds[r.PathValue("key")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	data := s.pageData(r, "任务")
	data.TaskConfig = s.taskConfigOf(kind)
	data.TaskConfig.Notice = taskConfigReadOnly
	if !wantsDatastar(r) {
		http.Redirect(w, r, "/ui/tasks", http.StatusSeeOther)
		return
	}
	s.patchTaskConfig(w, data)
}

// patchTasks sends the four fragments a run invalidates: the alert, the cards
// (their "上次执行" line moves) and the two record tables.
func (s *Server) patchTasks(w http.ResponseWriter, data page) {
	parts := []struct {
		selector  string
		component templ.Component
	}{
		{"#tasks-alert", TasksAlert(data)},
		{"#tasks-cards", TasksCards(data)},
		{"#tasks-runs", TasksRuns(data)},
		{"#tasks-checkins", TasksCheckins(data)},
	}
	frags := make([]string, len(parts))
	for i, part := range parts {
		frag, err := fragment(part.component)
		if err != nil {
			log.Printf("ERR: [ui] render %s: %v", part.selector, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		frags[i] = frag
	}
	sse := newSSE(w)
	for i, part := range parts {
		sse.mergeFragments(part.selector, "outer", frags[i])
	}
}

// patchTaskConfig replaces the dialog body. The fragment re-runs the open
// helper, which is a no-op while the dialog is already open and opens it on a
// fresh settings click.
func (s *Server) patchTaskConfig(w http.ResponseWriter, data page) {
	frag, err := fragment(TasksConfigDialog(data))
	if err != nil {
		log.Printf("ERR: [ui] render TasksConfigDialog: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	newSSE(w).mergeFragments("#task-config-panel", "inner", frag)
}
