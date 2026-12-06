package webui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/a-h/templ"

	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// settingsPromptDefault is the fallback system message the payload builder
// inserts when a request carries no system message at all. It is a constant in
// internal/upstream (the upstream fingerprint requires that exact sentence),
// not a configuration key, so the page shows it read-only instead of editing
// it.
const settingsPromptDefault = "You are a helpful assistant."

// errNoConfigPath is reported when the server was built without the path of the
// config file. The page still renders — hiding the form would be worse — but a
// save refuses instead of guessing which file to overwrite.
var errNoConfigPath = errors.New("服务端没有把 config.json 路径交给管理界面")

// settingOption is one choice of a select control.
type settingOption struct {
	Value string
	Label string
}

// settingRow is one line of the settings page: what the key is, what it does
// and the control that edits it. Kind picks the control template; every other
// field is only read by the rows of that kind.
type settingRow struct {
	// Field is the form field name and, for all but the prompt trigger, the
	// JSON path of the key. Key is what the page displays.
	Field string
	Key   string
	Name  string
	Hint  string
	Kind  string // text | password | number | select | toggle | chips | textarea | prompt
	Value string
	// Placeholder only matters for text and password rows.
	Placeholder string
	Checked     bool
	Options     []settingOption
	Values      []string
	// Pairs carries a from→to table: the editable rows of an extra-rewrite
	// row or the read-only built-in table.
	Pairs [][2]string
	// Diffs is the read-only presentation of Pairs: the common edges and the
	// changed middle of each rewrite, so a one-word change is visible.
	Diffs []rewriteDiff
	// Numeric restricts a chips row to whole numbers (the hour lists).
	Numeric bool
	// Step is the step attribute of a number control.
	Step string
	// Width is the width class of a text/number/select control.
	Width string
	// ChipID and ChipInputID name the two elements the add/remove script
	// addresses; Go builds them so the template never concatenates strings.
	ChipID      string
	ChipInputID string
	AddLabel    string
	// PairField and PairBoxID are the pairs-row equivalent: PairField is the
	// name prefix of the two inputs of a row ("<prefix>.from"/".to") and
	// PairBoxID names the element the add/remove script appends to.
	PairField string
	PairBoxID string
}

// rewriteDiff splits one from→to rewrite into the common prefix, the changed
// middle and the common suffix. The built-in table renders the middle with a
// highlight; otherwise a rewrite that adds one word looks like a no-op.
type rewriteDiff struct {
	FromBefore, FromChanged, FromAfter string
	ToBefore, ToChanged, ToAfter       string
}

func rewriteDiffOf(from, to string) rewriteDiff {
	fr, tr := []rune(from), []rune(to)
	prefix := 0
	for prefix < len(fr) && prefix < len(tr) && fr[prefix] == tr[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(fr)-prefix && suffix < len(tr)-prefix &&
		fr[len(fr)-1-suffix] == tr[len(tr)-1-suffix] {
		suffix++
	}
	return rewriteDiff{
		FromBefore:  string(fr[:prefix]),
		FromChanged: string(fr[prefix : len(fr)-suffix]),
		FromAfter:   string(fr[len(fr)-suffix:]),
		ToBefore:    string(tr[:prefix]),
		ToChanged:   string(tr[prefix : len(tr)-suffix]),
		ToAfter:     string(tr[len(tr)-suffix:]),
	}
}

// settingGroup is one card of the page. The six groups follow the signed-off
// draft: service, request and protocol, upstream, account pool, admin UI,
// scheduled tasks.
type settingGroup struct {
	Title string
	Note  string
	Rows  []settingRow
}

// settingsView is the state of the settings page and of every patch it
// produces. Path is empty when the server has no config path; the form then
// warns that a save cannot land.
type settingsView struct {
	Path   string
	Groups []settingGroup
	Prompt string
	// Notice is the text of the alert slot; Alert is its modifier
	// ("uk-alert-warning" or "uk-alert-destructive"), empty for the neutral
	// success alert.
	Notice string
	Alert  string
}

// ---- row builders -----------------------------------------------------

func rowText(field, name, hint, value, width string) settingRow {
	return settingRow{Field: field, Key: field, Name: name, Hint: hint, Kind: "text", Value: value, Width: width}
}

// rowDuration is a text row whose value must parse as a Go duration. Validate
// already enforces that; the control is a text input because "2h" and "600s"
// are both valid and a number input would force an arbitrary unit.
func rowDuration(field, name, hint, value string) settingRow {
	return rowText(field, name, hint, value, "ctl-w-sm")
}

func rowTextarea(field, name, hint, value string) settingRow {
	return settingRow{Field: field, Key: field, Name: name, Hint: hint, Kind: "textarea", Value: value}
}

// rowPassword is a masked field. key is separate from field for the admin
// password: the form carries the plain text under ui.password and the server
// hashes it into ui.password_hash, which is the key the page names.
func rowPassword(field, key, name, hint, placeholder, width string) settingRow {
	return settingRow{
		Field: field, Key: key, Name: name, Hint: hint, Kind: "password",
		Placeholder: placeholder, Width: width,
	}
}

func rowNumber(field, name, hint string, value int) settingRow {
	return settingRow{
		Field: field, Key: field, Name: name, Hint: hint, Kind: "number",
		Value: strconv.Itoa(value), Step: "1", Width: "ctl-w-sm",
	}
}

func rowCredit(field, name, hint string, value int64) settingRow {
	return settingRow{
		Field: field, Key: field, Name: name, Hint: hint, Kind: "number",
		Value: strconv.FormatInt(value, 10), Step: "1", Width: "ctl-w-sm",
	}
}

func rowFloat(field, name, hint string, value float64) settingRow {
	return settingRow{
		Field: field, Key: field, Name: name, Hint: hint, Kind: "number",
		Value: strconv.FormatFloat(value, 'f', -1, 64), Step: "0.1", Width: "ctl-w-sm",
	}
}

func rowToggle(field, name, hint string, checked bool) settingRow {
	return settingRow{Field: field, Key: field, Name: name, Hint: hint, Kind: "toggle", Checked: checked}
}

func rowSelect(field, name, hint, value string, options ...settingOption) settingRow {
	return settingRow{
		Field: field, Key: field, Name: name, Hint: hint, Kind: "select",
		// Wide enough for the longest option label ("不注入（保留客户端原文）")
		// without cutting it off inside the closed control.
		Value: value, Options: options, Width: "ctl-w-lg",
	}
}

func rowChips(field, name, hint, placeholder string, values []string, numeric bool) settingRow {
	slug := strings.NewReplacer(".", "-", "_", "-").Replace(field)
	row := settingRow{
		Field: field, Key: field, Name: name, Hint: hint, Kind: "chips",
		Values: values, Numeric: numeric, Placeholder: placeholder,
		ChipID: "chips-" + slug, ChipInputID: "input-" + slug,
		AddLabel: "加入" + name,
	}
	return row
}

// rowPairs edits a list of from→to replacements. The two columns ride in two
// parallel repeated form fields, so a row deleted in the browser removes both
// halves and the server can zip them back without renumbering anything.
func rowPairs(field, name, hint string, pairs [][2]string) settingRow {
	slug := strings.NewReplacer(".", "-", "_", "-").Replace(field)
	return settingRow{
		Field: field, Key: field, Name: name, Hint: hint, Kind: "pairs",
		Pairs: pairs, PairField: field, PairBoxID: "pairs-" + slug,
	}
}

// rowSection is a sub-heading inside a group card. It carries no control: the
// rows after it belong together, but the card is the unit that groups keys.
func rowSection(name, hint string) settingRow {
	return settingRow{Name: name, Hint: hint, Kind: "section"}
}

// rowReadonly shows the compiled-in fingerprint lists. They are not form
// fields: the table follows the release, and showing it is what tells an
// operator whether a word they are about to add is already covered.
func rowReadonly(name, hint string, features []string, rewrites [][2]string) settingRow {
	shown := make([]string, len(features))
	for i, f := range features {
		shown[i] = escapeInvisible(f)
	}
	diffs := make([]rewriteDiff, len(rewrites))
	for i, rw := range rewrites {
		d := rewriteDiffOf(rw[0], rw[1])
		d.FromBefore, d.FromChanged, d.FromAfter = escapeInvisible(d.FromBefore), escapeInvisible(d.FromChanged), escapeInvisible(d.FromAfter)
		d.ToBefore, d.ToChanged, d.ToAfter = escapeInvisible(d.ToBefore), escapeInvisible(d.ToChanged), escapeInvisible(d.ToAfter)
		diffs[i] = d
	}
	return settingRow{
		Key: "只读", Name: name, Hint: hint, Kind: "readonly",
		Values: shown, Pairs: rewrites, Diffs: diffs,
	}
}

// escapeInvisible spells out characters a reader cannot see, so a pair that
// differs only in a zero-width space or a lookalike letter stops looking like
// it rewrites nothing.
func escapeInvisible(s string) string {
	clean := true
	for _, r := range s {
		if r == '\u200b' || r == '\u200c' || r == '\u200d' || r == '\ufeff' || (r < 0x20 && r != '\t') {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\u200b':
			b.WriteString("⟨零宽空格⟩")
		case '\u200c':
			b.WriteString("⟨零宽非连接⟩")
		case '\u200d':
			b.WriteString("⟨零宽连接⟩")
		case '\ufeff':
			b.WriteString("⟨BOM⟩")
		default:
			if r < 0x20 && r != '\t' {
				b.WriteString(fmt.Sprintf("⟨0x%02x⟩", r))
				continue
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

// The two read-only list lengths, formatted here so the template needs no
// strconv import.
func (r settingRow) featureCount() string { return strconv.Itoa(len(r.Values)) + " 条" }
func (r settingRow) rewriteCount() string { return strconv.Itoa(len(r.Pairs)) + " 组" }

func rowPrompt(name, hint string) settingRow {
	return settingRow{Key: "只读", Name: name, Hint: hint, Kind: "prompt"}
}

// selectValue is the value a dropdown should start on. A config that never set
// the key holds "", which matches no option; the control then falls back to the
// first option, which is what the native <select> showed and what the save
// handler would write if the operator left it alone.
func (r settingRow) selectValue() string {
	for _, o := range r.Options {
		if o.Value == r.Value {
			return r.Value
		}
	}
	if len(r.Options) > 0 {
		return r.Options[0].Value
	}
	return r.Value
}

// controlClass is the wrapper class of one row's control.
func (r settingRow) controlClass() string {
	switch r.Kind {
	case "chips":
		return "setting-control stack-control"
	case "textarea", "pairs", "readonly":
		return "setting-control grow-control"
	default:
		return "setting-control"
	}
}

// alertClass is the class of the alert slot's message.
func (d settingsView) alertClass() string {
	if d.Alert == "" {
		return "uk-alert"
	}
	return "uk-alert " + d.Alert
}

// ---- the six groups ---------------------------------------------------

// settingsGroups renders every key of Config. The JSON paths match
// config.example.json and the struct tags in internal/config.
func settingsGroups(cfg config.Config) []settingGroup {
	return []settingGroup{
		{
			Title: "服务",
			Note:  "重启后生效",
			Rows: []settingRow{
				rowText("listen", "监听地址", "网关对外提供 HTTP 服务的地址与端口。", cfg.Listen, "ctl-w-lg"),
				rowPassword("api_key", "api_key", "API 密钥", "调用 /v1 时的 Bearer 密钥；留空表示保持当前密钥不变。", "留空保持当前密钥", "ctl-w-lg"),
				rowText("auth_dir", "账号目录", "账号凭证目录；启动时加载，之后每 5 秒同步一次。", cfg.AuthDir, "ctl-w-lg"),
				rowText("state_file", "状态文件", "冷却、熔断与计数落盘的位置。", cfg.StateFile, "ctl-w-lg"),
				rowChips("models", "模型白名单", "对外暴露的模型 ID；留空表示全部可用。", "模型 ID", cfg.Models, false),
			},
		},
		{
			Title: "请求与协议",
			Note:  "重启后生效",
			Rows: []settingRow{
				rowToggle("rate_limit.enabled", "限流", "按 API 密钥计数的令牌桶；超出返回 429 并带 Retry-After。", cfg.RateLimit.Enabled),
				rowNumber("rate_limit.per_minute", "每分钟请求数", "限流开启时每分钟补充的额度；空闲额度可一次性用完。", cfg.RateLimit.PerMinute),
				rowSelect("prompt.mode", "系统提示词", "改写发往上游的 system 消息的方式：不注入、追加或覆盖。", cfg.Prompt.Mode,
					settingOption{"off", "不注入（保留客户端原文）"},
					settingOption{"append", "追加（保留原文，接上提示词内容）"},
					settingOption{"override", "覆盖（整条替换）"},
				),
				rowTextarea("prompt.text", "提示词内容", "追加时接在客户端原文之后，覆盖时整条替换；模式为不注入时忽略。", cfg.Prompt.Text),
				rowPrompt("默认系统提示词", "客户端没有 system 消息时网关补的那一句，只读。"),
			},
		},
		{
			Title: "上游 CodeBuddy",
			Note:  "重启后生效",
			Rows: []settingRow{
				rowText("upstream.base_url", "国服地址", "国服 chat base；留空使用内置默认。", cfg.Upstream.BaseURL, "ctl-w-lg"),
				rowText("upstream.global_base_url", "国际服地址", "国际服 chat base；留空使用内置默认。", cfg.Upstream.GlobalBaseURL, "ctl-w-lg"),
				rowToggle("upstream.global_enabled", "启用国际服", "允许使用 workbuddy.ai 账号；关闭后国际服账号不参与轮换。", cfg.Upstream.GlobalEnabled),
				rowDuration("upstream.timeout", "请求超时", "单次请求的总超时，Go duration（如 120s）。", cfg.Upstream.Timeout),
				rowDuration("upstream.header_timeout", "响应头超时", "等待上游响应头的超时。", cfg.Upstream.HeaderTimeout),
				rowDuration("upstream.idle_timeout", "空闲连接超时", "连接池里空闲连接的保留时间。", cfg.Upstream.IdleTimeout),
				rowText("upstream.user_agent", "User-Agent", "显式覆盖出站 UA；留空按 ua_style 拼装。", cfg.Upstream.UserAgent, "ctl-w-lg"),
				rowText("upstream.client_version", "客户端版本", "UA 中的 WorkBuddy 版本段；留空用内置 5.11.3。", cfg.Upstream.ClientVersion, "ctl-w-sm"),
				rowText("upstream.cli_version", "CLI 版本", "仅 ua_style=cli 时出现在 UA 里；留空用内置值。", cfg.Upstream.CliVersion, "ctl-w-sm"),
				rowSelect("upstream.ua_style", "UA 风格", "出站 UA 的拼装形态：桌面端单段式，或 CLI 三段式。", cfg.Upstream.UAStyle,
					uaStyleOptions(cfg.Upstream.UAStyle)...,
				),
				rowText("upstream.device_token", "设备令牌", "覆盖内置设备令牌；留空使用内置派生。", cfg.Upstream.DeviceToken, "ctl-w"),
				rowToggle("upstream.passthrough_ip", "透传客户端 IP", "把调用方 IP 透传给上游；关闭则使用本机地址。", cfg.Upstream.PassthroughIP),
				rowSection("指纹净化", "上游按逐字匹配拦截客户端模板句；内置项随版本更新，这里补的词来自 config.json，叠加在内置项之上。"),
				rowSelect("upstream.sanitize", "请求体净化", "清理客户端注入的模板句与工具描述，保持上游指纹一致；跟随内置默认即为开启。",
					triStateValue(cfg.Upstream.Sanitize), triStateOptions()...),
				rowChips("features.sanitize_extra_features", "额外特征串", "任一命中即进入净化；上游新增黑名单词时加一条特征串，不必改代码。",
					"特征串", cfg.Features.SanitizeExtraFeatures, false),
				rowPairs("features.sanitize_extra_rewrites", "额外替换对", "命中后逐字替换：原串换成替换串，只改一个词即可，不要整段重写语义。两列都留空的行会被忽略。",
					rewriteTable(cfg.Features.SanitizeExtraRewrites)),
				rowReadonly("内置项", "内置项随版本更新，不在此编辑；上面的额外项叠加在它们之后。",
					upstream.BuiltinSanitizeFeatures(), upstream.BuiltinSanitizeRewrites()),
				rowSelect("upstream.gzip", "请求压缩（gzip）", "压缩发往上游的请求体，仅超过阈值时压缩；跟随内置默认即为开启。",
					triStateValue(cfg.Upstream.Gzip), triStateOptions()...),
			},
		},
		{
			Title: "账号池",
			Note:  "重启后生效",
			Rows: []settingRow{
				rowNumber("pool.max_in_flight", "单账号并发", "同一账号同时进行的请求数上限。", cfg.Pool.MaxInFlight),
				rowDuration("pool.min_pick_gap", "最小选取间隔", "两次账号选取之间的最小间隔，缓解上游限流。", cfg.Pool.MinPickGap),
				rowDuration("pool.soft_cooldown", "软冷却", "触发上游限流后的基础冷却时间。", cfg.Pool.SoftCooldown),
				rowDuration("pool.soft_cooldown_max", "软冷却上限", "连续限流时冷却按指数增长，这里是上限。", cfg.Pool.SoftCooldownMax),
				rowDuration("pool.hard_cooldown", "硬冷却", "鉴权失败、封禁等致命错误后的冷却。", cfg.Pool.HardCooldown),
				rowNumber("pool.breaker_threshold", "熔断阈值", "连续失败达到该次数后暂停使用账号；0 关闭熔断。", cfg.Pool.BreakerThreshold),
				rowDuration("pool.breaker_cooldown", "熔断冷却", "熔断后的恢复等待时间。", cfg.Pool.BreakerCooldown),
				rowFloat("pool.idle_weight_per_hour", "空闲加权", "账号闲置越久越优先被选中；这里是每小时的权重增量。", cfg.Pool.IdleWeightPerHour),
				rowFloat("pool.idle_weight_max", "加权上限", "空闲加权能达到的最大倍数。", cfg.Pool.IdleWeightMax),
				rowToggle("pool.session_affinity", "会话粘性", "同一会话固定路由到同一账号，绑定随成功请求续期。", cfg.Pool.SessionAffinity),
				rowDuration("pool.affinity_ttl", "粘性时长", "会话绑定在无请求后的保留时间。", cfg.Pool.AffinityTTL),
				rowCredit("pool.credit_floor", "保底积分", "余额低于该值的账号退出轮换，留给签到恢复。", cfg.Pool.CreditFloor),
				rowNumber("pool.expiry_warn_days", "预警天数", "按观测消耗速度推算的「预计耗尽天数」小于该值时标出；0 关闭。", cfg.Pool.ExpiryWarnDays),
				rowToggle("pool.prefer_expiring", "临期账号优先", "同一优先级内先选预计耗尽天数不超过「预警天数」的账号；需「预警天数」大于 0。", cfg.Pool.PreferExpiring),
			},
		},
		{
			Title: "管理界面",
			Note:  "重启后生效",
			Rows: []settingRow{
				rowToggle("ui.enabled", "启用管理界面", "关闭并重启后 /ui 一律 404，只能改配置文件恢复。", cfg.UI.Enabled),
				rowPassword("ui.password", "ui.password_hash", "管理员密码", "只存 pbkdf2 哈希，界面不回显；留空表示不修改，填写即写入新哈希。", "留空不修改", "ctl-w-lg"),
				rowDuration("ui.session_ttl", "会话时长", "管理员登录后的会话有效期。", cfg.UI.SessionTTL),
			},
		},
		{
			Title: "定时任务",
			Note:  "重启后生效",
			Rows: []settingRow{
				rowToggle("tasks.enabled", "启用定时任务", "关闭后签到、活跃上报、令牌保活都不再执行。", cfg.Tasks.Enabled),
				rowText("tasks.dir", "任务脚本目录", "任务脚本所在目录。", cfg.Tasks.Dir, "ctl-w"),
				rowChips("tasks.hours.checkin", "每日签到时间", "每天执行签到的整点（0–23），可多个。", "", settingsHours(cfg.Tasks.Hours["checkin"]), true),
				rowChips("tasks.hours.activity", "活跃上报时间", "每天执行活跃上报的整点（0–23）。", "", settingsHours(cfg.Tasks.Hours["activity"]), true),
				rowChips("tasks.hours.keepalive", "令牌保活时间", "每天执行令牌保活的整点（0–23）。", "", settingsHours(cfg.Tasks.Hours["keepalive"]), true),
			},
		},
	}
}

// uaStyleOptions offers the two values internal/upstream understands. An empty
// value means the built-in desktop form; an unrecognised value the file already
// holds is kept as an extra choice so a save does not silently rewrite it.
func uaStyleOptions(current string) []settingOption {
	options := []settingOption{
		{"", "默认（桌面端单段式）"},
		{"cli", "CLI（三段式）"},
	}
	if current == "" || current == "cli" {
		return options
	}
	return append(options, settingOption{current, current + "（当前值，未知风格）"})
}

// triStateOptions is the control for the *bool keys: nil means "use the
// built-in default", which a two-state switch cannot express.
func triStateOptions() []settingOption {
	return []settingOption{
		{"", "跟随内置默认"},
		{"true", "强制开启"},
		{"false", "强制关闭"},
	}
}

func triStateValue(v *bool) string {
	switch {
	case v == nil:
		return ""
	case *v:
		return "true"
	default:
		return "false"
	}
}

func settingsHours(hours []int) []string {
	out := make([]string, 0, len(hours))
	for _, hour := range hours {
		out = append(out, strconv.Itoa(hour))
	}
	return out
}

// rewriteTable flattens the configured pairs into the [from, to] shape the
// rows and the read-only list both render.
func rewriteTable(rewrites []config.SanitizeRewrite) [][2]string {
	out := make([][2]string, 0, len(rewrites))
	for _, rw := range rewrites {
		out = append(out, [2]string{rw.From, rw.To})
	}
	return out
}

// ---- page state -------------------------------------------------------

// settingsPage builds the page state from one configuration. The form always
// renders the configuration passed in, not the one in effect: a save that
// failed must not replace the values the operator just typed, and a reset must
// show defaults without touching the running server.
func (s *Server) settingsPage(r *http.Request, cfg config.Config, notice, alert string) SettingsPage {
	base := s.pageData(r, "设置")
	return SettingsPage{
		Shell: ShellData{
			Title:   base.Title,
			View:    "settings",
			Dark:    base.Dark,
			CSRF:    base.CSRF,
			Version: base.Version,
		},
		Settings: settingsView{
			Path:   s.opts.ConfigPath,
			Groups: settingsGroups(cfg),
			Prompt: settingsPromptDefault,
			Notice: notice,
			Alert:  alert,
		},
	}
}

// renderSettingsPage answers a plain browser request with the whole document.
func (s *Server) renderSettingsPage(w http.ResponseWriter, r *http.Request, cfg config.Config, notice, alert string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	renderComponent(w, r, SettingsPageView(s.settingsPage(r, cfg, notice, alert)))
}

// renderComponent renders one templ component into w. A render failure can
// only be logged: the status line is already on the wire by then.
func renderComponent(w http.ResponseWriter, r *http.Request, c templ.Component) {
	if err := c.Render(r.Context(), w); err != nil {
		log.Printf("ERR: [ui] render templ: %v", err)
	}
}

// fragment renders a templ component to a string, which is what the SSE
// handlers need: Datastar patches carry markup, not a whole response body.
func fragment(c templ.Component) (string, error) {
	var buf bytes.Buffer
	if err := c.Render(context.Background(), &buf); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// configNow returns the configuration the page renders. Options is a value, so
// a successful save swaps the in-memory copy under a lock: requests are served
// concurrently. The copy is treated as immutable afterwards.
func (s *Server) configNow() config.Config {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.opts.Config
}

func (s *Server) setConfig(cfg config.Config) {
	s.cfgMu.Lock()
	s.opts.Config = cfg
	s.opts.PasswordHash = cfg.UI.PasswordHash
	s.cfgMu.Unlock()
}

// ---- form parsing -----------------------------------------------------

// settingsConfigFromForm rebuilds a Config from a submitted settings form. cur
// supplies the values the form deliberately does not echo: api_key and the
// password hash are secrets, so a blank field means "keep what is already
// set". Every other key is taken from the form, which is what makes saving a
// whole-config replace instead of a patch.
func settingsConfigFromForm(r *http.Request, cur config.Config) (config.Config, error) {
	cfg := cur
	form := r.PostForm
	// The browser submits the whole form, marked by settings.full. Without the
	// marker (a partial POST, from curl or a future fragment) only the fields
	// that are present change: an unchecked checkbox is absent from FormData,
	// so treating every missing key as false would silently turn off each
	// switch and wipe the schedules because the caller sent one field.
	full := form.Get("settings.full") == "1"
	value := func(name string) (string, bool) {
		vs, ok := form[name]
		if !ok || len(vs) == 0 {
			return "", false
		}
		return vs[0], true
	}
	text := func(name string) (string, bool) {
		v, ok := value(name)
		return strings.TrimSpace(v), ok
	}

	if v, ok := text("listen"); ok {
		cfg.Listen = v
	}
	// A blank api_key keeps the current key: the field is a password input and
	// never echoes the secret, so an empty submit is the normal case.
	if v, ok := text("api_key"); ok && v != "" {
		cfg.APIKey = v
	}
	if v, ok := text("auth_dir"); ok {
		cfg.AuthDir = v
	}
	if v, ok := text("state_file"); ok {
		cfg.StateFile = v
	}
	// The model chips are a repeated field with the same absent-means-empty
	// problem as the schedules, so they only follow a whole-form submit.
	if full {
		cfg.Models = formList(form["models"])
	}

	if full {
		cfg.RateLimit.Enabled = formBool(form, "rate_limit.enabled")
	}
	if n, ok, err := formInt(form, "rate_limit.per_minute"); err != nil {
		return cfg, err
	} else if ok {
		cfg.RateLimit.PerMinute = n
	}

	if v, ok := text("prompt.mode"); ok {
		cfg.Prompt.Mode = v
	}
	if v, ok := value("prompt.text"); ok {
		cfg.Prompt.Text = v
	}

	up := []struct {
		field string
		dst   *string
	}{
		{"upstream.base_url", &cfg.Upstream.BaseURL},
		{"upstream.global_base_url", &cfg.Upstream.GlobalBaseURL},
		{"upstream.timeout", &cfg.Upstream.Timeout},
		{"upstream.header_timeout", &cfg.Upstream.HeaderTimeout},
		{"upstream.idle_timeout", &cfg.Upstream.IdleTimeout},
		{"upstream.user_agent", &cfg.Upstream.UserAgent},
		{"upstream.client_version", &cfg.Upstream.ClientVersion},
		{"upstream.cli_version", &cfg.Upstream.CliVersion},
		{"upstream.ua_style", &cfg.Upstream.UAStyle},
		{"upstream.device_token", &cfg.Upstream.DeviceToken},
	}
	for _, f := range up {
		if v, ok := text(f.field); ok {
			*f.dst = v
		}
	}
	if full {
		cfg.Upstream.GlobalEnabled = formBool(form, "upstream.global_enabled")
		cfg.Upstream.PassthroughIP = formBool(form, "upstream.passthrough_ip")
	}
	if v, ok := text("upstream.sanitize"); ok {
		p, err := parseTriState("upstream.sanitize", v)
		if err != nil {
			return cfg, err
		}
		cfg.Upstream.Sanitize = p
	}
	if v, ok := text("upstream.gzip"); ok {
		p, err := parseTriState("upstream.gzip", v)
		if err != nil {
			return cfg, err
		}
		cfg.Upstream.Gzip = p
	}
	// The two sanitiser lists are repeated fields with the same
	// absent-means-empty problem as the chips above: only a whole-form submit
	// can clear them, so they follow settings.full.
	if full {
		cfg.Features.SanitizeExtraFeatures = formList(form["features.sanitize_extra_features"])
		pairs, err := formRewritePairs(form, "features.sanitize_extra_rewrites")
		if err != nil {
			return cfg, err
		}
		cfg.Features.SanitizeExtraRewrites = pairs
	}

	poolInts := []struct {
		field string
		dst   *int
	}{
		{"pool.max_in_flight", &cfg.Pool.MaxInFlight},
		{"pool.breaker_threshold", &cfg.Pool.BreakerThreshold},
		{"pool.expiry_warn_days", &cfg.Pool.ExpiryWarnDays},
	}
	for _, f := range poolInts {
		n, ok, err := formInt(form, f.field)
		if err != nil {
			return cfg, err
		}
		if ok {
			*f.dst = n
		}
	}
	poolTexts := []struct {
		field string
		dst   *string
	}{
		{"pool.min_pick_gap", &cfg.Pool.MinPickGap},
		{"pool.soft_cooldown", &cfg.Pool.SoftCooldown},
		{"pool.soft_cooldown_max", &cfg.Pool.SoftCooldownMax},
		{"pool.hard_cooldown", &cfg.Pool.HardCooldown},
		{"pool.breaker_cooldown", &cfg.Pool.BreakerCooldown},
		{"pool.affinity_ttl", &cfg.Pool.AffinityTTL},
	}
	for _, f := range poolTexts {
		if v, ok := text(f.field); ok {
			*f.dst = v
		}
	}
	poolFloats := []struct {
		field string
		dst   *float64
	}{
		{"pool.idle_weight_per_hour", &cfg.Pool.IdleWeightPerHour},
		{"pool.idle_weight_max", &cfg.Pool.IdleWeightMax},
	}
	for _, f := range poolFloats {
		v, ok, err := formFloat(form, f.field)
		if err != nil {
			return cfg, err
		}
		if ok {
			*f.dst = v
		}
	}
	if n, ok, err := formInt64(form, "pool.credit_floor"); err != nil {
		return cfg, err
	} else if ok {
		cfg.Pool.CreditFloor = n
	}
	if full {
		cfg.Pool.SessionAffinity = formBool(form, "pool.session_affinity")
		cfg.Pool.PreferExpiring = formBool(form, "pool.prefer_expiring")
	}

	if full {
		cfg.UI.Enabled = formBool(form, "ui.enabled")
	}
	if v, ok := text("ui.session_ttl"); ok {
		cfg.UI.SessionTTL = v
	}
	// A blank password leaves the stored hash alone; anything else is hashed
	// here and never stored in clear text.
	if pw, ok := value("ui.password"); ok && strings.TrimSpace(pw) != "" {
		hash, err := config.HashPassword(pw)
		if err != nil {
			return cfg, fmt.Errorf("ui.password_hash：%w", err)
		}
		cfg.UI.PasswordHash = hash
	}

	if full {
		cfg.Tasks.Enabled = formBool(form, "tasks.enabled")
	}
	if v, ok := text("tasks.dir"); ok {
		cfg.Tasks.Dir = v
	}
	if full {
		hours, err := formHours(form, cur.Tasks.Hours)
		if err != nil {
			return cfg, err
		}
		cfg.Tasks.Hours = hours
	}
	return cfg, nil
}

// formList reads a repeated field (the chips controls) into a cleaned slice,
// dropping blanks and duplicates while keeping the operator's order.
func formList(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// formRewritePairs rebuilds the from→to table. The browser submits the two
// columns as two repeated fields in row order, so the lists are zipped here.
// A row with both sides blank is a row the operator added and did not use; it
// disappears on save. A row with one side blank is a mistake and is reported
// instead of dropped, because dropping it would look like the rewrite landed.
func formRewritePairs(form url.Values, prefix string) ([]config.SanitizeRewrite, error) {
	froms := form[prefix+".from"]
	tos := form[prefix+".to"]
	if len(froms) != len(tos) {
		return nil, fmt.Errorf("%s：表单里有 %d 个原串和 %d 个替换串，两列数量对不上，请刷新页面重新填写", prefix, len(froms), len(tos))
	}
	if len(froms) == 0 {
		return nil, nil
	}
	out := make([]config.SanitizeRewrite, 0, len(froms))
	for i := range froms {
		from, to := strings.TrimSpace(froms[i]), strings.TrimSpace(tos[i])
		switch {
		case from == "" && to == "":
			continue
		case from == "":
			return nil, fmt.Errorf("%s 第 %d 行：原串不能为空（替换串是 %q）", prefix, i+1, to)
		case from == to:
			return nil, fmt.Errorf("%s 第 %d 行：原串和替换串相同（%q），改写不会生效", prefix, i+1, from)
		}
		out = append(out, config.SanitizeRewrite{From: from, To: to})
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// formHours rebuilds the three hour lists. Kinds the page does not render are
// carried over from cur so a custom key in the file is not silently dropped.
func formHours(form url.Values, cur map[string][]int) (map[string][]int, error) {
	out := make(map[string][]int, len(cur)+3)
	for kind, list := range cur {
		switch kind {
		case "checkin", "activity", "keepalive":
		default:
			out[kind] = list
		}
	}
	for _, kind := range []string{"checkin", "activity", "keepalive"} {
		field := "tasks.hours." + kind
		list := make([]int, 0, len(form[field]))
		seen := make(map[int]bool, len(form[field]))
		for _, raw := range form[field] {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			hour, err := strconv.Atoi(s)
			if err != nil {
				return out, fmt.Errorf("%s：%q 不是整点", field, raw)
			}
			if hour < 0 || hour > 23 {
				return out, fmt.Errorf("%s：%d 不在 0–23 之间", field, hour)
			}
			if seen[hour] {
				continue
			}
			seen[hour] = true
			list = append(list, hour)
		}
		sort.Ints(list)
		out[kind] = list
	}
	return out, nil
}

// formBool reads a checkbox. An unchecked box is absent from FormData, so a
// missing key is false — the same value the browser would submit.
func formBool(form url.Values, name string) bool {
	v := strings.TrimSpace(form.Get(name))
	switch strings.ToLower(v) {
	case "true", "on", "1", "yes":
		return true
	default:
		return false
	}
}

// The numeric readers report presence separately from the value: an absent key
// in a partial post keeps the current setting, while a present but empty key
// means zero.
func formInt(form url.Values, name string) (int, bool, error) {
	raw, ok := form[name]
	if !ok || len(raw) == 0 || strings.TrimSpace(raw[0]) == "" {
		return 0, ok && len(raw) > 0, nil
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw[0]))
	if err != nil {
		return 0, true, fmt.Errorf("%s：%q 不是整数", name, raw[0])
	}
	return v, true, nil
}

func formInt64(form url.Values, name string) (int64, bool, error) {
	raw, ok := form[name]
	if !ok || len(raw) == 0 || strings.TrimSpace(raw[0]) == "" {
		return 0, ok && len(raw) > 0, nil
	}
	v, err := strconv.ParseInt(strings.TrimSpace(raw[0]), 10, 64)
	if err != nil {
		return 0, true, fmt.Errorf("%s：%q 不是整数", name, raw[0])
	}
	return v, true, nil
}

func formFloat(form url.Values, name string) (float64, bool, error) {
	raw, ok := form[name]
	if !ok || len(raw) == 0 || strings.TrimSpace(raw[0]) == "" {
		return 0, ok && len(raw) > 0, nil
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw[0]), 64)
	if err != nil {
		return 0, true, fmt.Errorf("%s：%q 不是数字", name, raw[0])
	}
	return v, true, nil
}

func parseTriState(name, v string) (*bool, error) {
	switch v {
	case "":
		return nil, nil
	case "true":
		b := true
		return &b, nil
	case "false":
		b := false
		return &b, nil
	default:
		return nil, fmt.Errorf("%s：%q 只能是 跟随默认/开启/关闭", name, v)
	}
}

// ---- handlers ---------------------------------------------------------

// settingsSave writes the submitted form back to the config file. Nothing that
// runs is rebuilt: the pool, the upstream client and the rate limiter are
// constructed at startup, so the success notice says a restart is required
// instead of implying the change is live.
func (s *Server) settingsSave(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	cur := s.configNow()
	cfg, err := settingsConfigFromForm(r, cur)
	if err == nil {
		if s.opts.ConfigPath == "" {
			err = errNoConfigPath
		} else {
			// Save validates before it opens the file, so a rejected
			// configuration leaves the previous one untouched.
			err = config.Save(s.opts.ConfigPath, cfg)
		}
	}

	if err != nil {
		log.Printf("WARN: [ui] save settings: %v", err)
		page := s.settingsPage(r, cur, fmt.Sprintf("保存失败：%v。配置文件未改动。", err), "uk-alert-destructive")
		if !wantsDatastar(r) {
			// The content type has to be set before the status line, or the
			// page would be served as text/plain.
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			renderComponent(w, r, SettingsPageView(page))
			return
		}
		s.patchSettings(w, page, false)
		return
	}

	s.setConfig(cfg)
	if s.opts.OnSetup != nil {
		s.opts.OnSetup(cfg)
	}
	notice := fmt.Sprintf("已写入配置文件 %s。API 密钥与管理密码已立即生效；其余项重启后生效（账号池、上游客户端与限流器在启动时构造，不会热更新）。",
		s.opts.ConfigPath)
	page := s.settingsPage(r, cfg, notice, "")
	if !wantsDatastar(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		renderComponent(w, r, SettingsPageView(page))
		return
	}
	s.patchSettings(w, page, true)
}

// settingsReset puts the defaults into the form only. Nothing is written and
// the running configuration is untouched, so the operator still has to press
// save — which is the point of a reset button that cannot silently deploy.
func (s *Server) settingsReset(w http.ResponseWriter, r *http.Request) {
	if !s.checkCSRF(r) {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return
	}
	page := s.settingsPage(r, config.Default(),
		"已恢复为默认值，尚未写入文件；确认后点保存。", "uk-alert-warning")
	if !wantsDatastar(r) {
		// Without Datastar the response is the page itself, already showing the
		// defaults: a redirect would drop them and look like nothing happened.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		renderComponent(w, r, SettingsPageView(page))
		return
	}
	s.patchSettings(w, page, true)
}

// settingsPrompt answers the eye button: the dialog body is patched into the
// page's open dialog. The text is a constant, so there is nothing to save.
func (s *Server) settingsPrompt(w http.ResponseWriter, r *http.Request) {
	if !wantsDatastar(r) {
		http.Redirect(w, r, "/ui/settings", http.StatusSeeOther)
		return
	}
	page := s.settingsPage(r, s.configNow(), "", "")
	frag, err := fragment(SettingsPromptDialog(page.Settings))
	if err != nil {
		log.Printf("ERR: [ui] render settings prompt: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	newSSE(w).mergeFragments("#settings-prompt-panel", "inner", frag)
}

// patchSettings emits the alert slot and, when the form changed, the form
// itself. Both fragments are rendered before the first event is written: once
// the SSE headers are out a template error can no longer become a 500.
func (s *Server) patchSettings(w http.ResponseWriter, page SettingsPage, withForm bool) {
	alert, err := fragment(SettingsAlert(page.Settings))
	if err != nil {
		log.Printf("ERR: [ui] render settings alert: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var form string
	if withForm {
		form, err = fragment(SettingsForm(page))
		if err != nil {
			log.Printf("ERR: [ui] render settings form: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}
	sse := newSSE(w)
	sse.mergeFragments("#settings-alert", "outer", alert)
	if withForm {
		sse.mergeFragments("#settings-form", "outer", form)
	}
}
