package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetailTerminalMultiImage(t *testing.T) {
	mk := func(nodeStatus string, gens ...GenItem) *NodeDetail {
		d := &NodeDetail{}
		d.Node.GenStatus = nodeStatus
		d.Node.CompletedGenCount = len(gens)
		d.Generations = gens
		return d
	}
	done := func(id string) GenItem {
		return GenItem{ID: id, GenStatus: "GENERATING_COMPLETED", GenFileURL: "https://x/" + id + ".jpg"}
	}
	pending := func(id string) GenItem {
		return GenItem{ID: id, GenStatus: "GENERATING"}
	}

	// 实测回归：count=2，节点已完成但只有 1 张完成 —— 不能提前返回。
	d := mk("GENERATING_COMPLETED", done("a"), pending("b"))
	if detailTerminal(d, 2) {
		t.Fatal("must not be terminal when only 1 of 2 generations completed")
	}
	// 两张都完成 → 终态
	d = mk("GENERATING_COMPLETED", done("a"), done("b"))
	if !detailTerminal(d, 2) {
		t.Fatal("expected terminal when all generations completed")
	}
	// 1 成功 1 失败 → 终态（返回已完成的那张）
	d = mk("GENERATING_COMPLETED", done("a"), GenItem{ID: "b", GenStatus: "TIMEOUT"})
	if !detailTerminal(d, 2) {
		t.Fatal("expected terminal when all generations are terminal (partial failure)")
	}
	// 节点仍在生成
	d = mk("GENERATING", pending("a"), pending("b"))
	if detailTerminal(d, 2) {
		t.Fatal("must not be terminal while generations are running")
	}
	// 节点级 TIMEOUT（透明背景实测）→ 终态
	d = mk("TIMEOUT", GenItem{ID: "a", GenStatus: "TIMEOUT"})
	if !detailTerminal(d, 1) {
		t.Fatal("TIMEOUT must be terminal")
	}
	// 单张场景（旧行为）
	d = mk("GENERATING_COMPLETED", done("a"))
	if !detailTerminal(d, 1) {
		t.Fatal("single completed generation must be terminal")
	}
	// 无 generations 时退回节点级判断
	d = &NodeDetail{}
	d.Node.GenStatus = "GENERATING_COMPLETED"
	d.Node.GenFileURL = "https://x/a.jpg"
	if !detailTerminal(d, 1) {
		t.Fatal("node-level completed without generations must be terminal")
	}
}

func TestGenFailedIncludesTimeout(t *testing.T) {
	// 失败终态全集：上游前端枚举 fk 集合（GENERATING_CANCEL/FAILED/HUMAN_RISK/INSUFFICIENT_POINTS/
	// LIP_SYNC_REJECTED/RISK_DERIVATIVE/RISK_REJECTED/TIMEOUT）+ 关键字兜底。
	for _, st := range []string{
		"TIMEOUT", "timeout", "GENERATING_FAILED", "ERROR", "CANCELED", "REJECTED",
		"GENERATING_CANCEL", "HUMAN_RISK", "human_risk", "INSUFFICIENT_POINTS", "RISK_DERIVATIVE", "RISK_REJECTED", "LIP_SYNC_REJECTED",
	} {
		if !genFailed(st) {
			t.Fatalf("genFailed(%q) = false", st)
		}
	}
	// 瞬态与成功态不得判失败（否则会提前结束轮询）
	for _, st := range []string{"GENERATING", "INITIALIZATION", "ALGO_GENERATION", "GENERATING_COMPLETED", "SUCCESS", "QUEUED", "", "  "} {
		if genFailed(st) {
			t.Fatalf("genFailed(%q) = true", st)
		}
	}
}

// HUMAN_RISK / INSUFFICIENT_POINTS / RISK_DERIVATIVE 这类上游失败终态必须让 detailTerminal 立刻收口，
// 而不是拖到 generation_timeout_s 才 504。
func TestDetailTerminalFailedStatuses(t *testing.T) {
	for _, st := range []string{"HUMAN_RISK", "INSUFFICIENT_POINTS", "RISK_DERIVATIVE", "RISK_REJECTED", "TIMEOUT"} {
		d := &NodeDetail{}
		d.Node.GenStatus = st
		if !detailTerminal(d, 1) {
			t.Fatalf("node status %q must be terminal", st)
		}
		d2 := &NodeDetail{}
		d2.Node.GenStatus = "GENERATING"
		d2.Generations = []GenItem{{ID: "a", GenStatus: st}}
		if !detailTerminal(d2, 1) {
			t.Fatalf("generation status %q must be terminal", st)
		}
	}
}

func TestVideoModelLookup(t *testing.T) {
	for _, name := range []string{"seko-video-2.0", "SEKO-VIDEO-2.0", "seko-video", "SekoVideo 2.0", "Seko-2-0-r2v"} {
		m := FindVideoModel(name)
		if m == nil || m.Upstream != "Seko-2-0-r2v" {
			t.Fatalf("FindVideoModel(%q) = %+v", name, m)
		}
	}
	if FindVideoModel("gpt-video") != nil {
		t.Fatal("unexpected match for gpt-video")
	}
}

func TestVideoPricingAndResolution(t *testing.T) {
	m := FindVideoModel("seko-video-2.0")
	cases := []struct {
		res    string
		typ    int
		sec    int
		points int
		free   bool
	}{
		{"480p", 6, 5, 5, true},
		{"720p", 1, 5, 10, true},
		{"720p", 1, 10, 20, true},
		{"1080p", 2, 5, 15, false},
		{"2k", 3, 4, 16, false},
	}
	for _, c := range cases {
		r, ok := m.resolution(c.res)
		if !ok {
			t.Fatalf("resolution %q not found", c.res)
		}
		if r.Type != c.typ {
			t.Fatalf("%s: type=%d want %d", c.res, r.Type, c.typ)
		}
		if got := r.Points(c.sec); got != c.points {
			t.Fatalf("%s × %ds = %d, want %d", c.res, c.sec, got, c.points)
		}
		if (r.Membership == "FREE") != c.free {
			t.Fatalf("%s: membership=%s", c.res, r.Membership)
		}
	}
	if m.MinSeconds != 4 || m.MaxSeconds != 15 {
		t.Fatalf("duration range = %d–%d, want 4–15", m.MinSeconds, m.MaxSeconds)
	}
}

func TestParseVideoSize(t *testing.T) {
	cases := []struct {
		in   string
		id   int
		want string
	}{
		{"", 1, "16:9"},
		{"16:9", 1, "16:9"},
		{"9:16", 2, "9:16"},
		{"1280x720", 1, "16:9"},
		{"720x1280", 2, "9:16"},
		{"1024x1024", 6, "1:1"},
		{" 21:9 ", 5, "21:9"},
	}
	for _, c := range cases {
		r, err := parseVideoSize(c.in)
		if err != nil {
			t.Fatalf("parseVideoSize(%q): %v", c.in, err)
		}
		if r.ID != c.id || r.Name != c.want {
			t.Fatalf("parseVideoSize(%q) = %s(id %d), want %s(id %d)", c.in, r.Name, r.ID, c.want, c.id)
		}
	}
	if _, err := parseVideoSize("banana"); err == nil {
		t.Fatal("expected error for invalid size")
	}
}

// newTestService 构造一个不碰上游的 Service（仅用于校验类路径；sk 的 WC 为 nil 也不会被调到）。
// 任务库落在 t.TempDir() 下，不污染仓库 data/。
func newTestService(t *testing.T) *Service {
	t.Helper()
	cfg := &Config{
		APIKeys:                 []string{"k"},
		DefaultModel:            "seko-nb3",
		Accounts:                []Account{{Name: "main"}},
		PollIntervalMS:          10,
		GenerationTimeoutS:      5,
		MaxConcurrentPerAccount: 1,
		TaskStorePath:           filepath.Join(t.TempDir(), "ark_tasks.json"),
		ArtifactWaitS:           120,
	}
	svc, err := NewService(cfg, NewSeko(nil))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func doJSON(t *testing.T, svc *Service, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer k")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	svc.Routes().ServeHTTP(rec, req)
	return rec
}

func TestVideoCreateValidation(t *testing.T) {
	svc := newTestService(t)
	cases := []struct {
		name string
		body string
		code int
		want string
	}{
		{"short prompt", `{"prompt":"ab"}`, 400, "prompt is too short"},
		{"paid resolution", `{"prompt":"a cat walking","resolution":"1080p"}`, 400, "requires a paid Seko membership"},
		{"bad seconds", `{"prompt":"a cat walking","seconds":20}`, 400, "allowed: 4–15"},
		{"fractional seconds", `{"prompt":"a cat walking","seconds":4.5}`, 400, "must be an integer"},
		{"bad resolution", `{"prompt":"a cat walking","resolution":"8k"}`, 400, "unsupported resolution"},
		{"unknown model", `{"model":"gpt-video","prompt":"a cat walking"}`, 404, "not available"},
		{"reference image", `{"prompt":"a cat walking","image":"https://x/a.png"}`, 400, "not supported yet"},
		{"bad size", `{"prompt":"a cat walking","size":"banana"}`, 400, "unsupported size"},
		{"not json", `not-json`, 400, "must be a JSON object"},
	}
	for _, c := range cases {
		rec := doJSON(t, svc, http.MethodPost, "/v1/videos", c.body)
		if rec.Code != c.code {
			t.Fatalf("%s: status=%d want %d body=%s", c.name, rec.Code, c.code, rec.Body.String())
		}
		var env struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("%s: bad envelope: %v", c.name, err)
		}
		if env.Error.Code == "" || !strings.Contains(env.Error.Message, c.want) {
			t.Fatalf("%s: envelope=%+v want message containing %q", c.name, env.Error, c.want)
		}
	}
}

func TestVideoGetAndContentNotFound(t *testing.T) {
	svc := newTestService(t)
	rec := doJSON(t, svc, http.MethodGet, "/v1/videos/does-not-exist", "")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "not found") {
		t.Fatalf("GET unknown: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, svc, http.MethodGet, "/v1/videos/does-not-exist/content", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET content unknown: %d", rec.Code)
	}
}

func TestModelsListIncludesVideo(t *testing.T) {
	svc := newTestService(t)
	rec := doJSON(t, svc, http.MethodGet, "/v1/models", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("models status=%d", rec.Code)
	}
	for _, want := range []string{"seko-nb3", "seko-video-2.0"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("/v1/models missing %s: %s", want, rec.Body.String())
		}
	}
}
