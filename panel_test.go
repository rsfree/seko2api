package main

// panel_test.go — 管理面板（/panel + /v1/stats + /admin/* + 请求日志中间件）的零计费测试。
//
// 重点验证：
//   - 路由：/panel 200、/panel/ 与 / 307 到 /panel、未知子路径 404
//   - 脱敏：任何面板响应都不含账号 token、API Key、完整 user_id / clientid
//   - 聚合：账号余额缓存、任务（方舟 + /v1/videos 内存）、产物、模型档位、成本矩阵
//   - 日志中间件：路径模式（不落 /files 的 capability 签名）、状态/业务码/账号归属、面板请求不落日志
//   - 刷新余额：上游只读查询、节流、未知账号 404、过期后台刷新

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	panelTestUserID   = "2132018141323354114"
	panelTestClientID = "e5cd7e4891bf95d1d19206ce24a7b32e"
	panelTestKeyA     = "sk-panel-supersecret-key-a"
	panelTestKeyB     = "sk-panel-supersecret-key-b"
	panelTestSigTail  = "c2lnbmF0dXJlLXNlY3JldC1kb25vdC1sZWFr"
	panelTestCapSig   = "0123456789abcdef0123456789abcdef"
)

func panelTestToken() string {
	claims := `{"loginType":"login","loginId":"sys_user:` + panelTestUserID + `","clientid":"` + panelTestClientID + `","tenantId":"000000","userId":2132018141323354114,"userName":"SMS_29691JX4eJ"}`
	return "eyJhbGciOiJIUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + "." + panelTestSigTail
}

// newPanelSvc 装配带真实形态凭据（测试专用假值）的面板测试服务；上游全部打 fakeSeko。
func newPanelSvc(t *testing.T, f *fakeSeko) *Service {
	t.Helper()
	cfg := &Config{
		APIKeys:                 []string{panelTestKeyA, panelTestKeyB},
		DefaultModel:            "seko-nb3",
		Accounts:                []Account{{Name: "main", Token: panelTestToken(), UserID: panelTestUserID, ClientID: panelTestClientID, CanvasID: "2135303812078489602"}},
		PollIntervalMS:          10,
		GenerationTimeoutS:      5,
		MaxConcurrentPerAccount: 4,
		TaskStorePath:           filepath.Join(t.TempDir(), "ark_tasks.json"),
		ArtifactWaitS:           120,
	}
	cfg.applyDefaults()
	cfg.ArtifactDir = "-"
	sk := NewSeko(newTestCrypto(t))
	sk.Base = f.srv.URL
	svc, err := NewService(cfg, sk)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func panelGet(t *testing.T, svc *Service, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	svc.Routes().ServeHTTP(rec, req)
	return rec
}

func panelPost(t *testing.T, svc *Service, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	svc.Routes().ServeHTTP(rec, req)
	return rec
}

// mustNotLeak 断言面板响应体不含任何凭据原文/片段。
func mustNotLeak(t *testing.T, label, body string) {
	t.Helper()
	for _, bad := range []string{
		panelTestToken(),
		panelTestSigTail,
		panelTestKeyA, panelTestKeyB,
		"sk-panel-supersecret",
		panelTestUserID,
		panelTestClientID,
	} {
		if bad != "" && strings.Contains(body, bad) {
			t.Fatalf("%s leaks secret fragment %q", label, bad)
		}
	}
}

func TestPanelPagesAndRedirects(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)

	rec := panelGet(t, svc, "/panel")
	if rec.Code != 200 {
		t.Fatalf("GET /panel = %d, want 200", rec.Code)
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("GET /panel Content-Type = %q", ct)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("missing CSP header, got %q", csp)
	}
	body := rec.Body.String()
	for _, want := range []string{"seko2api", "/v1/stats", "账号池", "生成调试", "任务与产物", "错误与日志"} {
		if !strings.Contains(body, want) {
			t.Fatalf("panel html missing %q", want)
		}
	}
	if strings.Contains(body, panelTestKeyA) || strings.Contains(body, panelTestToken()) {
		t.Fatal("panel html must not embed credentials")
	}

	cases := []struct{ path, loc string }{
		{"/panel/", "/panel"},
		{"/", "/panel"},
	}
	for _, c := range cases {
		r := panelGet(t, svc, c.path)
		if r.Code != http.StatusTemporaryRedirect {
			t.Fatalf("GET %s = %d, want 307", c.path, r.Code)
		}
		if loc := r.Header().Get("Location"); loc != c.loc {
			t.Fatalf("GET %s Location = %q, want %q", c.path, loc, c.loc)
		}
	}
	if r := panelGet(t, svc, "/panel/nope"); r.Code != 404 {
		t.Fatalf("GET /panel/nope = %d, want 404", r.Code)
	}
	if r := panelGet(t, svc, "/admin/accounts/main/refresh"); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET refresh endpoint = %d, want 405", r.Code)
	}
}

func seedPanelTasks(t *testing.T, svc *Service) {
	t.Helper()
	archived := "https://seko.1task.cn/files/cgt-20261222120000-aaaaa/" + panelTestCapSig + "/video.mp4"
	if err := svc.ark.Put(&ArkTask{
		ID: "cgt-20261222120000-aaaaa", UpstreamNodeID: "node-secret-1", Account: "main",
		KeyFingerprint: "0123456789abcdef", Model: "seko-video-2.0", UpstreamModel: "Seko-2-0-r2v",
		Prompt: "a cat walking through a sunlit garden", Duration: 5, Resolution: "720p", Ratio: "16:9",
		ExecutionExpiresAfter: 3600, ServiceTier: "default", OutputFormat: "mp4",
		Status: arkStatusSucceeded, EstimatedPoints: 10, ActualPoints: 10,
		ArchivedURL: archived, PublicBase: "https://seko.1task.cn",
		ArtifactBytes: 12345, ArtifactWidth: 1344, ArtifactHeight: 768,
		CreatedAt: 100, UpdatedAt: 200,
	}); err != nil {
		t.Fatalf("seed succeeded task: %v", err)
	}
	if err := svc.ark.Put(&ArkTask{
		ID: "cgt-20261222120100-bbbbb", UpstreamNodeID: "node-secret-2", Account: "main",
		KeyFingerprint: "0123456789abcdef", Model: "seko-video-2.0", UpstreamModel: "Seko-2-0-r2v",
		Prompt: "a dog running", Duration: 4, Resolution: "480p", Ratio: "16:9",
		ExecutionExpiresAfter: 3600, ServiceTier: "default", OutputFormat: "mp4",
		Status: arkStatusFailed, Error: &arkTaskError{Code: "ArtifactMissing", Message: "artifact not produced"},
		EstimatedPoints: 10, ActualPoints: 10, CreatedAt: 150, UpdatedAt: 180,
	}); err != nil {
		t.Fatalf("seed failed task: %v", err)
	}
	svc.videoMu.Lock()
	svc.videos["node-inmem-1"] = &videoTask{
		ID: "node-inmem-1", Account: "main", RequestedModel: "seko-video-2.0", UpstreamModel: "Seko-2-0-r2v",
		Prompt: "a fish swimming", Seconds: 4, Resolution: "480p", Size: "16:9", CreatedAt: 160,
	}
	svc.videoMu.Unlock()
	svc.panel.recordImage(imageGenRecord{
		TS: 170, Model: "seko-nb3", Account: "main", Count: 2,
		Size: "1344x756", SizeRequested: "16:9", SizeApplied: "ratio_only",
		Points: 2, ElapsedMS: 12345, Prompt: "an apple on a plate",
		URL: "https://seko-resource.example/0.jpg",
	})
}

func TestPanelStatsSanitizedAndAggregates(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(110, 30)
	svc := newPanelSvc(t, f)
	seedPanelTasks(t, svc)

	// 同步刷新余额（避免后台 goroutine 干扰断言）
	rec := panelPost(t, svc, "/admin/accounts/refresh", "")
	if rec.Code != 200 {
		t.Fatalf("POST refresh = %d body=%s", rec.Code, rec.Body.String())
	}
	var refreshResp struct {
		OK       bool          `json:"ok"`
		Accounts []accountView `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &refreshResp); err != nil {
		t.Fatalf("decode refresh resp: %v", err)
	}
	if !refreshResp.OK || len(refreshResp.Accounts) != 1 {
		t.Fatalf("refresh resp = %+v", refreshResp)
	}
	mustNotLeak(t, "refresh resp", rec.Body.String())

	rec = panelGet(t, svc, "/v1/stats")
	if rec.Code != 200 {
		t.Fatalf("GET /v1/stats = %d body=%s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	mustNotLeak(t, "/v1/stats", raw)

	var st panelStats
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if st.Version != serviceVersion {
		t.Fatalf("version = %q, want %q", st.Version, serviceVersion)
	}
	// 账号脱敏 + 余额
	if len(st.Accounts) != 1 {
		t.Fatalf("accounts = %d", len(st.Accounts))
	}
	a := st.Accounts[0]
	if a.Name != "main" || a.UserID != "2132…4114" || a.ClientIDHint != "e5cd…b32e" {
		t.Fatalf("account mask unexpected: %+v", a)
	}
	if a.TokenSubject != "SMS_29691JX4eJ" || !strings.Contains(a.TokenHint, "字符") {
		t.Fatalf("token hint unexpected: %+v", a)
	}
	if !a.CanvasConfigured || a.CanvasID != "2135303812078489602" || a.Status != "ok" {
		t.Fatalf("canvas fields unexpected: %+v", a)
	}
	if a.PointsTotal == nil || *a.PointsTotal != 110 || a.PointsUsed == nil || *a.PointsUsed != 30 {
		t.Fatalf("points cache unexpected: %+v", a)
	}
	if st.PointsKnown != 1 || st.PointsTotal != 110 || st.PointsUsed != 30 {
		t.Fatalf("points totals unexpected: known=%d total=%v used=%v", st.PointsKnown, st.PointsTotal, st.PointsUsed)
	}
	if !strings.Contains(raw, `"points_total":110`) {
		t.Fatalf("stats json should expose points_total 110: %s", raw)
	}

	// 任务：方舟 2 + /v1/videos 内存 1，按创建时间倒序
	if st.TasksTotal != 3 || len(st.Tasks) != 3 {
		t.Fatalf("tasks total=%d len=%d, want 3", st.TasksTotal, len(st.Tasks))
	}
	if st.Tasks[0].ID != "node-inmem-1" || st.Tasks[0].Source != "videos" || st.Tasks[0].Status != "running" {
		t.Fatalf("newest task unexpected: %+v", st.Tasks[0])
	}
	if st.Tasks[1].ID != "cgt-20261222120100-bbbbb" || st.Tasks[1].Source != "ark" || st.Tasks[1].Status != arkStatusFailed || st.Tasks[1].Error != "artifact not produced" {
		t.Fatalf("failed task unexpected: %+v", st.Tasks[1])
	}
	if st.Tasks[2].ID != "cgt-20261222120000-aaaaa" || !st.Tasks[2].Archived || st.Tasks[2].TokenEstimate != 120960 {
		t.Fatalf("succeeded task unexpected: %+v", st.Tasks[2])
	}
	if st.Tasks[2].VideoURL == "" || !strings.HasPrefix(st.Tasks[2].VideoURL, "https://seko.1task.cn/files/") {
		t.Fatalf("archived task url unexpected: %q", st.Tasks[2].VideoURL)
	}

	// 产物：1 个转存视频 + 1 个生图
	if st.ArtifactsTotal != 2 || len(st.Artifacts) != 2 {
		t.Fatalf("artifacts total=%d len=%d, want 2", st.ArtifactsTotal, len(st.Artifacts))
	}
	kinds := map[string]int{}
	for _, ar := range st.Artifacts {
		kinds[ar.Kind]++
	}
	if kinds["video"] != 1 || kinds["image"] != 1 {
		t.Fatalf("artifact kinds = %v", kinds)
	}

	// 模型与档位（全量图片模型表；seko-nb3 在前）
	if len(st.Models.Image) != len(Models) || st.Models.Image[0].Name != "seko-nb3" {
		t.Fatalf("image models unexpected: count=%d want=%d first=%q", len(st.Models.Image), len(Models), st.Models.Image[0].Name)
	}
	im := st.Models.Image[0]
	if len(im.Prices) != 3 || im.Prices[0].Res != "1K" || im.Prices[0].PromoPoints != 1 || im.Prices[0].ListPoints != 4 {
		t.Fatalf("image prices unexpected: %+v", im.Prices)
	}
	if len(im.Resolutions) != 3 || im.DefaultResolution != "1K" || len(im.Backgrounds) != 3 || len(im.Qualities) != 0 {
		t.Fatalf("image capabilities unexpected: %+v", im)
	}
	if len(st.Models.Video) != 1 || st.Models.Video[0].Name != "seko-video-2.0" || len(st.Models.Video[0].Resolutions) != 4 {
		t.Fatalf("video models unexpected: %+v", st.Models.Video)
	}
	vr := st.Models.Video[0].Resolutions
	if vr[0].Name != "480p" || !vr[0].Available || vr[0].PointsMax != 15 {
		t.Fatalf("480p resolution unexpected: %+v", vr[0])
	}
	if vr[2].Name != "1080p" || vr[2].Available {
		t.Fatalf("1080p should be unavailable on free channel: %+v", vr[2])
	}

	// 促销
	if st.Promo.EndsAt != promoEndAt.Unix() || st.Promo.WindowLabel == "" || st.Promo.EndsAtText == "" {
		t.Fatalf("promo unexpected: %+v", st.Promo)
	}

	// 用量
	u := st.Usage
	if u.TaskTotal != 3 || u.TaskSucceeded != 1 || u.TaskActive != 1 || u.TaskFailed != 1 {
		t.Fatalf("usage task counts unexpected: %+v", u)
	}
	if u.PointsActualVideo != 20 || u.PointsActualImages != 2 {
		t.Fatalf("usage actual points unexpected: %+v", u)
	}
	// 预估：ark 10 + 10 + /v1/videos 480p×4s=4 + 图片 2 = 26
	if u.PointsEstimatedTotal != 26 {
		t.Fatalf("usage estimated = %v, want 26", u.PointsEstimatedTotal)
	}
	if u.TokensEstimated != 120960 || u.ImagesTotal != 2 || u.ImagesCalls != 1 || u.Artifacts != 1 || u.ArtifactBytes != 12345 {
		t.Fatalf("usage totals unexpected: %+v", u)
	}
	rows := map[string]panelCostRow{}
	for _, r := range u.CostMatrix {
		rows[r.Source+"|"+r.Model+"|"+r.Resolution] = r
	}
	r720 := rows["ark|seko-video-2.0|720p"]
	if r720.Count != 1 || r720.Succeeded != 1 || r720.Failed != 0 || r720.PointsActual != 10 || r720.AvgPoints != 10 || r720.AvgSeconds != 100 {
		t.Fatalf("cost row 720p unexpected: %+v", r720)
	}
	r480 := rows["ark|seko-video-2.0|480p"]
	if r480.Count != 1 || r480.Succeeded != 0 || r480.Failed != 1 {
		t.Fatalf("cost row 480p unexpected: %+v", r480)
	}
	rimg := rows["image|seko-nb3|1344x756"]
	if rimg.Count != 1 || rimg.Items != 2 || rimg.PointsActual != 2 || rimg.AvgSeconds != 12.345 {
		t.Fatalf("cost row image unexpected: %+v", rimg)
	}
	rv := rows["videos|seko-video-2.0|480p"]
	if rv.Count != 1 || rv.PointsEstimated != 4 || rv.Succeeded != 0 {
		t.Fatalf("cost row /v1/videos unexpected: %+v", rv)
	}

	// 生图记录
	if len(st.Images) != 1 || st.Images[0].Prompt != "an apple on a plate" || st.Images[0].Points != 2 {
		t.Fatalf("images history unexpected: %+v", st.Images)
	}
	if st.LogCapacity != panelLogCap || st.LogRetained != 0 {
		t.Fatalf("log stats unexpected: cap=%d retained=%d", st.LogCapacity, st.LogRetained)
	}
}

func TestAdminConfigSanitized(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	rec := panelGet(t, svc, "/admin/config")
	if rec.Code != 200 {
		t.Fatalf("GET /admin/config = %d", rec.Code)
	}
	raw := rec.Body.String()
	mustNotLeak(t, "/admin/config", raw)
	var cv panelConfigView
	if err := json.Unmarshal(rec.Body.Bytes(), &cv); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	if cv.Version != serviceVersion || cv.AccountsCount != 1 || cv.APIKeysCount != 2 || cv.DefaultModel != "seko-nb3" {
		t.Fatalf("config view unexpected: %+v", cv)
	}
	if cv.ArtifactEnabled || cv.ArtifactDir != "-" || cv.MaxConcurrentPerAccount != 4 {
		t.Fatalf("config view unexpected: %+v", cv)
	}
	for _, forbidden := range []string{"api_keys\"", "\"token\"", "\"accounts\""} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("/admin/config must not expose %s: %s", forbidden, raw)
		}
	}
}

func TestAdminLogsAndErrors(t *testing.T) {
	f := newFakeSeko(t)
	f.setCheckOK(false) // 让合法视频请求走到积分闸 → 429（不调上游生成）
	svc := newPanelSvc(t, f)

	// 1) 无 key 生图 → 401 AuthenticationError
	r := arkDo(t, svc, http.MethodPost, "/v1/images/generations", `{}`, "", nil)
	if r.Code != 401 {
		t.Fatalf("unauth images = %d", r.Code)
	}
	// 2) 带 key 视频 → 积分不足 429 AccountRateLimitExceeded（选中账号 main）
	r = arkDo(t, svc, http.MethodPost, "/v1/videos", `{"model":"seko-video-2.0","prompt":"a cat walking"}`, panelTestKeyA, nil)
	if r.Code != 429 {
		t.Fatalf("video insufficient points = %d body=%s", r.Code, r.Body.String())
	}
	// 3) 不存在的方舟任务 → 404 InvalidEndpoint.NotFound
	r = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/cgt-nope", "", panelTestKeyA, nil)
	if r.Code != 404 {
		t.Fatalf("ark get missing = %d", r.Code)
	}
	// 4) 伪造签名的产物下载 → 404 NotFound（签名绝不能进日志）
	r = panelGet(t, svc, "/files/cgt-20261222120000-aaaaa/"+panelTestCapSig+"/video.mp4")
	if r.Code != 404 {
		t.Fatalf("fake artifact = %d", r.Code)
	}
	// 5) 健康检查不落日志
	if r := panelGet(t, svc, "/healthz"); r.Code != 200 {
		t.Fatalf("healthz = %d", r.Code)
	}
	// 6) 带 key 模型列表 → 200（成功请求也记录）
	r = arkDo(t, svc, http.MethodGet, "/v1/models", "", panelTestKeyA, nil)
	if r.Code != 200 {
		t.Fatalf("models = %d", r.Code)
	}
	// 7) 面板自身请求不落日志
	if r := panelGet(t, svc, "/v1/stats"); r.Code != 200 {
		t.Fatalf("stats = %d", r.Code)
	}

	// /admin/logs
	rec := panelGet(t, svc, "/admin/logs?limit=200")
	if rec.Code != 200 {
		t.Fatalf("GET /admin/logs = %d", rec.Code)
	}
	rawLogs := rec.Body.String()
	if strings.Contains(rawLogs, panelTestCapSig) {
		t.Fatalf("request log must not contain artifact signature: %s", rawLogs)
	}
	var lr struct {
		Logs     []reqLogEntry `json:"logs"`
		Total    int           `json:"total"`
		Capacity int           `json:"capacity"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &lr); err != nil {
		t.Fatalf("decode logs: %v", err)
	}
	if lr.Total != 5 || len(lr.Logs) != 5 || lr.Capacity != panelLogCap {
		t.Fatalf("logs total=%d len=%d cap=%d, want 5/5/%d", lr.Total, len(lr.Logs), lr.Capacity, panelLogCap)
	}
	// 新→旧
	if lr.Logs[0].Endpoint != "GET /v1/models" || lr.Logs[0].Status != 200 || lr.Logs[0].Code != "" {
		t.Fatalf("newest log unexpected: %+v", lr.Logs[0])
	}
	byEP := map[string]reqLogEntry{}
	for _, e := range lr.Logs {
		byEP[e.Endpoint] = e
	}
	wantEPs := []string{
		"POST /v1/images/generations",
		"POST /v1/videos",
		"GET /api/v3/contents/generations/tasks/{id}",
		"GET /files/{id}/{sig}/{name}",
		"GET /v1/models",
	}
	for _, ep := range wantEPs {
		if _, ok := byEP[ep]; !ok {
			t.Fatalf("missing log endpoint %q in %+v", ep, lr.Logs)
		}
	}
	if e := byEP["POST /v1/images/generations"]; e.Status != 401 || e.Code != "AuthenticationError" || e.Account != "" || e.Note == "" {
		t.Fatalf("unauth log unexpected: %+v", e)
	}
	if e := byEP["POST /v1/videos"]; e.Status != 429 || e.Code != "AccountRateLimitExceeded" || e.Account != "main" || e.Method != http.MethodPost {
		t.Fatalf("video log unexpected: %+v", e)
	}
	if e := byEP["GET /api/v3/contents/generations/tasks/{id}"]; e.Status != 404 || e.Code != "InvalidEndpoint.NotFound" {
		t.Fatalf("ark 404 log unexpected: %+v", e)
	}
	if e := byEP["GET /files/{id}/{sig}/{name}"]; e.Status != 404 || e.Code != "" {
		t.Fatalf("files 404 log unexpected: %+v", e)
	}
	// 日志不含凭据
	for _, e := range lr.Logs {
		b, _ := json.Marshal(e)
		mustNotLeak(t, "log entry", string(b))
		if strings.Contains(string(b), panelTestCapSig) {
			t.Fatalf("log entry leaks artifact sig: %s", b)
		}
	}

	// limit 生效
	rec = panelGet(t, svc, "/admin/logs?limit=2")
	lr2 := struct {
		Logs  []reqLogEntry `json:"logs"`
		Total int           `json:"total"`
	}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &lr2); err != nil {
		t.Fatalf("decode logs limit: %v", err)
	}
	if len(lr2.Logs) != 2 || lr2.Total != 5 {
		t.Fatalf("limit=2 got len=%d total=%d", len(lr2.Logs), lr2.Total)
	}

	// /admin/errors
	rec = panelGet(t, svc, "/admin/errors?days=7")
	if rec.Code != 200 {
		t.Fatalf("GET /admin/errors = %d", rec.Code)
	}
	mustNotLeak(t, "/admin/errors", rec.Body.String())
	var er panelErrors
	if err := json.Unmarshal(rec.Body.Bytes(), &er); err != nil {
		t.Fatalf("decode errors: %v", err)
	}
	if er.Total != 5 || er.Failed != 4 || er.Retained != 5 || er.Capacity != panelLogCap {
		t.Fatalf("errors summary unexpected: %+v", er)
	}
	if got, want := er.SuccessRate, 1.0/5.0; got < want-1e-9 || got > want+1e-9 {
		t.Fatalf("success rate = %v, want %v", got, want)
	}
	codeN := map[string]int{}
	for _, c := range er.ByCode {
		codeN[c.Key] = c.Count
	}
	for _, want := range []string{"AuthenticationError", "AccountRateLimitExceeded", "InvalidEndpoint.NotFound"} {
		if codeN[want] != 1 {
			t.Fatalf("by_code[%s] = %d, got %+v", want, codeN[want], er.ByCode)
		}
	}
	if len(er.ByCode) != 3 {
		t.Fatalf("by_code unexpected: %+v", er.ByCode)
	}
	statusN := map[string]int{}
	for _, c := range er.ByStatus {
		statusN[c.Key] = c.Count
	}
	for _, want := range []string{"200", "401", "404", "429"} {
		if statusN[want] == 0 {
			t.Fatalf("by_status missing %s: %+v", want, er.ByStatus)
		}
	}
	if statusN["404"] != 2 || statusN["401"] != 1 || statusN["429"] != 1 || statusN["200"] != 1 {
		t.Fatalf("by_status unexpected: %+v", er.ByStatus)
	}
	var filesAgg *panelEndpointAgg
	for i := range er.ByEndpoint {
		if er.ByEndpoint[i].Endpoint == "GET /files/{id}/{sig}/{name}" {
			filesAgg = &er.ByEndpoint[i]
		}
	}
	if filesAgg == nil || filesAgg.Total != 1 || filesAgg.Failed != 1 {
		t.Fatalf("by_endpoint files unexpected: %+v", er.ByEndpoint)
	}
}

func TestAccountRefreshThrottleAndUnknown(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(110, 0)
	svc := newPanelSvc(t, f)

	rec := panelPost(t, svc, "/admin/accounts/main/refresh", "")
	if rec.Code != 200 {
		t.Fatalf("POST refresh account = %d body=%s", rec.Code, rec.Body.String())
	}
	var one struct {
		OK      bool         `json:"ok"`
		Account *accountView `json:"account"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &one); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !one.OK || one.Account == nil || one.Account.PointsTotal == nil || *one.Account.PointsTotal != 110 {
		t.Fatalf("refresh account resp unexpected: %s", rec.Body.String())
	}
	if n := f.count("points/view/current"); n != 1 {
		t.Fatalf("upstream points calls = %d, want 1", n)
	}
	// 节流窗口内再次刷新：不再打上游
	rec = panelPost(t, svc, "/admin/accounts/main/refresh", "")
	if rec.Code != 200 {
		t.Fatalf("second refresh = %d", rec.Code)
	}
	if n := f.count("points/view/current"); n != 1 {
		t.Fatalf("throttle failed: upstream points calls = %d, want 1", n)
	}
	// 未知账号 → 404 JSON
	rec = panelPost(t, svc, "/admin/accounts/nope/refresh", "")
	if rec.Code != 404 {
		t.Fatalf("unknown account refresh = %d", rec.Code)
	}
	var nf struct {
		OK    bool `json:"ok"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &nf); err != nil {
		t.Fatalf("decode 404: %v", err)
	}
	if nf.OK || nf.Error.Code != codeNotFound {
		t.Fatalf("unknown account resp unexpected: %s", rec.Body.String())
	}
	// 绕过节流（minGap=0）能拿到新值
	f.setPoints(95, 15)
	st := svc.refreshAccountPoints(context.Background(), &svc.cfg.Accounts[0], 0)
	if !st.HasValue || st.Total != 95 || st.Used != 15 || st.Err != "" {
		t.Fatalf("forced refresh state unexpected: %+v", st)
	}
	if n := f.count("points/view/current"); n != 2 {
		t.Fatalf("upstream points calls = %d, want 2", n)
	}
}

func TestStatsAutoRefreshStaleCache(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)

	// 先同步拿一次旧值
	svc.refreshAccountPoints(context.Background(), &svc.cfg.Accounts[0], 0)
	if n := f.count("points/view/current"); n != 1 {
		t.Fatalf("initial points calls = %d, want 1", n)
	}
	// 把缓存改成 2 分钟前（过期），并改上游余额
	svc.panel.pointsMu.Lock()
	svc.panel.points["main"].FetchedAt = time.Now().Add(-2 * time.Minute)
	svc.panel.points["main"].LastAttempt = time.Now().Add(-2 * time.Minute)
	svc.panel.pointsMu.Unlock()
	f.setPoints(88, 22)

	rec := panelGet(t, svc, "/v1/stats")
	if rec.Code != 200 {
		t.Fatalf("GET /v1/stats = %d", rec.Code)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if p := svc.pointsSnapshotFor("main"); p.HasValue && p.Total == 88 && p.Used == 22 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("auto refresh did not update cache: %+v calls=%d", svc.pointsSnapshotFor("main"), f.count("points/view/current"))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPanelBalanceErrorDoesNotLeakUpstream(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	// 把上游地址指向一个关闭的端口 → 查询失败
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	svc.sk.Base = url
	rec := panelPost(t, svc, "/admin/accounts/refresh", "")
	if rec.Code != 200 {
		t.Fatalf("refresh with failing upstream = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Accounts []accountView `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Accounts) != 1 || resp.Accounts[0].PointsError == "" || resp.Accounts[0].Status != "warn" {
		t.Fatalf("expected points_error and warn status, got %+v", resp.Accounts)
	}
	if strings.Contains(rec.Body.String(), url) {
		t.Fatalf("panel leaked upstream address: %s", rec.Body.String())
	}
	mustNotLeak(t, "refresh error resp", rec.Body.String())
}
