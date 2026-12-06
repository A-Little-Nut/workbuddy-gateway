package webui

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// ---- fixture ----------------------------------------------------------

// settingsFields is every field the form submits: one per Config leaf, plus
// settings.full, the marker that tells the handler a whole form arrived. The
// password control for ui.password_hash is named ui.password because the plain
// text never leaves the browser as a hash the server already has.
var settingsFields = []string{
	"settings.full",
	"listen", "api_key", "auth_dir", "state_file", "models",
	"rate_limit.enabled", "rate_limit.per_minute",
	"prompt.mode", "prompt.text",
	"features.sanitize_extra_features",
	"features.sanitize_extra_rewrites.from", "features.sanitize_extra_rewrites.to",
	"upstream.base_url", "upstream.global_base_url", "upstream.global_enabled",
	"upstream.timeout", "upstream.header_timeout", "upstream.idle_timeout",
	"upstream.user_agent", "upstream.client_version", "upstream.cli_version",
	"upstream.ua_style", "upstream.device_token", "upstream.passthrough_ip",
	"upstream.sanitize", "upstream.gzip",
	"pool.max_in_flight", "pool.min_pick_gap", "pool.soft_cooldown",
	"pool.soft_cooldown_max", "pool.hard_cooldown", "pool.breaker_threshold",
	"pool.breaker_cooldown", "pool.idle_weight_per_hour", "pool.idle_weight_max",
	"pool.session_affinity", "pool.affinity_ttl", "pool.credit_floor",
	"pool.expiry_warn_days", "pool.prefer_expiring",
	"ui.enabled", "ui.password", "ui.session_ttl",
	"tasks.enabled", "tasks.dir",
	"tasks.hours.checkin", "tasks.hours.activity", "tasks.hours.keepalive",
}

// settingsFixture builds a UI server wired the way production is: a real
// config.json in a temp directory, loaded through config.Save/Load.
func settingsFixture(t *testing.T) (*Server, string, config.Config) {
	t.Helper()
	dir := t.TempDir()
	path := dir + "/config.json"
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:17866"
	cfg.APIKey = "sk-live-secret"
	cfg.AuthDir = "./auths"
	cfg.StateFile = "./data/state.json"
	cfg.Models = []string{"deepseek-v3.1", "glm-5.2"}
	cfg.Upstream.BaseURL = "https://www.codebuddy.cn"
	cfg.Upstream.UserAgent = "WorkBuddy/5.11.3"
	cfg.Features.SanitizeExtraFeatures = []string{"fixture-feature-phrase"}
	cfg.Features.SanitizeExtraRewrites = []config.SanitizeRewrite{
		{From: "fixture-feature-phrase", To: "fixture feature phrase"},
	}
	cfg.Pool.CreditFloor = 100
	cfg.UI.Enabled = true
	hash, err := config.HashPassword("current-pw")
	if err != nil {
		t.Fatal(err)
	}
	cfg.UI.PasswordHash = hash
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("Save fixture: %v", err)
	}
	s := newPageServer(t, pool.New(pool.Options{}), Options{
		Config:     cfg,
		ConfigPath: path,
		AuthDir:    dir,
	})
	return s, path, cfg
}

// settingsFormOf mirrors the browser's FormData: every field, secret inputs
// blank.
func settingsFormOf(t *testing.T, cfg config.Config, csrf string) url.Values {
	t.Helper()
	form := url.Values{}
	set := form.Set
	set("csrf", csrf)
	set("settings.full", "1")
	set("listen", cfg.Listen)
	set("api_key", "")
	set("auth_dir", cfg.AuthDir)
	set("state_file", cfg.StateFile)
	for _, m := range cfg.Models {
		form.Add("models", m)
	}
	if cfg.RateLimit.Enabled {
		set("rate_limit.enabled", "true")
	}
	set("rate_limit.per_minute", strconv.Itoa(cfg.RateLimit.PerMinute))
	set("prompt.mode", cfg.Prompt.Mode)
	set("prompt.text", cfg.Prompt.Text)
	for _, f := range cfg.Features.SanitizeExtraFeatures {
		form.Add("features.sanitize_extra_features", f)
	}
	for _, rw := range cfg.Features.SanitizeExtraRewrites {
		form.Add("features.sanitize_extra_rewrites.from", rw.From)
		form.Add("features.sanitize_extra_rewrites.to", rw.To)
	}

	set("upstream.base_url", cfg.Upstream.BaseURL)
	set("upstream.global_base_url", cfg.Upstream.GlobalBaseURL)
	if cfg.Upstream.GlobalEnabled {
		set("upstream.global_enabled", "true")
	}
	set("upstream.timeout", cfg.Upstream.Timeout)
	set("upstream.header_timeout", cfg.Upstream.HeaderTimeout)
	set("upstream.idle_timeout", cfg.Upstream.IdleTimeout)
	set("upstream.user_agent", cfg.Upstream.UserAgent)
	set("upstream.client_version", cfg.Upstream.ClientVersion)
	set("upstream.cli_version", cfg.Upstream.CliVersion)
	set("upstream.ua_style", cfg.Upstream.UAStyle)
	set("upstream.device_token", cfg.Upstream.DeviceToken)
	if cfg.Upstream.PassthroughIP {
		set("upstream.passthrough_ip", "true")
	}
	set("upstream.sanitize", triStateValue(cfg.Upstream.Sanitize))
	set("upstream.gzip", triStateValue(cfg.Upstream.Gzip))

	set("pool.max_in_flight", strconv.Itoa(cfg.Pool.MaxInFlight))
	set("pool.min_pick_gap", cfg.Pool.MinPickGap)
	set("pool.soft_cooldown", cfg.Pool.SoftCooldown)
	set("pool.soft_cooldown_max", cfg.Pool.SoftCooldownMax)
	set("pool.hard_cooldown", cfg.Pool.HardCooldown)
	set("pool.breaker_threshold", strconv.Itoa(cfg.Pool.BreakerThreshold))
	set("pool.breaker_cooldown", cfg.Pool.BreakerCooldown)
	set("pool.idle_weight_per_hour", strconv.FormatFloat(cfg.Pool.IdleWeightPerHour, 'f', -1, 64))
	set("pool.idle_weight_max", strconv.FormatFloat(cfg.Pool.IdleWeightMax, 'f', -1, 64))
	if cfg.Pool.SessionAffinity {
		set("pool.session_affinity", "true")
	}
	set("pool.affinity_ttl", cfg.Pool.AffinityTTL)
	set("pool.credit_floor", strconv.FormatInt(cfg.Pool.CreditFloor, 10))
	set("pool.expiry_warn_days", strconv.Itoa(cfg.Pool.ExpiryWarnDays))
	if cfg.Pool.PreferExpiring {
		set("pool.prefer_expiring", "true")
	}

	if cfg.UI.Enabled {
		set("ui.enabled", "true")
	}
	set("ui.password", "")
	set("ui.session_ttl", cfg.UI.SessionTTL)

	if cfg.Tasks.Enabled {
		set("tasks.enabled", "true")
	}
	set("tasks.dir", cfg.Tasks.Dir)
	for _, kind := range []string{"checkin", "activity", "keepalive"} {
		for _, hour := range cfg.Tasks.Hours[kind] {
			form.Add("tasks.hours."+kind, strconv.Itoa(hour))
		}
	}
	return form
}

// postSettingsForm sends the form the way Datastar does for a <form> with
// contentType form: multipart FormData, with repeated keys for the chips.
func postSettingsForm(t *testing.T, s *Server, cookie *http.Cookie, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	keys := make([]string, 0, len(form))
	for k := range form {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range form[k] {
			if err := mw.WriteField(k, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(datastarRequestHeader, "true")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// settingsFormFieldNames reads the name attribute of every control the page
// renders.
func settingsFormFieldNames(t *testing.T, body string) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	// Only form controls count: <meta name="viewport"> is not a field. A
	// dropdown is a Franken <uk-select>, whose name lands on the host element
	// (the component renders its hidden input client-side).
	re := regexp.MustCompile(`(?i)<(?:input|select|textarea|uk-select)\b[^>]*\bname="([^"]+)"`)
	for _, m := range re.FindAllStringSubmatch(body, -1) {
		if m[1] == "csrf" {
			continue
		}
		names[m[1]] = true
	}
	return names
}

// ---- rendering --------------------------------------------------------

func TestSettingsPageRendersEveryKey(t *testing.T) {
	s, _, cfg := settingsFixture(t)
	cookie := login(t, s)

	rec := get(t, s, "/ui/settings", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<h1>设置</h1>",
		`data-page="settings"`,
		// The six groups of the signed-off draft.
		"服务", "请求与协议", "上游 CodeBuddy", "账号池", "管理界面", "定时任务",
		// The actions the page must expose.
		`data-on-submit="@post('/ui/settings', {contentType: 'form'})"`,
		`@post('/ui/settings/reset'`,
		`@get('/ui/settings/prompt')`,
		// Durations stay text inputs: "2h" and "600s" are both valid.
		`name="pool.soft_cooldown" value="600s"`,
		// A *bool needs three states, a switch cannot express "unset".
		`name="upstream.sanitize"`,
		"跟随内置默认",
		"临期账号优先",
		"高亮为实际改动",
		`class="diff-mark"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("settings page missing %q", want)
		}
	}
	if rows := strings.Count(body, `class="setting-row"`); rows != 49 {
		t.Fatalf("rendered %d setting rows, want 49 (47 keys + the prompt and built-in read-only rows)", rows)
	}

	// Every Config leaf must have a control, and the names the page emits must
	// be the names the handler reads.
	got := settingsFormFieldNames(t, body)
	want := make(map[string]bool, len(settingsFields))
	for _, f := range settingsFields {
		want[f] = true
		if !got[f] {
			t.Errorf("page renders no control named %q", f)
		}
	}
	for f := range got {
		if !want[f] {
			t.Errorf("page renders an unexpected control named %q", f)
		}
	}

	// The two secrets are password inputs and never echoed into the page.
	for _, name := range []string{"api_key", "ui.password"} {
		marker := `name="` + name + `" value=""`
		if !strings.Contains(body, marker) {
			t.Fatalf("%s is not an empty password control", name)
		}
	}
	for _, secret := range []string{cfg.APIKey, cfg.UI.PasswordHash} {
		if strings.Contains(body, secret) {
			t.Fatalf("page leaked a secret: %q", secret)
		}
	}
	if n := strings.Count(body, `type="password"`); n != 2 {
		t.Fatalf("password inputs = %d, want 2 (api_key, ui.password)", n)
	}
}

// The read-only table highlights the changed middle of a rewrite, including an
// insertion where only the right side has a non-empty changed segment.
func TestRewriteDiffHighlightsChangedMiddle(t *testing.T) {
	replacement := rewriteDiffOf("one root three", "one base three")
	if replacement.FromChanged != "root" || replacement.ToChanged != "base" {
		t.Fatalf("replacement diff = %+v", replacement)
	}
	insertion := rewriteDiffOf("abc for xyz", "abc tool for xyz")
	if insertion.FromChanged != "" || strings.TrimSpace(insertion.ToChanged) != "tool" {
		t.Fatalf("insertion diff = %+v", insertion)
	}
}

// ---- save -------------------------------------------------------------

func TestSettingsSaveWritesFileAndReloads(t *testing.T) {
	s, path, cfg := settingsFixture(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	form := settingsFormOf(t, cfg, sess.csrf)
	form.Set("listen", "127.0.0.1:19000")
	form.Set("rate_limit.enabled", "true")
	form.Set("prompt.mode", config.PromptAppend)
	form.Set("prompt.text", "answer in Chinese")
	form.Set("pool.max_in_flight", "7")
	form.Set("pool.prefer_expiring", "true")
	form.Del("pool.session_affinity") // an unchecked box is absent from FormData
	form["models"] = []string{"m1", "m2"}
	form["tasks.hours.checkin"] = []string{"8", "20"}
	form.Set("ui.password", "new-pw")

	rec := postSettingsForm(t, s, cookie, "/ui/settings", form)
	events := assertSSEResponse(t, rec)

	alert := patchFor(t, events, "#settings-alert")
	for _, want := range []string{"已写入配置文件", path, "重启后生效", "不会热更新"} {
		if !strings.Contains(alert.fields["fragments"], want) {
			t.Fatalf("success alert missing %q: %s", want, alert.fields["fragments"])
		}
	}
	if strings.Contains(alert.fields["fragments"], "uk-alert-destructive") {
		t.Fatal("a successful save rendered the failure style")
	}
	// The form is re-rendered from the saved config, which also clears the
	// password the operator just typed.
	fresh := patchFor(t, events, "#settings-form").fields["fragments"]
	if !strings.Contains(fresh, `name="listen" value="127.0.0.1:19000"`) {
		t.Fatalf("re-rendered form does not carry the new listen value: %s", fresh)
	}
	if !strings.Contains(fresh, `name="ui.password" value=""`) {
		t.Fatalf("re-rendered form kept the password input filled: %s", fresh)
	}

	got, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load after save: %v", err)
	}
	if !config.VerifyPassword(got.UI.PasswordHash, "new-pw") {
		t.Fatal("the new admin password was not hashed into the file")
	}
	// Everything else must match the values the form carried.
	want := cfg
	want.Listen = "127.0.0.1:19000"
	want.RateLimit.Enabled = true
	want.Prompt = config.Prompt{Mode: config.PromptAppend, Text: "answer in Chinese"}
	want.Pool.MaxInFlight = 7
	want.Pool.SessionAffinity = false
	want.Pool.PreferExpiring = true
	want.Models = []string{"m1", "m2"}
	want.Tasks.Hours["checkin"] = []int{8, 20}
	want.UI.PasswordHash = got.UI.PasswordHash
	if got.APIKey != cfg.APIKey {
		t.Fatalf("api_key = %q, a blank field must keep the current key", got.APIKey)
	}
	if !sameConfig(want, got) {
		t.Fatalf("saved config differs from the submitted form:\nwant %+v\ngot  %+v", want, got)
	}
	// A successful save replaces the in-memory copy too, so a reload of the
	// page shows the saved values.
	if s.configNow().Listen != "127.0.0.1:19000" {
		t.Fatalf("in-memory config was not updated: %q", s.configNow().Listen)
	}

	// The updated admin password must take effect immediately for subsequent
	// logins without restarting the process.
	loginReq := httptest.NewRequest(http.MethodPost, "/ui/login", strings.NewReader(url.Values{"password": {"new-pw"}}.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	s.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusSeeOther {
		t.Fatalf("login with updated password status = %d, want 303", loginRec.Code)
	}
}

func TestSettingsSaveFiresOnSetupForAPIKeyHotReload(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/config.json"
	cfg := config.Default()
	cfg.APIKey = "wb-old-key"
	cfg.UI.Enabled = true
	hash, err := config.HashPassword("secret-pw")
	if err != nil {
		t.Fatal(err)
	}
	cfg.UI.PasswordHash = hash
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	var gotUpdated config.Config
	s := newPageServer(t, pool.New(pool.Options{}), Options{
		Config:     cfg,
		ConfigPath: path,
		AuthDir:    dir,
		OnSetup:    func(c config.Config) { gotUpdated = c },
	})
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	form := settingsFormOf(t, cfg, sess.csrf)
	form.Set("api_key", "wb-new-hot-key")
	rec := postSettingsForm(t, s, cookie, "/ui/settings", form)
	assertSSEResponse(t, rec)
	if gotUpdated.APIKey != "wb-new-hot-key" {
		t.Fatalf("OnSetup api_key = %q, want wb-new-hot-key", gotUpdated.APIKey)
	}
}

// The fingerprint block is part of the upstream card: the switch, the two
// operator lists and the read-only built-in table have to be there, and the
// built-in table has to show what the running binary actually compiles in.
func TestSettingsPageShowsFingerprintBlock(t *testing.T) {
	s, _, cfg := settingsFixture(t)
	cookie := login(t, s)

	body := get(t, s, "/ui/settings", cookie).Body.String()
	builtinFeatures := upstream.BuiltinSanitizeFeatures()
	builtinRewrites := upstream.BuiltinSanitizeRewrites()
	for _, want := range []string{
		"指纹净化",
		"内置项随版本更新，不在此编辑",
		// The editable pair table and its add/remove controls.
		`data-pair-prefix="features.sanitize_extra_rewrites"`,
		`name="features.sanitize_extra_rewrites.from"`,
		`name="features.sanitize_extra_rewrites.to"`,
		"data-add-pair", "data-remove-pair", "添加一条",
		// The fixture's operator values are rendered back.
		cfg.Features.SanitizeExtraFeatures[0],
		cfg.Features.SanitizeExtraRewrites[0].From,
		cfg.Features.SanitizeExtraRewrites[0].To,
		// The read-only table reports the counts the binary compiles in.
		"内置特征 · " + strconv.Itoa(len(builtinFeatures)) + " 条",
		"内置改写 · " + strconv.Itoa(len(builtinRewrites)) + " 组",
		builtinFeatures[0],
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("settings page missing %q", want)
		}
	}
	if len(builtinFeatures) == 0 {
		t.Fatal("the read-only table rendered no built-in features")
	}
}

// Saving the two lists has to land in config.json in the documented object
// shape and survive a Load, which is what the next start reads.
func TestSettingsSaveWritesSanitizeExtras(t *testing.T) {
	s, path, cfg := settingsFixture(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	form := settingsFormOf(t, cfg, sess.csrf)
	form["features.sanitize_extra_features"] = []string{"alpha-feature-phrase", "beta-feature-phrase"}
	form["features.sanitize_extra_rewrites.from"] = []string{"alpha-feature-phrase", "beta-feature-phrase", ""}
	form["features.sanitize_extra_rewrites.to"] = []string{"alpha feature phrase", "beta feature phrase", ""}

	rec := postSettingsForm(t, s, cookie, "/ui/settings", form)
	alert := patchFor(t, assertSSEResponse(t, rec), "#settings-alert").fields["fragments"]
	if !strings.Contains(alert, "已写入配置文件") {
		t.Fatalf("save failed: %s", alert)
	}

	raw, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Object pairs, not positional ["from","to"] arrays: the file is meant to be
	// read and edited by hand.
	for _, want := range []string{`"from": "alpha-feature-phrase"`, `"to": "alpha feature phrase"`} {
		if !strings.Contains(raw, want) {
			t.Fatalf("config.json is missing %q:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, `["alpha-feature-phrase"`) {
		t.Fatalf("config.json wrote a positional rewrite array:\n%s", raw)
	}

	got, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load after save: %v", err)
	}
	want := []config.SanitizeRewrite{
		{From: "alpha-feature-phrase", To: "alpha feature phrase"},
		{From: "beta-feature-phrase", To: "beta feature phrase"},
	}
	if !reflect.DeepEqual(got.Features.SanitizeExtraFeatures, []string{"alpha-feature-phrase", "beta-feature-phrase"}) {
		t.Fatalf("features = %#v", got.Features.SanitizeExtraFeatures)
	}
	if !reflect.DeepEqual(got.Features.SanitizeExtraRewrites, want) {
		t.Fatalf("rewrites = %#v, want %#v", got.Features.SanitizeExtraRewrites, want)
	}
	// The paired lists are zipped in row order, and the fully blank third row
	// (an added but unused row) is gone.
	if !reflect.DeepEqual(s.configNow().Features, got.Features) {
		t.Fatalf("in-memory features = %#v, want %#v", s.configNow().Features, got.Features)
	}
}

// A row with a replacement but no original cannot become a rewrite; the save
// has to say which row is wrong instead of dropping it.
func TestSettingsSaveRejectsHalfFilledRewriteRow(t *testing.T) {
	s, path, cfg := settingsFixture(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)
	before, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}

	form := settingsFormOf(t, cfg, sess.csrf)
	form["features.sanitize_extra_rewrites.from"] = []string{""}
	form["features.sanitize_extra_rewrites.to"] = []string{"orphan replacement"}

	alert := patchFor(t, assertSSEResponse(t, postDatastar(t, s, cookie, "/ui/settings", form)),
		"#settings-alert").fields["fragments"]
	for _, want := range []string{"保存失败", "第 1 行", "原串不能为空", "配置文件未改动"} {
		if !strings.Contains(alert, want) {
			t.Fatalf("failure alert missing %q: %s", want, alert)
		}
	}
	after, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("a rejected rewrite row was written to disk")
	}
}

// sameConfig compares everything except the password hash, which is rebuilt
// with a fresh salt on every save.
func sameConfig(a, b config.Config) bool {
	a.UI.PasswordHash = ""
	b.UI.PasswordHash = ""
	return reflect.DeepEqual(a, b)
}

// A POST without the settings.full marker is a partial update: only the fields
// it carries change. Without this rule a one-field curl would disable the
// switches (absent checkboxes) and empty the schedules.
func TestSettingsPartialPostChangesOnlyGivenFields(t *testing.T) {
	s, path, cfg := settingsFixture(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	form := url.Values{"csrf": {sess.csrf}, "listen": {"127.0.0.1:19999"}}
	rec := postDatastar(t, s, cookie, "/ui/settings", form)
	assertSSEResponse(t, rec)

	got, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Listen != "127.0.0.1:19999" {
		t.Fatalf("listen = %q, want the submitted value", got.Listen)
	}
	want := cfg
	want.Listen = "127.0.0.1:19999"
	if !reflect.DeepEqual(want.Pool, got.Pool) {
		t.Fatalf("a partial post changed the pool settings: %+v", got.Pool)
	}
	if !reflect.DeepEqual(want.Tasks, got.Tasks) {
		t.Fatalf("a partial post changed the schedule: %+v", got.Tasks)
	}
	if !reflect.DeepEqual(want.Models, got.Models) {
		t.Fatalf("a partial post changed the model whitelist: %+v", got.Models)
	}
	if got.Upstream.GlobalEnabled != cfg.Upstream.GlobalEnabled {
		t.Fatal("a partial post turned off the global realm")
	}
}

// ---- rejected save ----------------------------------------------------

func TestSettingsSaveRejectsInvalidAndKeepsFile(t *testing.T) {
	s, path, cfg := settingsFixture(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)
	before, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}

	form := settingsFormOf(t, cfg, sess.csrf)
	form.Set("pool.soft_cooldown", "ten minutes")

	rec := postDatastar(t, s, cookie, "/ui/settings", form)
	events := assertSSEResponse(t, rec)
	alert := patchFor(t, events, "#settings-alert").fields["fragments"]
	for _, want := range []string{"保存失败", "pool.soft_cooldown", "配置文件未改动", "uk-alert-destructive"} {
		if !strings.Contains(alert, want) {
			t.Fatalf("failure alert missing %q: %s", want, alert)
		}
	}
	// A rejected save must not overwrite the edits with a re-rendered form.
	for _, e := range events {
		if e.fields["selector"] == "#settings-form" {
			t.Fatal("a failed save re-rendered the form and would drop the operator's edits")
		}
	}

	after, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("a rejected config was written to disk")
	}
}

// A config that parses but violates Validate (rate limiting without a rate)
// must be rejected the same way: Save validates before it opens the file.
func TestSettingsSaveRejectsSemanticError(t *testing.T) {
	s, path, cfg := settingsFixture(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)
	before, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}

	form := settingsFormOf(t, cfg, sess.csrf)
	form.Set("rate_limit.enabled", "true")
	form.Set("rate_limit.per_minute", "0")

	rec := postDatastar(t, s, cookie, "/ui/settings", form)
	alert := patchFor(t, assertSSEResponse(t, rec), "#settings-alert").fields["fragments"]
	if !strings.Contains(alert, "rate_limit") {
		t.Fatalf("alert does not name the offending key: %s", alert)
	}
	after, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("an invalid config was written to disk")
	}
}

// ---- reset ------------------------------------------------------------

func TestSettingsResetShowsDefaultsWithoutWriting(t *testing.T) {
	s, path, cfg := settingsFixture(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)
	before, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}

	rec := postDatastar(t, s, cookie, "/ui/settings/reset", url.Values{"csrf": {sess.csrf}})
	events := assertSSEResponse(t, rec)

	alert := patchFor(t, events, "#settings-alert").fields["fragments"]
	for _, want := range []string{"已恢复为默认值", "尚未写入文件", "uk-alert-warning"} {
		if !strings.Contains(alert, want) {
			t.Fatalf("reset alert missing %q: %s", want, alert)
		}
	}
	form := patchFor(t, events, "#settings-form").fields["fragments"]
	def := config.Default()
	if !strings.Contains(form, `name="listen" value="`+def.Listen+`"`) {
		t.Fatalf("reset form does not carry the default listen value: %s", form)
	}
	if !strings.Contains(form, `name="pool.max_in_flight" value="3"`) {
		t.Fatalf("reset form does not carry the default pool size: %s", form)
	}
	if strings.Contains(form, cfg.Listen) {
		t.Fatalf("reset form still carries the saved listen value: %s", form)
	}

	after, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("reset wrote the defaults to disk")
	}
	// Reset only touches the form: the running configuration is unchanged.
	if s.configNow().Listen != cfg.Listen {
		t.Fatalf("reset changed the in-memory config: %q", s.configNow().Listen)
	}
}

// ---- prompt dialog ---------------------------------------------------

func TestSettingsPromptDialogIsReadOnly(t *testing.T) {
	s, _, _ := settingsFixture(t)
	cookie := login(t, s)

	rec := getDatastar(t, s, cookie, "/ui/settings/prompt")
	events := assertSSEResponse(t, rec)
	patch := patchFor(t, events, "#settings-prompt-panel")
	if patch.fields["mergeMode"] != "inner" {
		t.Fatalf("merge mode = %q, want inner", patch.fields["mergeMode"])
	}
	frag := patch.fields["fragments"]
	for _, want := range []string{
		"You are a helpful assistant.",
		"仅在请求里没有任何 system 消息时插入",
		"internal/upstream/payload.go",
		"可否修改",
		`data-on-load="wbShowSettingsPrompt()"`,
	} {
		if !strings.Contains(frag, want) {
			t.Fatalf("prompt fragment missing %q: %s", want, frag)
		}
	}
	if strings.Contains(frag, "<html") || strings.Contains(frag, "<!doctype") {
		t.Fatal("prompt patch contains a whole document")
	}
}

// ---- CSRF ------------------------------------------------------------

func TestSettingsWritesNeedCSRF(t *testing.T) {
	s, path, cfg := settingsFixture(t)
	cookie := login(t, s)
	before, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/ui/settings", "/ui/settings/reset"} {
		rec := postDatastar(t, s, cookie, path, url.Values{})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s without csrf = %d, want 403", path, rec.Code)
		}
	}
	after, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("a request without a csrf token changed the config file")
	}
	if s.configNow().Listen != cfg.Listen {
		t.Fatal("a request without a csrf token changed the in-memory config")
	}
}

// A server built without the config path still renders the page; saving has to
// say why it cannot land instead of writing somewhere guessed.
func TestSettingsSaveWithoutConfigPathExplains(t *testing.T) {
	cfg := config.Default()
	cfg.APIKey = "sk-live"
	s := newPageServer(t, pool.New(pool.Options{}), Options{Config: cfg})
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	body := get(t, s, "/ui/settings", cookie).Body.String()
	if !strings.Contains(body, "未接入配置文件路径") {
		t.Fatal("page does not warn about the missing config path")
	}
	rec := postDatastar(t, s, cookie, "/ui/settings", settingsFormOf(t, cfg, sess.csrf))
	alert := patchFor(t, assertSSEResponse(t, rec), "#settings-alert").fields["fragments"]
	for _, want := range []string{"服务端没有把 config.json 路径交给管理界面", "配置文件未改动"} {
		if !strings.Contains(alert, want) {
			t.Fatalf("alert missing %q: %s", want, alert)
		}
	}
}

// readFile reads the config as text so a test can prove a rejected save did
// not touch it.
func readFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	return string(raw), err
}
