package main

// panel_accounts_test.go — 对齐 miora2api 面板的新能力零计费测试：
//   - 模型重定向：归一化 / 通配匹配 / PUT 校验 / 三个协议面生效 / 持久化
//   - 账号注册表：禁用跳过选号 / 全部禁用 503 / 添加（探活+画布发现+落盘）/ 删除（config 不可删）/ 启用禁用
//   - 对账：领今日积分 + 刷新余额
//   - 积分流水：本地余额流水（init/refresh/claim 留痕 + 汇总）、上游积分明细（/admin/points/logs）
//   - panel_state.json 重载与损坏报错；新端点受 panel_auth 保护

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// testJWT 生成一个 payload 带 userId / userName 的假 JWT（不验签，仅用于 userId 一致性校验与昵称展示）。
func testJWT(uid, userName string) string {
	claims := `{"loginType":"login","loginId":"sys_user:` + uid + `","clientid":"` + panelTestClientID +
		`","tenantId":"000000","userId":` + uid + `,"userName":"` + userName + `"}`
	return "eyJhbGciOiJIUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + "." + panelTestSigTail
}

// panelDo 发一次面板请求（不带 Basic Auth；method 任意）。
func panelDo(t *testing.T, svc *Service, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	svc.Routes().ServeHTTP(rec, req)
	return rec
}

func decodePanelResp(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("decode panel response: %v (body=%s)", err, rec.Body.String())
	}
}

// mustAddAccount 通过 POST /admin/accounts 添加一个面板账号，返回其视图。
func mustAddAccount(t *testing.T, svc *Service, name, uid string) accountView {
	t.Helper()
	body, _ := json.Marshal(map[string]string{
		"name": name, "token": testJWT(uid, name), "user_id": uid, "clientid": panelTestClientID,
	})
	rec := panelDo(t, svc, http.MethodPost, "/admin/accounts", string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("add account %s: %d %s", name, rec.Code, rec.Body.String())
	}
	var resp struct {
		OK      bool         `json:"ok"`
		Account *accountView `json:"account"`
	}
	decodePanelResp(t, rec, &resp)
	if !resp.OK || resp.Account == nil {
		t.Fatalf("add account %s: bad response %s", name, rec.Body.String())
	}
	return *resp.Account
}

func readPanelStateFile(t *testing.T, svc *Service) PanelState {
	t.Helper()
	b, err := os.ReadFile(panelStatePath(svc.cfg.TaskStorePath))
	if err != nil {
		t.Fatalf("read panel_state.json: %v", err)
	}
	var st PanelState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatalf("parse panel_state.json: %v", err)
	}
	return st
}

// ---- 模型重定向：纯函数 ----

func TestModelRedirectNormalizeApply(t *testing.T) {
	in := []ModelRedirectRule{
		{"", "seko-nb3"},
		{"a", ""},
		{"a", "seko-*"},
		{"x", "x"},
		{"x", "X"}, // EqualFold 的无操作规则也丢弃
		{"my-img", " seko-nb3 "},
		{"MY-IMG", "seko-video-2.0"}, // 同 from（大小写不敏感）先到先得
		{"gpt-*", "seko-nb3"},
		{"*", "seko-nb3"},
	}
	got := normalizeModelRedirect(in)
	want := []ModelRedirectRule{
		{"my-img", "seko-nb3"},
		{"gpt-*", "seko-nb3"},
		{"*", "seko-nb3"},
	}
	if len(got) != len(want) {
		t.Fatalf("normalize = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("normalize[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	// 封顶 500 条
	many := make([]ModelRedirectRule, 0, 600)
	for i := 0; i < 600; i++ {
		many = append(many, ModelRedirectRule{From: "m" + string(rune('a'+i%26)) + string(rune('A'+i/26)), To: "seko-nb3"})
	}
	if got := normalizeModelRedirect(many); len(got) != maxModelRedirectRules {
		t.Fatalf("cap = %d, want %d", len(got), maxModelRedirectRules)
	}

	// apply：精确（大小写不敏感）/ 通配 / 首条命中 / 无命中 / 无规则
	rules := []ModelRedirectRule{
		{From: "my-banana", To: "seko-nb3"},
		{From: "gpt-*", To: "seko-nb3"},
		{From: "*", To: "seko-video-2.0"},
	}
	cases := []struct{ in, want string }{
		{"my-banana", "seko-nb3"},
		{"My-Banana", "seko-nb3"},
		{"gpt-image-1", "seko-nb3"},
		{"gpt-", "seko-nb3"},
		{"something-else", "seko-video-2.0"},
	}
	for _, c := range cases {
		if got := applyModelRedirect(c.in, rules); got != c.want {
			t.Fatalf("apply(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	first := []ModelRedirectRule{{From: "gpt-*", To: "seko-nb3"}, {From: "gpt-4*", To: "seko-video-2.0"}}
	if got := applyModelRedirect("gpt-4o", first); got != "seko-nb3" {
		t.Fatalf("first-match violated: %q", got)
	}
	if got := applyModelRedirect("gpt-4o", nil); got != "gpt-4o" {
		t.Fatalf("nil rules must keep name: %q", got)
	}
	noStar := []ModelRedirectRule{{From: "gpt-*", To: "seko-nb3"}}
	if got := applyModelRedirect("seko-nb3", noStar); got != "seko-nb3" {
		t.Fatalf("no match must keep name: %q", got)
	}
}

func TestWildcardMatch(t *testing.T) {
	cases := []struct {
		pattern, s string
		want       bool
	}{
		{"gpt-*", "gpt-4", true},
		{"gpt-*", "gpt-", true},
		{"gpt-*", "gp-4", false},
		{"*suffix", "asuffix", true},
		{"*suffix", "suffix", true},
		{"*suffix", "prefix", false},
		{"a*b*c", "aXbYc", true},
		{"a*b*c", "aXbY", false},
		{"a*b", "ab", true},
		{"a*b", "a", false},
		{"*", "", true},
		{"*", "anything", true},
		{"abc", "abc", true},
		{"abc", "abd", false},
		{"a*a*a", "aaa", true},
		{"a*a*a", "aa", false},
	}
	for _, c := range cases {
		if got := wildcardMatch(c.pattern, c.s); got != c.want {
			t.Fatalf("wildcardMatch(%q, %q) = %v, want %v", c.pattern, c.s, got, c.want)
		}
	}
}

// ---- 账号注册表 ----

func TestAcctRegistryPickDisableAndLimits(t *testing.T) {
	reg := initAccounts([]Account{{Name: "a"}, {Name: "b"}}, PanelState{}, 1, nil)
	for i, want := range []string{"a", "b", "a", "b"} {
		acc, sem := reg.pick()
		if acc == nil || acc.Name != want || sem == nil {
			t.Fatalf("pick #%d = %+v, want %s", i, acc, want)
		}
	}
	// 禁用 a：轮询只出 b
	if !reg.setDisabled("a", true) {
		t.Fatal("setDisabled(a) not found")
	}
	for i := 0; i < 4; i++ {
		acc, _ := reg.pick()
		if acc == nil || acc.Name != "b" {
			t.Fatalf("pick with a disabled = %+v, want b", acc)
		}
	}
	if reg.enabledCount() != 1 {
		t.Fatalf("enabledCount = %d, want 1", reg.enabledCount())
	}
	// 全部禁用 → (nil, nil)
	reg.setDisabled("b", true)
	if acc, sem := reg.pick(); acc != nil || sem != nil {
		t.Fatalf("pick all-disabled = %+v/%v, want nil", acc, sem)
	}
	// 重新启用 a
	reg.setDisabled("a", false)
	if acc, _ := reg.pick(); acc == nil || acc.Name != "a" {
		t.Fatalf("pick after enable = %+v, want a", acc)
	}
	// 重名拒绝
	if err := reg.add(newAcctEntry(Account{Name: "a"}, false, acctSourcePanel, 1)); err == nil {
		t.Fatal("duplicate add must fail")
	}
	if !reg.remove("b") || reg.byName("b") != nil {
		t.Fatal("remove(b) failed")
	}
	if reg.remove("b") {
		t.Fatal("remove(b) twice must be false")
	}
	// 上限 64
	for i := reg.count(); i < maxAccounts; i++ {
		if err := reg.add(newAcctEntry(Account{Name: "fill-" + string(rune('a'+i%26)) + string(rune('0'+i/26))}, false, acctSourcePanel, 1)); err != nil {
			t.Fatalf("add #%d: %v", i, err)
		}
	}
	if reg.count() != maxAccounts {
		t.Fatalf("count = %d, want %d", reg.count(), maxAccounts)
	}
	if err := reg.add(newAcctEntry(Account{Name: "overflow"}, false, acctSourcePanel, 1)); err == nil {
		t.Fatal("add over limit must fail")
	}
}

func TestInitAccountsMergesConfigAndPanel(t *testing.T) {
	st := PanelState{
		Accounts: []Account{{Name: "p1"}, {Name: "a"}}, // a 与 config 重名 → config 优先
		Disabled: []string{"b", "p1"},
	}
	reg := initAccounts([]Account{{Name: "a"}, {Name: "b"}}, st, 2, nil)
	entries := reg.list()
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3 (a, b, p1)", len(entries))
	}
	byName := map[string]*acctEntry{}
	for _, e := range entries {
		byName[e.Acc.Name] = e
		if cap(e.Sem) != 2 {
			t.Fatalf("sem cap for %s = %d, want 2", e.Acc.Name, cap(e.Sem))
		}
	}
	if byName["a"].Source != acctSourceConfig || byName["a"].Disabled {
		t.Fatalf("a entry = %+v", byName["a"])
	}
	if byName["b"].Source != acctSourceConfig || !byName["b"].Disabled {
		t.Fatalf("b entry = %+v", byName["b"])
	}
	if byName["p1"] == nil || byName["p1"].Source != acctSourcePanel || !byName["p1"].Disabled {
		t.Fatalf("p1 entry = %+v", byName["p1"])
	}
}

// ---- 添加 / 删除 / 禁用 / 启用 ----

func TestAdminAddAccountFlow(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(110, 3)
	svc := newPanelSvc(t, f)
	uid2 := "2132018141323354115"
	body, _ := json.Marshal(map[string]string{
		"name": "acc2", "token": testJWT(uid2, "acc2user"), "user_id": uid2, "clientid": panelTestClientID,
	})
	rec := panelDo(t, svc, http.MethodPost, "/admin/accounts", string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("add account = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK      bool         `json:"ok"`
		Account *accountView `json:"account"`
	}
	decodePanelResp(t, rec, &resp)
	a := resp.Account
	if !resp.OK || a == nil || a.Name != "acc2" || a.Source != acctSourcePanel || a.Disabled {
		t.Fatalf("added account view = %+v", a)
	}
	if a.CanvasID != "canvas-1" || !a.CanvasConfigured {
		t.Fatalf("canvas not auto-discovered: %+v", a)
	}
	if a.PointsTotal == nil || *a.PointsTotal != 110 || a.TokenSubject != "acc2user" {
		t.Fatalf("points/token subject not initialized: %+v", a)
	}
	if strings.Contains(rec.Body.String(), testJWT(uid2, "acc2user")) {
		t.Fatal("response leaked the account token")
	}
	// 入池 + 落盘
	if svc.accts.count() != 2 {
		t.Fatalf("registry count = %d, want 2", svc.accts.count())
	}
	st := readPanelStateFile(t, svc)
	if len(st.Accounts) != 1 || st.Accounts[0].Name != "acc2" || st.Accounts[0].UserID != uid2 || st.Accounts[0].CanvasID != "canvas-1" {
		t.Fatalf("panel_state.json accounts = %+v", st.Accounts)
	}
	// /v1/stats 里两个账号
	var stats panelStats
	decodePanelResp(t, panelGet(t, svc, "/v1/stats"), &stats)
	if len(stats.Accounts) != 2 || stats.Accounts[1].Name != "acc2" || stats.Accounts[0].Source != acctSourceConfig {
		t.Fatalf("stats accounts = %+v", stats.Accounts)
	}

	// 重名 / 与 config 重名 → 409
	for _, name := range []string{"acc2", "main"} {
		b, _ := json.Marshal(map[string]string{"name": name, "token": testJWT(uid2, "x"), "user_id": uid2, "clientid": panelTestClientID})
		if r := panelDo(t, svc, http.MethodPost, "/admin/accounts", string(b)); r.Code != http.StatusConflict {
			t.Fatalf("duplicate %s = %d, want 409 (%s)", name, r.Code, r.Body.String())
		}
	}
	// 非法名 / 缺字段 / userId 不匹配 → 400
	bad := []string{
		`{"name":"bad name!","token":"t","user_id":"u","clientid":"c"}`,
		`{"name":"okname","token":"","user_id":"u","clientid":"c"}`,
		`{"name":"okname","token":"` + panelTestToken() + `","user_id":"2132018141323354999","clientid":"c"}`, // token userId ≠ user_id
		`not-json`,
	}
	for _, b := range bad {
		if r := panelDo(t, svc, http.MethodPost, "/admin/accounts", b); r.Code != http.StatusBadRequest {
			t.Fatalf("bad add %q = %d, want 400 (%s)", b, r.Code, r.Body.String())
		}
	}
	if svc.accts.count() != 2 {
		t.Fatalf("bad requests must not add accounts: count=%d", svc.accts.count())
	}
	// 凭据无效（上游拒绝）→ 400，不入池不落盘
	f.setPointsBizErr(4010001)
	uid3 := "2132018141323354116"
	b3, _ := json.Marshal(map[string]string{"name": "acc3", "token": testJWT(uid3, "acc3user"), "user_id": uid3, "clientid": panelTestClientID})
	if r := panelDo(t, svc, http.MethodPost, "/admin/accounts", string(b3)); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "credential check failed") {
		t.Fatalf("bad creds = %d %s, want 400 credential check failed", r.Code, r.Body.String())
	}
	f.setPointsBizErr(0)
	if svc.accts.byName("acc3") != nil {
		t.Fatal("account with bad credentials must not be added")
	}
	// 不填 name → 回落到 user_id
	b3noname, _ := json.Marshal(map[string]string{"token": testJWT(uid3, "acc3user"), "user_id": uid3, "clientid": panelTestClientID})
	rec = panelDo(t, svc, http.MethodPost, "/admin/accounts", string(b3noname))
	if rec.Code != http.StatusOK {
		t.Fatalf("add without name = %d: %s", rec.Code, rec.Body.String())
	}
	var resp3 struct {
		Account *accountView `json:"account"`
	}
	decodePanelResp(t, rec, &resp3)
	if resp3.Account == nil || resp3.Account.Name != uid3 {
		t.Fatalf("default name = %+v, want user_id %s", resp3.Account, uid3)
	}
}

func TestAdminDeleteAccount(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(100, 0)
	svc := newPanelSvc(t, f)

	// config 账号不可删（只能禁用）
	rec := panelDo(t, svc, http.MethodDelete, "/admin/accounts/main", "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "config accounts cannot be deleted") {
		t.Fatalf("delete config account = %d %s", rec.Code, rec.Body.String())
	}
	// 未知账号 → 404
	if rec := panelDo(t, svc, http.MethodDelete, "/admin/accounts/nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("delete unknown = %d, want 404", rec.Code)
	}
	// 面板账号可删：注册表 / 文件 / 视图同步
	mustAddAccount(t, svc, "acc2", "2132018141323354115")
	if svc.accts.count() != 2 {
		t.Fatalf("count = %d, want 2", svc.accts.count())
	}
	rec = panelDo(t, svc, http.MethodDelete, "/admin/accounts/acc2", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete panel account = %d: %s", rec.Code, rec.Body.String())
	}
	if svc.accts.byName("acc2") != nil || svc.accts.count() != 1 {
		t.Fatal("panel account still in registry after delete")
	}
	if st := readPanelStateFile(t, svc); len(st.Accounts) != 0 {
		t.Fatalf("panel_state.json still has accounts: %+v", st.Accounts)
	}
	if svc.pointsSnapshotFor("acc2").HasValue {
		t.Fatal("points cache not cleared for deleted account")
	}
	if rec := panelDo(t, svc, http.MethodDelete, "/admin/accounts/acc2", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d, want 404", rec.Code)
	}
}

func TestAdminDisableEnableAccount(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(100, 0)
	svc := newPanelSvc(t, f)

	if rec := panelDo(t, svc, http.MethodPost, "/admin/accounts/nope/disable", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("disable unknown = %d, want 404", rec.Code)
	}
	rec := panelDo(t, svc, http.MethodPost, "/admin/accounts/main/disable", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("disable main = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK      bool         `json:"ok"`
		Account *accountView `json:"account"`
	}
	decodePanelResp(t, rec, &resp)
	if !resp.OK || resp.Account == nil || !resp.Account.Disabled || resp.Account.Status != "disabled" || resp.Account.Usable {
		t.Fatalf("disabled view = %+v", resp.Account)
	}
	if st := readPanelStateFile(t, svc); len(st.Disabled) != 1 || st.Disabled[0] != "main" {
		t.Fatalf("panel_state.json disabled = %+v", st.Disabled)
	}
	// 选号跳过禁用账号 → 三个创建入口都 503 "no enabled account available"
	if acc, _ := svc.pickAccount(); acc != nil {
		t.Fatalf("pick returned disabled account %s", acc.Name)
	}
	imgBody := `{"model":"seko-nb3","prompt":"a cat walking"}`
	if r := arkDo(t, svc, http.MethodPost, "/v1/images/generations", imgBody, panelTestKeyA, nil); r.Code != http.StatusServiceUnavailable || !strings.Contains(r.Body.String(), "no enabled account available") {
		t.Fatalf("images all-disabled = %d %s", r.Code, r.Body.String())
	}
	if r := arkDo(t, svc, http.MethodPost, "/v1/videos", `{"prompt":"a cat walking"}`, panelTestKeyA, nil); r.Code != http.StatusServiceUnavailable || !strings.Contains(r.Body.String(), "no enabled account available") {
		t.Fatalf("videos all-disabled = %d %s", r.Code, r.Body.String())
	}
	arkBody := `{"model":"seko-video-2.0","content":[{"type":"text","text":"一只橘猫在雪夜木屋窗台上打哈欠，暖黄灯光"}],"resolution":"720p","ratio":"16:9","duration":5}`
	if r := arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", arkBody, panelTestKeyA, nil); r.Code != http.StatusServiceUnavailable || !strings.Contains(r.Body.String(), "InternalServiceError") || !strings.Contains(r.Body.String(), "no enabled account available") {
		t.Fatalf("ark all-disabled = %d %s", r.Code, r.Body.String())
	}
	// /healthz 标记 disabled
	var hz struct {
		Accounts []map[string]any `json:"accounts"`
	}
	decodePanelResp(t, panelGet(t, svc, "/healthz"), &hz)
	if len(hz.Accounts) != 1 || hz.Accounts[0]["disabled"] != true {
		t.Fatalf("healthz accounts = %+v", hz.Accounts)
	}
	// 禁用账号不自动领登录积分
	f.setLoginDone(false)
	svc.dailyLoginSweepOnce(context.Background(), true)
	if n := f.loginCompleteCalls(); n != 0 {
		t.Fatalf("disabled account was claimed: complete calls=%d", n)
	}
	// 启用后恢复
	rec = panelDo(t, svc, http.MethodPost, "/admin/accounts/main/enable", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("enable main = %d: %s", rec.Code, rec.Body.String())
	}
	resp.Account = nil
	decodePanelResp(t, rec, &resp)
	if resp.Account == nil || resp.Account.Disabled || resp.Account.Status == "disabled" || !resp.Account.Usable {
		t.Fatalf("re-enabled view = %+v", resp.Account)
	}
	if acc, _ := svc.pickAccount(); acc == nil || acc.Name != "main" {
		t.Fatalf("pick after enable = %+v", acc)
	}
	// 启用后清理 disabled 列表
	if st := readPanelStateFile(t, svc); len(st.Disabled) != 0 {
		t.Fatalf("panel_state.json disabled not cleared: %+v", st.Disabled)
	}
}

// ---- 对账 ----

func TestAdminReconcile(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(100, 0)
	f.setLoginDone(false)
	svc := newPanelSvc(t, f)
	clk := &testClock{t: time.Date(2026, 12, 23, 11, 0, 0, 0, cstZone)}
	svc.nowFn = clk.Now

	rec := panelDo(t, svc, http.MethodPost, "/admin/accounts/reconcile", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("reconcile = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK       bool           `json:"ok"`
		Accounts []accountView  `json:"accounts"`
		Summary  map[string]any `json:"summary"`
	}
	decodePanelResp(t, rec, &resp)
	if !resp.OK || resp.Summary["claimed"] != float64(1) || resp.Summary["already"] != float64(0) || resp.Summary["failed"] != float64(0) {
		t.Fatalf("reconcile summary = %+v", resp.Summary)
	}
	if len(resp.Accounts) != 1 || !resp.Accounts[0].DailyLoginToday || resp.Accounts[0].PointsTotal == nil || *resp.Accounts[0].PointsTotal != 110 {
		t.Fatalf("reconcile accounts = %+v", resp.Accounts)
	}
	if n := f.loginCompleteCalls(); n != 1 {
		t.Fatalf("complete calls = %d, want 1", n)
	}
	// 再对账一次：已领 → already=1，不再打 complete
	clk.Advance(time.Minute)
	rec = panelDo(t, svc, http.MethodPost, "/admin/accounts/reconcile", "")
	decodePanelResp(t, rec, &resp)
	if resp.Summary["already"] != float64(1) || resp.Summary["claimed"] != float64(0) || f.loginCompleteCalls() != 1 {
		t.Fatalf("second reconcile summary = %+v calls=%d", resp.Summary, f.loginCompleteCalls())
	}
}

// ---- 积分流水 ----

func TestAdminPointsHistory(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(100, 0)
	svc := newPanelSvc(t, f)
	ctx := context.Background()
	acc := svc.accountByName("main")

	// 首次观测 → init
	svc.refreshAccountPoints(ctx, acc, 0)
	// 余额变化 → refresh 事件（delta = 90 - 100 = -10）
	f.setPoints(90, 10)
	svc.refreshAccountPoints(ctx, acc, 0)
	// 余额不变 → 不留痕
	svc.refreshAccountPoints(ctx, acc, 0)
	// 每日签到回查 → claim 事件（fakeSeko 领取成功余额 +10：90 → 120 - 90 = +30）
	f.setLoginDone(false)
	f.setPoints(110, 0)
	if st := svc.claimDailyLogin(ctx, acc, true); st.Result != "claimed" {
		t.Fatalf("claim state = %+v", st)
	}

	rec := panelGet(t, svc, "/admin/points/history")
	if rec.Code != http.StatusOK {
		t.Fatalf("points history = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK      bool           `json:"ok"`
		Events  []pointsEvent  `json:"events"`
		Summary map[string]any `json:"summary"`
	}
	decodePanelResp(t, rec, &resp)
	if !resp.OK || len(resp.Events) != 3 {
		t.Fatalf("events = %+v", resp.Events)
	}
	// 新→旧
	top := resp.Events[0]
	if top.Source != "claim" || top.Account != "main" || top.After != 120 || top.Before == nil || *top.Before != 90 || top.Delta == nil || *top.Delta != 30 {
		t.Fatalf("top event = %+v", top)
	}
	mid := resp.Events[1]
	if mid.Source != "refresh" || mid.After != 90 || mid.Before == nil || *mid.Before != 100 || mid.Delta == nil || *mid.Delta != -10 {
		t.Fatalf("mid event = %+v", mid)
	}
	initEv := resp.Events[2]
	if initEv.Source != "init" || initEv.Before != nil || initEv.Delta != nil || initEv.After != 100 {
		t.Fatalf("init event = %+v", initEv)
	}
	if resp.Summary["gained"] != float64(30) || resp.Summary["spent"] != float64(10) || resp.Summary["events"] != float64(3) || resp.Summary["changes"] != float64(2) {
		t.Fatalf("summary = %+v", resp.Summary)
	}
}

func TestAdminPointsLogsEndpoint(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(110, 0)
	svc := newPanelSvc(t, f)

	rec := panelGet(t, svc, "/admin/points/logs?account=main&limit=20")
	if rec.Code != http.StatusOK {
		t.Fatalf("points logs = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK      bool           `json:"ok"`
		Account string         `json:"account"`
		Total   int            `json:"total"`
		Rows    []PointsLogRow `json:"rows"`
	}
	decodePanelResp(t, rec, &resp)
	if !resp.OK || resp.Account != "main" || resp.Total != 2 || len(resp.Rows) != 2 {
		t.Fatalf("points logs resp = %+v", resp)
	}
	if r := resp.Rows[0]; r.ChangeType != "add" || r.SourceType != "login" || r.Points != 10 || r.CreateTime != 1797955202000 {
		t.Fatalf("first row = %+v", r)
	}
	if r := resp.Rows[1]; r.ChangeType != "deduct" || r.SourceType != "node2image" || r.Points != 1 {
		t.Fatalf("second row = %+v", r)
	}
	// 不传 account → 默认第一个账号
	rec = panelGet(t, svc, "/admin/points/logs")
	decodePanelResp(t, rec, &resp)
	if rec.Code != http.StatusOK || resp.Account != "main" {
		t.Fatalf("default account = %d %q", rec.Code, resp.Account)
	}
	// 未知账号 → 404
	if r := panelGet(t, svc, "/admin/points/logs?account=nope"); r.Code != http.StatusNotFound {
		t.Fatalf("unknown account logs = %d, want 404", r.Code)
	}
	// 上游业务错误 → 502（不回显上游地址）
	f.setPointsLogs("", 500123)
	if r := panelGet(t, svc, "/admin/points/logs?account=main"); r.Code != http.StatusBadGateway || !strings.Contains(r.Body.String(), "points logs query failed") {
		t.Fatalf("upstream biz error = %d %s", r.Code, r.Body.String())
	}
	// 上游非法载荷 → 502
	f.setPointsLogs("not-json", 0)
	if r := panelGet(t, svc, "/admin/points/logs?account=main"); r.Code != http.StatusBadGateway {
		t.Fatalf("bad payload = %d, want 502", r.Code)
	}
	f.setPointsLogs("", 0)
}

// ---- 模型重定向：端点 + 三个协议面生效 + 持久化 ----

func TestAdminModelRedirectEndpointsAndRequests(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(110, 0)
	f.setDetail("GENERATING_FAILED", "", 0) // 让同步生图快速失败（只为验证没有被 404 挡在模型解析）
	svc := newPanelSvc(t, f)

	rec := panelGet(t, svc, "/admin/model-redirect")
	if rec.Code != http.StatusOK {
		t.Fatalf("get redirect = %d", rec.Code)
	}
	var got struct {
		OK       bool                `json:"ok"`
		Redirect []ModelRedirectRule `json:"redirect"`
		Targets  []string            `json:"targets"`
	}
	decodePanelResp(t, rec, &got)
	if !got.OK || len(got.Redirect) != 0 || len(got.Targets) != len(Models)+len(VideoModels) {
		t.Fatalf("initial redirect = %+v (targets want %d)", got, len(Models)+len(VideoModels))
	}
	// to 不是已知模型 → 400 且不落盘
	rec = panelDo(t, svc, http.MethodPut, "/admin/model-redirect", `{"redirect":[{"from":"x","to":"nope-model"}]}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not a known model") {
		t.Fatalf("invalid target = %d %s", rec.Code, rec.Body.String())
	}
	if svc.redirectModel("x") != "x" {
		t.Fatal("invalid rules must not take effect")
	}
	// 合法规则：归一化（去重 / 去 no-op / 去 * in to）
	rec = panelDo(t, svc, http.MethodPut, "/admin/model-redirect", `{"redirect":[
		{"from":"my-img","to":"seko-nb3"},
		{"from":"my-vid*","to":"seko-video-2.0"},
		{"from":"dup","to":"seko-nb3"},
		{"from":"DUP","to":"seko-video-2.0"},
		{"from":"same","to":"same"},
		{"from":"w","to":"seko-*"}
	]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put redirect = %d: %s", rec.Code, rec.Body.String())
	}
	decodePanelResp(t, rec, &got)
	if len(got.Redirect) != 3 || got.Redirect[0] != (ModelRedirectRule{"my-img", "seko-nb3"}) ||
		got.Redirect[1] != (ModelRedirectRule{"my-vid*", "seko-video-2.0"}) || got.Redirect[2] != (ModelRedirectRule{"dup", "seko-nb3"}) {
		t.Fatalf("normalized redirect = %+v", got.Redirect)
	}
	if st := readPanelStateFile(t, svc); len(st.ModelRedirect) != 3 {
		t.Fatalf("panel_state.json redirect = %+v", st.ModelRedirect)
	}

	// 1) /v1/images/generations：my-img → seko-nb3（不再 404）；未命中规则仍 404
	imgRec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", `{"model":"my-img","prompt":"a cat walking"}`, panelTestKeyA, nil)
	if imgRec.Code == http.StatusNotFound || strings.Contains(imgRec.Body.String(), "is not available") {
		t.Fatalf("image redirect not applied: %d %s", imgRec.Code, imgRec.Body.String())
	}
	noRec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", `{"model":"unknown-model","prompt":"a cat walking"}`, panelTestKeyA, nil)
	if noRec.Code != http.StatusNotFound || !strings.Contains(noRec.Body.String(), "is not available") {
		t.Fatalf("unknown image model = %d %s", noRec.Code, noRec.Body.String())
	}

	// 2) /v1/videos：my-vid-1 → seko-video-2.0（通配命中；否则 404 model not available）
	vidRec := arkDo(t, svc, http.MethodPost, "/v1/videos", `{"model":"my-vid-1","prompt":"a cat walking"}`, panelTestKeyA, nil)
	if vidRec.Code != http.StatusOK || !strings.Contains(vidRec.Body.String(), `"id"`) {
		t.Fatalf("video redirect not applied: %d %s", vidRec.Code, vidRec.Body.String())
	}

	// 3) 方舟面：my-vid-x → seko-video-2.0
	arkBody := `{"model":"my-vid-x","content":[{"type":"text","text":"一只橘猫在雪夜木屋窗台上打哈欠，暖黄灯光"}],"resolution":"720p","ratio":"16:9","duration":5}`
	arkRec := arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", arkBody, panelTestKeyA, nil)
	if arkRec.Code != http.StatusOK || !strings.Contains(arkRec.Body.String(), `"id"`) {
		t.Fatalf("ark redirect not applied: %d %s", arkRec.Code, arkRec.Body.String())
	}
	// 方舟面未命中 → 404 InvalidEndpointOrModel.NotFound
	arkNo := strings.Replace(arkBody, "my-vid-x", "nope-video", 1)
	if r := arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", arkNo, panelTestKeyA, nil); r.Code != http.StatusNotFound || !strings.Contains(r.Body.String(), "InvalidEndpointOrModel.NotFound") {
		t.Fatalf("unknown ark model = %d %s", r.Code, r.Body.String())
	}

	// 重启（新 Service 实例读同一个 panel_state.json）后规则仍在
	svc2, err := NewService(svc.cfg, svc.sk)
	if err != nil {
		t.Fatalf("restart NewService: %v", err)
	}
	if svc2.redirectModel("my-img") != "seko-nb3" || svc2.redirectModel("my-vid-9") != "seko-video-2.0" {
		t.Fatalf("redirect rules lost after restart: %q %q", svc2.redirectModel("my-img"), svc2.redirectModel("my-vid-9"))
	}
}

func TestRewriteArkModelBody(t *testing.T) {
	svc := newPanelSvc(t, newFakeSeko(t))
	svc.pstore.mu.Lock()
	svc.pstore.st.ModelRedirect = []ModelRedirectRule{{From: "my-video", To: "seko-video-2.0"}}
	svc.pstore.mu.Unlock()

	same := `{"model":"seko-video-2.0","content":[]}`
	if out := svc.rewriteArkModelBody([]byte(same)); string(out) != same {
		t.Fatalf("non-matching body changed: %s", out)
	}
	if out := svc.rewriteArkModelBody([]byte(`not-json`)); string(out) != "not-json" {
		t.Fatalf("invalid json changed: %s", out)
	}
	if out := svc.rewriteArkModelBody([]byte(`{"content":[]}`)); string(out) != `{"content":[]}` {
		t.Fatalf("body without model changed: %s", out)
	}
	out := svc.rewriteArkModelBody([]byte(`{"model":"my-video","content":[],"duration":5}`))
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("rewritten body not json: %v", err)
	}
	if m["model"] != "seko-video-2.0" || m["duration"] != float64(5) {
		t.Fatalf("rewritten body = %s", out)
	}
}

// ---- panel_state.json 重载 / 损坏 ----

func TestPanelStateReloadAndCorruption(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(100, 0)
	svc := newPanelSvc(t, f)
	mustAddAccount(t, svc, "acc2", "2132018141323354115")
	if r := panelDo(t, svc, http.MethodPost, "/admin/accounts/main/disable", ""); r.Code != http.StatusOK {
		t.Fatalf("disable = %d", r.Code)
	}
	if r := panelDo(t, svc, http.MethodPut, "/admin/model-redirect", `{"redirect":[{"from":"alias","to":"seko-nb3"}]}`); r.Code != http.StatusOK {
		t.Fatalf("put redirect = %d", r.Code)
	}

	svc2, err := NewService(svc.cfg, svc.sk)
	if err != nil {
		t.Fatalf("restart NewService: %v", err)
	}
	views := svc2.accountViews()
	if len(views) != 2 {
		t.Fatalf("reloaded accounts = %d, want 2", len(views))
	}
	if views[0].Name != "main" || !views[0].Disabled || views[0].Source != acctSourceConfig {
		t.Fatalf("reloaded main = %+v", views[0])
	}
	if views[1].Name != "acc2" || views[1].Disabled || views[1].Source != acctSourcePanel {
		t.Fatalf("reloaded acc2 = %+v", views[1])
	}
	if svc2.redirectModel("alias") != "seko-nb3" {
		t.Fatal("reloaded redirect rules missing")
	}
	// 重启后轮询只选启用的 acc2
	if acc, _ := svc2.pickAccount(); acc == nil || acc.Name != "acc2" {
		t.Fatalf("pick after reload = %+v, want acc2", acc)
	}
	// state 文件损坏 → 启动报错（明确失败，不静默丢账号）
	if err := os.WriteFile(panelStatePath(svc.cfg.TaskStorePath), []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewService(svc.cfg, svc.sk); err == nil || !strings.Contains(err.Error(), "open panel state") {
		t.Fatalf("corrupt state file: err=%v, want open panel state error", err)
	}
}

// ---- 新端点受 panel_auth 保护 ----

func TestNewAdminEndpointsRequirePanelAuth(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(100, 0)
	svc := newPanelSvc(t, f)
	svc.cfg.PanelAuth = "seko:test-pass"
	h := svc.Routes()

	endpoints := [][2]string{
		{http.MethodPost, "/admin/accounts"},
		{http.MethodDelete, "/admin/accounts/main"},
		{http.MethodPost, "/admin/accounts/main/disable"},
		{http.MethodPost, "/admin/accounts/main/enable"},
		{http.MethodPost, "/admin/accounts/reconcile"},
		{http.MethodGet, "/admin/points/history"},
		{http.MethodGet, "/admin/points/logs"},
		{http.MethodGet, "/admin/model-redirect"},
		{http.MethodPut, "/admin/model-redirect"},
	}
	for _, ep := range endpoints {
		rec := p1Req(t, h, ep[0], ep[1], "", "", "")
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
			t.Fatalf("%s %s without auth = %d (hdr=%q), want 401", ep[0], ep[1], rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
		if ep[1] != "/admin/accounts/reconcile" {
			if r := p1Req(t, h, ep[0], ep[1], "", "seko", "test-pass"); r.Code == http.StatusUnauthorized {
				t.Fatalf("%s %s with auth still 401", ep[0], ep[1])
			}
		}
	}
	// 无凭据请求不得触达上游（登录任务 / 余额查询都没被调用）
	if f.loginCompleteCalls() != 0 || f.count("/points/view/current") != 0 {
		t.Fatalf("unauthenticated requests reached upstream: complete=%d points=%d", f.loginCompleteCalls(), f.count("/points/view/current"))
	}
}

// ---- 环境变量表（/admin/config env）：凭据类隐藏、数值类照给 ----

func TestEnvViewMasksSecrets(t *testing.T) {
	t.Setenv("SEKO2API_API_KEYS", "sk-should-not-leak")
	t.Setenv("SEKO2API_TOKEN", "tok-should-not-leak")
	t.Setenv("SEKO2API_PANEL_AUTH", "seko:pw-should-not-leak")
	t.Setenv("SEKO2API_API_KEY_RATE_LIMIT_RPM", "600")
	t.Setenv("SEKO2API_LISTEN", "127.0.0.1:8790")
	got := map[string]string{}
	for _, kv := range envView() {
		got[kv[0]] = kv[1]
	}
	for _, name := range []string{"SEKO2API_API_KEYS", "SEKO2API_TOKEN", "SEKO2API_PANEL_AUTH"} {
		if got[name] != "已设置（隐藏）" {
			t.Fatalf("%s = %q, want hidden", name, got[name])
		}
	}
	if got["SEKO2API_API_KEY_RATE_LIMIT_RPM"] != "600" {
		t.Fatalf("RATE_LIMIT_RPM = %q, want 600 (not masked)", got["SEKO2API_API_KEY_RATE_LIMIT_RPM"])
	}
	if got["SEKO2API_LISTEN"] != "127.0.0.1:8790" {
		t.Fatalf("LISTEN = %q", got["SEKO2API_LISTEN"])
	}
	// 非 SEKO2API_ 前缀的变量不列出
	t.Setenv("PATH", "/usr/bin")
	for _, kv := range envView() {
		if !strings.HasPrefix(kv[0], "SEKO2API_") {
			t.Fatalf("unexpected env entry %q", kv[0])
		}
	}
}
