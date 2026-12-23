package main

// p1_test.go — P1 四项加固的零计费回归测试：
//  1. 保留期清理（任务/内存视频/产物/孤儿文件 + 条数上限 + 配置默认值与 env 覆盖）
//  2. 管理面板 Basic Auth（/panel、/v1/stats、/admin/* 受保护；接口面与 /healthz 不受影响）
//  3. 按 API Key 的令牌桶限流（/v1/* 与 /api/v3/* 共用桶、按 key 隔离、429 信封与 Retry-After）
//  4. 等待账号槽位的排队上限（超出 429；取消语义不变）
//  5. HTTP 服务超时配置（ReadHeader 10s / Read 30s / Idle 90s / Write 0）

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newP1Config 返回一份手动配置的测试配置（不调用 applyDefaults：字段按测试意图显式给定）。
func newP1Config(t *testing.T, mutate func(*Config)) *Config {
	t.Helper()
	cfg := &Config{
		APIKeys:                 []string{"kA", "kB"},
		DefaultModel:            "seko-nb3",
		Accounts:                []Account{{Name: "main", Token: "tok", UserID: "uid", ClientID: "cid", CanvasID: "canvas-1"}},
		PollIntervalMS:          10,
		GenerationTimeoutS:      5,
		MaxConcurrentPerAccount: 4,
		TaskStorePath:           filepath.Join(t.TempDir(), "ark_tasks.json"),
		ArtifactDir:             "-",
		ArtifactWaitS:           120,
	}
	if mutate != nil {
		mutate(cfg)
	}
	return cfg
}

// ---- 1) 保留期清理 ----

func TestRetentionSweepPurgesOldTerminalTasksAndArtifacts(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArtifactSvc(t, f) // 产物转存开启：ArtifactDir = t.TempDir()/artifacts
	now := time.Now()
	svc.cfg.TaskRetentionDays = 7
	svc.cfg.TaskMaxCount = -1 // 本测试只测保留期

	old := now.Add(-8 * 24 * time.Hour).Unix()
	fresh := now.Add(-time.Hour).Unix()
	seed := []struct {
		id      string
		status  string
		created int64
	}{
		{"old-success", arkStatusSucceeded, old},
		{"old-failed", arkStatusFailed, old},
		{"old-running", arkStatusRunning, old}, // 非终态不删
		{"fresh-success", arkStatusSucceeded, fresh},
		{"zero-expired", arkStatusExpired, 0}, // 缺时间戳的脏记录不删
	}
	for _, s := range seed {
		if err := svc.ark.Put(&ArkTask{ID: s.id, Status: s.status, CreatedAt: s.created, UpdatedAt: s.created}); err != nil {
			t.Fatalf("seed %s: %v", s.id, err)
		}
	}
	if err := os.MkdirAll(svc.cfg.ArtifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile := func(name string, mtime time.Time) string {
		p := filepath.Join(svc.cfg.ArtifactDir, name)
		if err := os.WriteFile(p, []byte("fake-mp4-payload-0123456789"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	oldArt := writeFile("old-success.mp4", now.Add(-8*24*time.Hour))
	freshArt := writeFile("fresh-success.mp4", now.Add(-time.Hour))
	oldOrphan := writeFile("cgt-20261201000000-orphn.mp4", now.Add(-8*24*time.Hour))
	freshOrphan := writeFile("cgt-20261222230000-orphn.mp4", now.Add(-time.Hour))
	staleTmp := writeFile(".ark-artifact-stale.tmp", now.Add(-2*time.Hour))
	freshTmp := writeFile(".ark-artifact-fresh.tmp", now.Add(-time.Minute))

	// 内存 /v1/videos 任务：旧的淘汰，新的保留
	svc.videoMu.Lock()
	svc.videos["vid-old"] = &videoTask{ID: "vid-old", CreatedAt: old}
	svc.videos["vid-fresh"] = &videoTask{ID: "vid-fresh", CreatedAt: fresh}
	svc.videoMu.Unlock()

	rep, err := svc.retentionSweep(now)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if rep.TasksPurged != 2 || rep.VideosPurged != 1 || rep.FilesRemoved != 1 || rep.OrphansRemoved != 2 {
		t.Fatalf("report unexpected: %+v", rep)
	}
	if rep.BytesFreed <= 0 {
		t.Fatalf("bytes freed should be > 0: %+v", rep)
	}
	for _, gone := range []string{"old-success", "old-failed"} {
		if _, ok := svc.ark.Get(gone); ok {
			t.Fatalf("%s should be purged", gone)
		}
	}
	for _, kept := range []string{"old-running", "fresh-success", "zero-expired"} {
		if _, ok := svc.ark.Get(kept); !ok {
			t.Fatalf("%s must be kept", kept)
		}
	}
	if _, err := os.Stat(oldArt); !os.IsNotExist(err) {
		t.Fatalf("old artifact should be removed: %v", err)
	}
	for _, keptFile := range []string{freshArt, freshOrphan, freshTmp} {
		if _, err := os.Stat(keptFile); err != nil {
			t.Fatalf("%s must be kept: %v", keptFile, err)
		}
	}
	for _, goneFile := range []string{oldOrphan, staleTmp} {
		if _, err := os.Stat(goneFile); !os.IsNotExist(err) {
			t.Fatalf("%s should be removed: %v", goneFile, err)
		}
	}
	svc.videoMu.Lock()
	_, hadOld := svc.videos["vid-old"]
	_, hadFresh := svc.videos["vid-fresh"]
	svc.videoMu.Unlock()
	if hadOld || !hadFresh {
		t.Fatalf("video purge unexpected: old=%v fresh=%v", hadOld, hadFresh)
	}

	// 幂等：再扫一次不产生任何变更
	rep2, err := svc.retentionSweep(now)
	if err != nil || rep2.TasksPurged != 0 || rep2.VideosPurged != 0 || rep2.FilesRemoved != 0 || rep2.OrphansRemoved != 0 {
		t.Fatalf("second sweep should be a no-op: %+v err=%v", rep2, err)
	}
}

func TestRetentionSweepMaxCountDropsOldestTerminalOnly(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArtifactSvc(t, f)
	now := time.Now()
	svc.cfg.TaskRetentionDays = -1 // 关闭按天清理
	svc.cfg.TaskMaxCount = 3

	base := now.Unix()
	for i, id := range []string{"t1", "t2", "t3", "t4", "t5"} {
		if err := svc.ark.Put(&ArkTask{ID: id, Status: arkStatusSucceeded, CreatedAt: base - int64(5-i), UpdatedAt: base}); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.ark.Put(&ArkTask{ID: "trun", Status: arkStatusRunning, CreatedAt: base, UpdatedAt: base}); err != nil {
		t.Fatal(err)
	}
	rep, err := svc.retentionSweep(now)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if rep.TasksPurged != 3 {
		t.Fatalf("purged = %d, want 3", rep.TasksPurged)
	}
	if got := svc.ark.Count(); got != 3 {
		t.Fatalf("count = %d, want 3", got)
	}
	for _, gone := range []string{"t1", "t2", "t3"} {
		if _, ok := svc.ark.Get(gone); ok {
			t.Fatalf("%s (oldest terminal) should be purged", gone)
		}
	}
	for _, kept := range []string{"trun", "t4", "t5"} {
		if _, ok := svc.ark.Get(kept); !ok {
			t.Fatalf("%s must be kept", kept)
		}
	}
}

func TestRetentionSweepDisabled(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArtifactSvc(t, f)
	svc.cfg.TaskRetentionDays = -1
	svc.cfg.TaskMaxCount = -1
	old := time.Now().Add(-30 * 24 * time.Hour).Unix()
	if err := svc.ark.Put(&ArkTask{ID: "ancient", Status: arkStatusSucceeded, CreatedAt: old, UpdatedAt: old}); err != nil {
		t.Fatal(err)
	}
	rep, err := svc.retentionSweep(time.Now())
	if err != nil || rep != (retentionReport{}) {
		t.Fatalf("disabled sweep should be a no-op: %+v err=%v", rep, err)
	}
	if _, ok := svc.ark.Get("ancient"); !ok {
		t.Fatal("disabled retention must not purge tasks")
	}
}

func TestRetentionConfigDefaultsAndEnv(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"api_keys":["k"],"accounts":[{"name":"a","token":"t","user_id":"u","clientid":"c"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// 默认值
	for _, k := range []string{"SEKO2API_TASK_RETENTION_DAYS", "SEKO2API_TASK_MAX_COUNT", "SEKO2API_PANEL_AUTH", "SEKO2API_API_KEY_RATE_LIMIT_RPM", "SEKO2API_MAX_WAITING_REQUESTS"} {
		t.Setenv(k, "")
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if cfg.TaskRetentionDays != 7 || cfg.TaskMaxCount != 2000 || cfg.APIKeyRateLimitRPM != 600 || cfg.MaxWaitingRequests != 32 || cfg.PanelAuth != "" {
		t.Fatalf("defaults unexpected: %+v", cfg)
	}
	if d := cfg.TaskRetention(); d != 7*24*time.Hour {
		t.Fatalf("TaskRetention() = %v", d)
	}

	// env 覆盖
	t.Setenv("SEKO2API_TASK_RETENTION_DAYS", "3")
	t.Setenv("SEKO2API_TASK_MAX_COUNT", "100")
	t.Setenv("SEKO2API_PANEL_AUTH", "seko:pw-123")
	t.Setenv("SEKO2API_API_KEY_RATE_LIMIT_RPM", "120")
	t.Setenv("SEKO2API_MAX_WAITING_REQUESTS", "8")
	cfg, err = LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig env: %v", err)
	}
	if cfg.TaskRetentionDays != 3 || cfg.TaskMaxCount != 100 || cfg.APIKeyRateLimitRPM != 120 || cfg.MaxWaitingRequests != 8 || cfg.PanelAuth != "seko:pw-123" {
		t.Fatalf("env overrides unexpected: %+v", cfg)
	}

	// 非法 panel_auth：缺冒号 / 空用户名 / 空密码 都要在启动时报错
	for _, bad := range []string{"nocolon", ":pass", "user:"} {
		t.Setenv("SEKO2API_PANEL_AUTH", bad)
		if _, err := LoadConfig(cfgPath); err == nil || !strings.Contains(err.Error(), "panel_auth") {
			t.Fatalf("panel_auth %q: want error, got %v", bad, err)
		}
	}
}

// ---- 2) 面板 Basic Auth ----

func p1Req(t *testing.T, h http.Handler, method, path, body, user, pass string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *strings.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rdr)
	if user != "" || pass != "" {
		req.SetBasicAuth(user, pass)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPanelBasicAuthProtectsManagementSurface(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	svc.cfg.PanelAuth = "seko:s3cret-pass"
	h := svc.Routes()

	// 受保护的 GET 面：无凭据 → 401 + WWW-Authenticate；错密码 → 401；正确 → 200
	protected := []string{"/panel", "/v1/stats", "/admin/config", "/admin/logs", "/admin/errors"}
	for _, p := range protected {
		rec := p1Req(t, h, http.MethodGet, p, "", "", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without auth = %d, want 401", p, rec.Code)
		}
		if wa := rec.Header().Get("WWW-Authenticate"); !strings.Contains(wa, "Basic realm=") {
			t.Fatalf("%s missing WWW-Authenticate, got %q", p, wa)
		}
		if p == "/panel" && !strings.Contains(rec.Body.String(), "panel authentication required") {
			t.Fatalf("/panel 401 body unexpected: %s", rec.Body.String())
		}
		if p == "/panel" && strings.Contains(rec.Body.String(), "<html") {
			t.Fatal("unauthenticated /panel must not return the HTML shell")
		}
		if rec := p1Req(t, h, http.MethodGet, p, "", "seko", "wrong"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s wrong password = %d, want 401", p, rec.Code)
		}
		if rec := p1Req(t, h, http.MethodGet, p, "", "seko", "s3cret-pass"); rec.Code != http.StatusOK {
			t.Fatalf("%s with auth = %d, want 200 (%s)", p, rec.Code, rec.Body.String())
		}
	}
	// POST 管理端点同样受保护，且未认证时不得触发上游查询
	// 先等上面已认证的 GET /v1/stats 触发的后台余额刷新跑完（异步 goroutine，否则计数会串到 before 之后）。
	svc.jobs.Wait()
	beforeRefresh := f.count("points/view/current")
	if rec := p1Req(t, h, http.MethodPost, "/admin/accounts/refresh", "", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST refresh without auth = %d, want 401", rec.Code)
	}
	if n := f.count("points/view/current"); n != beforeRefresh {
		t.Fatalf("unauthenticated refresh must not call upstream: before=%d after=%d", beforeRefresh, n)
	}
	if rec := p1Req(t, h, http.MethodPost, "/admin/accounts/refresh", "", "seko", "s3cret-pass"); rec.Code != http.StatusOK {
		t.Fatalf("POST refresh with auth = %d, want 200", rec.Code)
	}
	// 根路径重定向也在保护范围内
	if rec := p1Req(t, h, http.MethodGet, "/", "", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET / without auth = %d, want 401", rec.Code)
	}
	if rec := p1Req(t, h, http.MethodGet, "/", "", "seko", "s3cret-pass"); rec.Code != http.StatusTemporaryRedirect || rec.Header().Get("Location") != "/panel" {
		t.Fatalf("GET / with auth = %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// 不在此范围内的面：/healthz 与 API 面（API Key）不受 Basic Auth 影响
	if rec := p1Req(t, h, http.MethodGet, "/healthz", "", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("/healthz without auth = %d, want 200", rec.Code)
	}
	rec := arkDo(t, svc, http.MethodGet, "/v1/models", "", panelTestKeyA, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/models with API key only = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}

	// 空 panel_auth = 不鉴权（本地默认，向后兼容）
	svc.cfg.PanelAuth = ""
	if rec := p1Req(t, svc.Routes(), http.MethodGet, "/panel", "", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("open panel without panel_auth = %d, want 200", rec.Code)
	}
}

// ---- 3) 按 API Key 的令牌桶限流 ----

func TestAPIKeyRateLimitPerKeyAndEnvelopes(t *testing.T) {
	f := newFakeSeko(t)
	cfg := newP1Config(t, func(c *Config) { c.APIKeyRateLimitRPM = 6 }) // rate=0.1/s, burst=max(10,0.6)=10
	sk := NewSeko(newTestCrypto(t))
	sk.Base = f.srv.URL
	svc, err := NewService(cfg, sk)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// kA：前 10 个（burst）全 200，第 11 个 429
	for i := 0; i < 10; i++ {
		if rec := arkDo(t, svc, http.MethodGet, "/v1/models", "", "kA", nil); rec.Code != http.StatusOK {
			t.Fatalf("request %d = %d, want 200 (%s)", i+1, rec.Code, rec.Body.String())
		}
	}
	rec := arkDo(t, svc, http.MethodGet, "/v1/models", "", "kA", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("11th request = %d, want 429", rec.Code)
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" || ra == "0" {
		t.Fatalf("Retry-After missing or zero: %q", ra)
	}
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode 429: %v", err)
	}
	if env.Error.Code != codeRateLimit || !strings.Contains(env.Error.Message, "rate limit exceeded") {
		t.Fatalf("v1 429 envelope unexpected: %+v", env.Error)
	}

	// kB 独立桶，不受 kA 影响
	if rec := arkDo(t, svc, http.MethodGet, "/v1/models", "", "kB", nil); rec.Code != http.StatusOK {
		t.Fatalf("kB should have its own bucket, got %d", rec.Code)
	}
	// 非法 key：仍 401（不是 429）
	if rec := arkDo(t, svc, http.MethodGet, "/v1/models", "", "kX", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid key = %d, want 401", rec.Code)
	}
	// 方舟面共用同一个桶：kA 已打满 → 429 方舟错误信封
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/cgt-nope", "", "kA", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("ark face after bucket exhausted = %d, want 429", rec.Code)
	}
	var arkEnv struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &arkEnv); err != nil {
		t.Fatalf("decode ark 429: %v", err)
	}
	if arkEnv.Error.Code != "RateLimitExceeded.EndpointRPMExceeded" || arkEnv.Error.Type != "TooManyRequests" {
		t.Fatalf("ark 429 envelope unexpected: %+v", arkEnv.Error)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("ark 429 missing Retry-After")
	}
}

func TestAPIKeyRateLimitRefillsOverTime(t *testing.T) {
	f := newFakeSeko(t)
	cfg := newP1Config(t, func(c *Config) { c.APIKeyRateLimitRPM = 600 }) // rate=10/s, burst=60
	sk := NewSeko(newTestCrypto(t))
	sk.Base = f.srv.URL
	svc, err := NewService(cfg, sk)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	for i := 0; i < 60; i++ {
		if rec := arkDo(t, svc, http.MethodGet, "/v1/models", "", "kA", nil); rec.Code != http.StatusOK {
			t.Fatalf("burst request %d = %d, want 200", i+1, rec.Code)
		}
	}
	if rec := arkDo(t, svc, http.MethodGet, "/v1/models", "", "kA", nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("61st request = %d, want 429", rec.Code)
	}
	// 10 tokens/s ⇒ 150ms 至少补回 1 个令牌
	time.Sleep(150 * time.Millisecond)
	if rec := arkDo(t, svc, http.MethodGet, "/v1/models", "", "kA", nil); rec.Code != http.StatusOK {
		t.Fatalf("request after refill = %d, want 200", rec.Code)
	}
}

func TestAPIKeyRateLimitDisabledWhenNegative(t *testing.T) {
	f := newFakeSeko(t)
	cfg := newP1Config(t, func(c *Config) { c.APIKeyRateLimitRPM = -1 })
	sk := NewSeko(newTestCrypto(t))
	sk.Base = f.srv.URL
	svc, err := NewService(cfg, sk)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	for i := 0; i < 80; i++ {
		if rec := arkDo(t, svc, http.MethodGet, "/v1/models", "", "kA", nil); rec.Code != http.StatusOK {
			t.Fatalf("request %d = %d, want 200 (limiter should be disabled)", i+1, rec.Code)
		}
	}
}

// ---- 4) 等待账号槽位的排队上限 ----

func TestMaxWaitingRequestsRejectsOverflow(t *testing.T) {
	f := newFakeSeko(t)
	cfg := newP1Config(t, func(c *Config) {
		c.APIKeyRateLimitRPM = -1 // 关限流，单独测等待上限
		c.MaxConcurrentPerAccount = 1
		c.MaxWaitingRequests = 2
	})
	sk := NewSeko(newTestCrypto(t))
	sk.Base = f.srv.URL
	svc, err := NewService(cfg, sk)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	// 占满唯一的账号槽位 → 后续请求都只能排队
	svc.accts.list()[0].Sem <- struct{}{}

	// /v1/models 不占账号槽；用 /v1/images/generations（校验通过后会等槽位）
	imgBody := `{"model":"seko-nb3","prompt":"a cat walking","size":"16:9"}`
	ctxs := make([]context.CancelFunc, 0, 2)
	codes := make(chan int, 2)
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		ctxs = append(ctxs, cancel)
		go func(c context.Context) {
			req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(imgBody))
			req.Header.Set("Authorization", "Bearer kA")
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(c)
			rec := httptest.NewRecorder()
			svc.Routes().ServeHTTP(rec, req)
			codes <- rec.Code
		}(ctx)
	}
	deadline := time.Now().Add(3 * time.Second)
	for svc.acctWaiting.Load() != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("waiters not registered: waiting=%d", svc.acctWaiting.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 第 3 个排队者：立即 429（不阻塞）
	rec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", imgBody, "kA", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("overflow images = %d, want 429 (%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("Retry-After = %q, want 5", rec.Header().Get("Retry-After"))
	}
	if !strings.Contains(rec.Body.String(), "too many requests waiting for an account slot") || !strings.Contains(rec.Body.String(), codeRateLimit) {
		t.Fatalf("overflow body unexpected: %s", rec.Body.String())
	}

	// 方舟创建面：同样 429（方舟错误信封）
	arkBody := `{"model":"seko-video-2.0","content":[{"type":"text","text":"一只橘猫在雪夜木屋窗台上打哈欠，暖黄灯光"}],"resolution":"720p","ratio":"16:9","duration":5}`
	rec = arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", arkBody, "kA", nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "RateLimitExceeded.EndpointRPMExceeded") || !strings.Contains(rec.Body.String(), "too many requests waiting for an account slot") {
		t.Fatalf("overflow ark = %d %s", rec.Code, rec.Body.String())
	}
	// /v1/videos 面：同样 429
	rec = arkDo(t, svc, http.MethodPost, "/v1/videos", `{"prompt":"a cat walking"}`, "kA", nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "too many requests waiting for an account slot") {
		t.Fatalf("overflow videos = %d %s", rec.Code, rec.Body.String())
	}

	// 取消正在等待的请求：语义不变（408 request canceled），等待计数归零
	for _, c := range ctxs {
		c()
	}
	for i := 0; i < 2; i++ {
		select {
		case code := <-codes:
			if code != http.StatusRequestTimeout {
				t.Fatalf("canceled waiter = %d, want 408", code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("canceled waiter did not return")
		}
	}
	if n := svc.acctWaiting.Load(); n != 0 {
		t.Fatalf("waiting counter leaked: %d", n)
	}
	<-svc.accts.list()[0].Sem

	// 槽位释放后恢复正常
	if rec := arkDo(t, svc, http.MethodGet, "/v1/models", "", "kA", nil); rec.Code != http.StatusOK {
		t.Fatalf("models after release = %d", rec.Code)
	}
}

// ---- 5) HTTP 服务超时 ----

func TestNewHTTPServerTimeouts(t *testing.T) {
	svc := newTestService(t)
	srv := newHTTPServer(&Config{Listen: "127.0.0.1:0"}, svc)
	if srv.Addr != "127.0.0.1:0" {
		t.Fatalf("Addr = %q", srv.Addr)
	}
	if srv.ReadHeaderTimeout != 10*time.Second {
		t.Fatalf("ReadHeaderTimeout = %v, want 10s", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != 30*time.Second {
		t.Fatalf("ReadTimeout = %v, want 30s", srv.ReadTimeout)
	}
	if srv.IdleTimeout != 90*time.Second {
		t.Fatalf("IdleTimeout = %v, want 90s", srv.IdleTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %v, want 0 (sync generation may run up to generation_timeout_s)", srv.WriteTimeout)
	}
	if srv.Handler == nil {
		t.Fatal("Handler is nil")
	}
}
