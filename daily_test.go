package main

// daily_test.go — 每日登录积分自动领取（daily.go）的零计费测试。
//
// 上游全部打 fakeSeko（/points/tasks/complete：未领 → 200 领取成功 & 余额 +10；已领 → 1008000001）。
// 覆盖：首次领取 + 余额回查 + 面板字段 / 幂等（已领 1008000001 视为成功）/ 失败退避与手动绕过 /
// 北京时间跨零点（UTC 与北京日期不同）/ 后台循环启动即扫可取消 / 管理端点与鉴权 / 配置开关。

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testClock 是可推进的假时钟（用于固定北京时间自然日与验证退避）。
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestDailyLoginClaimsAndRefreshesPoints(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(100, 0)
	svc := newPanelSvc(t, f)
	clk := &testClock{t: time.Date(2026, 12, 23, 9, 30, 0, 0, cstZone)}
	svc.nowFn = clk.Now
	ctx := context.Background()
	acc := &svc.cfg.Accounts[0]

	// 先给面板缓存一个旧余额 100
	if st := svc.refreshAccountPoints(ctx, acc, 0); !st.HasValue || st.Total != 100 {
		t.Fatalf("seed points = %+v", st)
	}

	st := svc.claimDailyLogin(ctx, acc, false)
	if st.Date != "2026-12-23" || st.Result != "claimed" || st.LastError != "" || st.FailCount != 0 {
		t.Fatalf("claim state = %+v", st)
	}
	if n := f.loginCompleteCalls(); n != 1 {
		t.Fatalf("complete calls = %d, want 1", n)
	}
	if !f.loginEncrypted {
		t.Fatal("complete request missing encrypt-key (POST must be encrypted)")
	}
	// 领取成功后 forceRefresh 回查 → 面板缓存 110
	if ps := svc.pointsSnapshotFor("main"); !ps.HasValue || ps.Total != 110 || ps.Err != "" {
		t.Fatalf("points cache after claim = %+v, want total 110", ps)
	}
	// 账号视图带每日签到字段
	views := svc.accountViews()
	if len(views) != 1 || !views[0].DailyLoginToday || views[0].DailyLoginResult != "claimed" ||
		views[0].DailyLoginDate != "2026-12-23" || views[0].DailyLoginAt == 0 || views[0].DailyLoginError != "" {
		t.Fatalf("account view daily fields = %+v", views[0])
	}
	// 同日再次扫描 / 手动触发：不再打上游
	_ = svc.claimDailyLogin(ctx, acc, false)
	_ = svc.claimDailyLogin(ctx, acc, true)
	if n := f.loginCompleteCalls(); n != 1 {
		t.Fatalf("complete calls after repeat = %d, want 1", n)
	}
	// /v1/stats 透出 daily_login_today
	rec := panelGet(t, svc, "/v1/stats")
	var stats panelStats
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if len(stats.Accounts) != 1 || !stats.Accounts[0].DailyLoginToday {
		t.Fatalf("stats accounts missing daily_login_today: %+v", stats.Accounts)
	}
	// /admin/config 透出 daily_login_auto
	rec = panelGet(t, svc, "/admin/config")
	if !strings.Contains(rec.Body.String(), `"daily_login_auto":true`) {
		t.Fatalf("config missing daily_login_auto: %s", rec.Body.String())
	}
}

func TestDailyLoginAlreadyClaimedIsIdempotent(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(110, 3)
	f.setLoginDone(true) // 今天此前已在网页端领过
	svc := newPanelSvc(t, f)
	clk := &testClock{t: time.Date(2026, 12, 23, 10, 0, 0, 0, cstZone)}
	svc.nowFn = clk.Now

	st := svc.claimDailyLogin(context.Background(), &svc.cfg.Accounts[0], false)
	if st.Date != "2026-12-23" || st.Result != "already" || st.LastError != "" || st.FailCount != 0 {
		t.Fatalf("already-claimed state = %+v", st)
	}
	if n := f.loginCompleteCalls(); n != 1 {
		t.Fatalf("complete calls = %d, want 1", n)
	}
	// 今天此前已领：不触发 forceRefresh 回查（没有本次领取）
	if ps := svc.pointsSnapshotFor("main"); ps.HasValue {
		t.Fatalf("already-claimed must not force-refresh points cache: %+v", ps)
	}
}

func TestDailyLoginFailureBackoffAndManualBypass(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(100, 0)
	f.setLoginErr(5008000123)
	svc := newPanelSvc(t, f)
	clk := &testClock{t: time.Date(2026, 12, 23, 8, 0, 0, 0, cstZone)}
	svc.nowFn = clk.Now
	ctx := context.Background()
	acc := &svc.cfg.Accounts[0]

	// 第一次失败：记错误 + 退避 1 分钟
	st := svc.claimDailyLogin(ctx, acc, false)
	if st.LastError != "上游拒绝（code=5008000123）" || st.FailCount != 1 || st.Date != "" {
		t.Fatalf("first failure state = %+v", st)
	}
	if n := f.loginCompleteCalls(); n != 1 {
		t.Fatalf("calls = %d, want 1", n)
	}
	v := svc.accountViews()[0]
	if v.DailyLoginToday || v.DailyLoginError == "" {
		t.Fatalf("view after failure = %+v", v)
	}

	// 退避期内（30s < 1m）自动扫描不打上游
	clk.Advance(30 * time.Second)
	_ = svc.claimDailyLogin(ctx, acc, false)
	if n := f.loginCompleteCalls(); n != 1 {
		t.Fatalf("calls inside backoff = %d, want 1", n)
	}

	// 1m 后重试：仍失败 → FailCount=2，退避变 2m
	clk.Advance(31 * time.Second)
	st = svc.claimDailyLogin(ctx, acc, false)
	if st.FailCount != 2 || f.loginCompleteCalls() != 2 {
		t.Fatalf("second failure state = %+v calls=%d", st, f.loginCompleteCalls())
	}
	// 2m 退避：+90s 跳过
	clk.Advance(90 * time.Second)
	_ = svc.claimDailyLogin(ctx, acc, false)
	if f.loginCompleteCalls() != 2 {
		t.Fatalf("calls inside 2m backoff = %d, want 2", f.loginCompleteCalls())
	}

	// 手动触发绕过退避：立即打上游（第 3 次）
	st = svc.claimDailyLogin(ctx, acc, true)
	if f.loginCompleteCalls() != 3 || st.FailCount != 3 {
		t.Fatalf("manual bypass: calls=%d state=%+v", f.loginCompleteCalls(), st)
	}

	// 上游恢复 → 成功：清错误、重置退避、余额回查
	f.setLoginErr(0)
	st = svc.claimDailyLogin(ctx, acc, true)
	if st.Date != "2026-12-23" || st.Result != "claimed" || st.LastError != "" || st.FailCount != 0 {
		t.Fatalf("recovered state = %+v", st)
	}
	if ps := svc.pointsSnapshotFor("main"); !ps.HasValue || ps.Total != 110 {
		t.Fatalf("points cache after recovery = %+v", ps)
	}
}

func TestDailyRetryBackoff(t *testing.T) {
	cases := []struct {
		fail int
		want time.Duration
	}{
		{1, time.Minute}, {2, 2 * time.Minute}, {3, 4 * time.Minute}, {4, 8 * time.Minute},
		{5, 16 * time.Minute}, {6, 30 * time.Minute}, {7, 30 * time.Minute}, {50, 30 * time.Minute},
	}
	for _, c := range cases {
		if got := dailyRetryBackoff(c.fail); got != c.want {
			t.Fatalf("dailyRetryBackoff(%d) = %v, want %v", c.fail, got, c.want)
		}
	}
}

func TestDailyLoginUsesBeijingDateAcrossMidnight(t *testing.T) {
	// 纯函数：UTC 15:59:59 = 北京 23:59:59（同一天）；UTC 16:00:00 = 北京次日 00:00:00
	if got := cstDate(time.Date(2026, 12, 23, 15, 59, 59, 0, time.UTC)); got != "2026-12-23" {
		t.Fatalf("cstDate(15:59:59Z) = %s, want 2026-12-23", got)
	}
	if got := cstDate(time.Date(2026, 12, 23, 16, 0, 0, 0, time.UTC)); got != "2026-12-24" {
		t.Fatalf("cstDate(16:00:00Z) = %s, want 2026-12-24", got)
	}

	f := newFakeSeko(t)
	f.setPoints(100, 0)
	svc := newPanelSvc(t, f)
	clk := &testClock{t: time.Date(2026, 12, 23, 23, 59, 0, 0, cstZone)}
	svc.nowFn = clk.Now
	ctx := context.Background()
	acc := &svc.cfg.Accounts[0]

	st := svc.claimDailyLogin(ctx, acc, false)
	if st.Date != "2026-12-23" || st.Result != "claimed" {
		t.Fatalf("day-1 state = %+v", st)
	}
	// 跨过北京时间零点：上游新的一天（loginDone=false），扫描再次领取
	f.setLoginDone(false)
	f.setPoints(100, 0)
	clk.Set(time.Date(2026, 12, 24, 0, 0, 20, 0, cstZone)) // UTC 2026-12-23 16:00:20
	st = svc.claimDailyLogin(ctx, acc, false)
	if st.Date != "2026-12-24" || st.Result != "claimed" || f.loginCompleteCalls() != 2 {
		t.Fatalf("day-2 state = %+v calls=%d", st, f.loginCompleteCalls())
	}
	// 新一天内再次扫描不重复调用
	clk.Advance(30 * time.Second)
	_ = svc.claimDailyLogin(ctx, acc, false)
	if f.loginCompleteCalls() != 2 {
		t.Fatalf("calls after day-2 repeat = %d, want 2", f.loginCompleteCalls())
	}
}

func TestAdminClaimDailyEndpoints(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(100, 0)
	svc := newPanelSvc(t, f)
	clk := &testClock{t: time.Date(2026, 12, 23, 11, 0, 0, 0, cstZone)}
	svc.nowFn = clk.Now

	// 全部账号
	rec := panelPost(t, svc, "/admin/accounts/claim-daily", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST claim-daily = %d: %s", rec.Code, rec.Body.String())
	}
	var all struct {
		OK       bool          `json:"ok"`
		Accounts []accountView `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !all.OK || len(all.Accounts) != 1 || !all.Accounts[0].DailyLoginToday || all.Accounts[0].DailyLoginResult != "claimed" {
		t.Fatalf("claim-all response = %+v", all)
	}
	if n := f.loginCompleteCalls(); n != 1 {
		t.Fatalf("complete calls = %d, want 1", n)
	}

	// 单个账号（今天已领 → 幂等，不再打上游）
	rec = panelPost(t, svc, "/admin/accounts/main/claim-daily", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST account claim-daily = %d: %s", rec.Code, rec.Body.String())
	}
	var one struct {
		OK      bool         `json:"ok"`
		Account *accountView `json:"account"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &one); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !one.OK || one.Account == nil || !one.Account.DailyLoginToday {
		t.Fatalf("claim-one response = %+v", one)
	}
	if n := f.loginCompleteCalls(); n != 1 {
		t.Fatalf("complete calls after single = %d, want 1", n)
	}

	// 未知账号 → 404 + NotFound
	rec = panelPost(t, svc, "/admin/accounts/nope/claim-daily", "")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), codeNotFound) {
		t.Fatalf("unknown account = %d: %s", rec.Code, rec.Body.String())
	}

	// 只接受 POST
	if rec := panelGet(t, svc, "/admin/accounts/claim-daily"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET claim-daily = %d, want 405", rec.Code)
	}
}

func TestAdminClaimDailyAuth(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(100, 0)
	svc := newPanelSvc(t, f)
	svc.cfg.PanelAuth = "seko:test-pass"
	h := svc.Routes()

	// 无凭据 → 401
	rec := p1Req(t, h, http.MethodPost, "/admin/accounts/claim-daily", "", "", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no-auth claim-daily = %d, want 401", rec.Code)
	}
	if f.loginCompleteCalls() != 0 {
		t.Fatal("unauthorized request must not reach upstream")
	}
	// 带 Basic Auth → 200
	rec = p1Req(t, h, http.MethodPost, "/admin/accounts/claim-daily", "", "seko", "test-pass")
	if rec.Code != http.StatusOK {
		t.Fatalf("auth claim-daily = %d: %s", rec.Code, rec.Body.String())
	}
	if f.loginCompleteCalls() != 1 {
		t.Fatalf("complete calls = %d, want 1", f.loginCompleteCalls())
	}
}

func TestDailyLoginLoopClaimsOnStartupAndStops(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(100, 0)
	svc := newPanelSvc(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { svc.dailyLoginLoop(ctx); close(done) }()

	deadline := time.Now().Add(3 * time.Second)
	for {
		st := svc.dailyLoginSnapshot("main")
		ps := svc.pointsSnapshotFor("main")
		if st.Date == cstDate(time.Now()) && st.Result == "claimed" && ps.HasValue && ps.Total == 110 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("loop did not claim on startup: state=%+v points=%+v", st, ps)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("dailyLoginLoop did not stop after cancel")
	}
	if n := f.loginCompleteCalls(); n != 1 {
		t.Fatalf("complete calls = %d, want 1", n)
	}
}

func TestDailyLoginAutoConfig(t *testing.T) {
	// applyDefaults 默认开启（nil → true）
	on := &Config{}
	on.applyDefaults()
	if !on.DailyLoginAutoEnabled() {
		t.Fatal("applyDefaults should enable daily login auto by default")
	}
	// 未经 applyDefaults 的零值 Config 视为关闭（测试装配不会意外起后台领取）
	if (&Config{}).DailyLoginAutoEnabled() {
		t.Fatal("zero Config without applyDefaults must be disabled")
	}
	// 显式 false 尊重
	off := false
	explicitOff := &Config{DailyLoginAuto: &off}
	explicitOff.applyDefaults()
	if explicitOff.DailyLoginAutoEnabled() {
		t.Fatal("explicit daily_login_auto=false must stay disabled")
	}

	// JSON 配置 + 环境变量覆盖
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfgJSON := `{"api_keys":["k"],"accounts":[{"name":"main","token":"tok","user_id":"u","clientid":"c"}],"daily_login_auto":false}`
	if err := os.WriteFile(path, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SEKO2API_DAILY_LOGIN_AUTO", "")
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.DailyLoginAutoEnabled() {
		t.Fatal("config daily_login_auto=false should disable")
	}
	t.Setenv("SEKO2API_DAILY_LOGIN_AUTO", "1")
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig env on: %v", err)
	}
	if !cfg.DailyLoginAutoEnabled() {
		t.Fatal("SEKO2API_DAILY_LOGIN_AUTO=1 should override config false")
	}
	t.Setenv("SEKO2API_DAILY_LOGIN_AUTO", "0")
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig env off: %v", err)
	}
	if cfg.DailyLoginAutoEnabled() {
		t.Fatal("SEKO2API_DAILY_LOGIN_AUTO=0 should disable")
	}
	// 非法值静默忽略（与其他环境变量解析一致：回落到配置/默认值）
	t.Setenv("SEKO2API_DAILY_LOGIN_AUTO", "banana")
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig env invalid: %v", err)
	}
	if cfg.DailyLoginAutoEnabled() {
		t.Fatal("invalid env should fall back to config false")
	}
}
