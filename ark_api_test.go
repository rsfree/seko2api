package main

// ark_api_test.go — 方舟协议出口的 HTTP 层测试。
//
// 零真实调用、零积分：上游用 httptest 假 Seko（明文 JSON，无 encrypt-key 头 → 客户端不做解密；
// 提交请求体的加密用真实 wasm 走一遍，同时覆盖 WasmCrypto.Encrypt 在 POST 路径上的接线）。
//
// 覆盖：创建只回 id / 六态归一 / 产物闸门 / 凭证绑定（跨 key 404 且不发上游）/ dry-run 零副作用 /
// DELETE 规则 / 列表筛选分页 / 重启后仍可查（跨实例读同一任务库）/ 上游错误 → 方舟错误信封 /
// 回调形状 = 查询响应体 + 重试 3 次 / 后台协调器 / 过期判定 / 终态保护。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- 假 Seko 上游 ----

// fakeUpload 记录一次参考图上传（/guodong-api/resource/oss/upload）。
type fakeUpload struct {
	Filename    string
	ContentType string
	Size        int
	Data        []byte
}

type fakeSeko struct {
	t   *testing.T
	srv *httptest.Server

	mu            sync.Mutex
	calls         []string
	detailBody    string
	detailCode    int
	genVideoRes   string
	genVideoCode  int
	checkOK       bool
	pointsTotal   float64
	pointsUsed    float64
	pointsBizCode int // !=0 → /points/view/current 返回该业务错误码

	// 每日登录积分任务（/points/tasks/complete）：loginDone=今天已领；loginErrCode!=0 模拟上游拒绝。
	loginDone      bool
	loginErrCode   int
	loginCalls     int
	loginEncrypted bool // 最近一次请求是否带 encrypt-key（POST 必走 wasm 加密）

	// 积分明细（/points/view/logs）：logsBody 非空时原样返回；logsBizCode!=0 返回业务错误信封。
	logsBody    string
	logsBizCode int
	logsCalls   int

	// 参考图/生图相关假响应
	uploads      []fakeUpload
	nodeSeq      int
	genImageCode int
	genImageRes  string
	uploadCode   int
	uploadBody   string
	nodeCode     int
	nodeBody     string
}

func newFakeSeko(t *testing.T) *fakeSeko {
	t.Helper()
	f := &fakeSeko{t: t, genVideoCode: 200, detailCode: 200, checkOK: true, pointsTotal: 110, genImageCode: 200, uploadCode: 200, nodeCode: 200}
	f.genVideoRes = `{"code":200,"msg":"操作成功","data":{"nodeId":"node-1","nodeGenId":"gen-1","nodeGenIds":null}}`
	f.genImageRes = `{"code":200,"msg":"操作成功","data":{"nodeId":"node-img-1","nodeGenId":"gi-1","nodeGenIds":null}}`
	f.setDetail("GENERATING", "", 0)

	mux := http.NewServeMux()
	mux.HandleFunc("/guodong-api/guodong-point-fusion/v1/points/view/check", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		f.mu.Lock()
		ok := f.checkOK
		f.mu.Unlock()
		b, _ := json.Marshal(map[string]any{"code": 200, "msg": "操作成功", "data": ok})
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/guodong-api/guodong-point-fusion/v1/points/view/current", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		f.mu.Lock()
		total, used, bizErr := f.pointsTotal, f.pointsUsed, f.pointsBizCode
		f.mu.Unlock()
		if bizErr != 0 {
			b, _ := json.Marshal(map[string]any{"code": bizErr, "msg": "上游失败", "data": nil})
			_, _ = w.Write(b)
			return
		}
		b, _ := json.Marshal(map[string]any{"code": 200, "msg": "操作成功", "data": map[string]any{"total": total, "usedTotal": used}})
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/guodong-api/guodong-point-fusion/v1/points/view/logs", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		f.mu.Lock()
		f.logsCalls++
		body, code := f.logsBody, f.logsBizCode
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case code != 0:
			b, _ := json.Marshal(map[string]any{"code": code, "msg": "上游失败", "data": nil})
			_, _ = w.Write(b)
		case body != "":
			_, _ = w.Write([]byte(body))
		default:
			_, _ = w.Write([]byte(`{"total":2,"rows":[{"id":"log-1","changeType":"add","points":10,"sourceType":"login","reversed":0,"createTime":1797955202000,"discountDesc":"","userId":"uid"},{"id":"log-2","changeType":"deduct","points":1,"sourceType":"node2image","reversed":0,"createTime":1797944999000,"discountDesc":"","userId":"uid"}],"code":200,"msg":"查询成功"}`))
		}
	})
	mux.HandleFunc("/guodong-api/guodong-point-fusion/v1/points/tasks/complete", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		f.loginCalls++
		f.loginEncrypted = r.Header.Get("encrypt-key") != ""
		code, done := f.loginErrCode, f.loginDone
		if code == 0 && !done {
			f.loginDone = true
			f.pointsTotal += 10 // 免费会员每日登录奖励 10 分
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case code != 0:
			b, _ := json.Marshal(map[string]any{"code": code, "msg": "上游失败", "data": nil})
			_, _ = w.Write(b)
		case done:
			_, _ = w.Write([]byte(`{"code":1008000001,"msg":"任务已完成，无法重复领取","data":null}`))
		default:
			_, _ = w.Write([]byte(`{"code":200,"msg":"领取成功","data":null}`))
		}
	})
	mux.HandleFunc("/guodong-api/resource/oss/upload", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		file, hdr, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "missing file field", http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(file)
		_ = file.Close()
		f.mu.Lock()
		f.uploads = append(f.uploads, fakeUpload{Filename: hdr.Filename, ContentType: hdr.Header.Get("Content-Type"), Size: len(data), Data: data})
		n := len(f.uploads)
		code, body := f.uploadCode, f.uploadBody
		f.mu.Unlock()
		if code != 200 || body != "" {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
			return
		}
		b, _ := json.Marshal(map[string]any{"code": 200, "msg": "操作成功", "data": map[string]any{
			"path": fmt.Sprintf("STS/ref/%d-%s", n, hdr.Filename),
			"url":  "https://oss.example/" + hdr.Filename,
		}})
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/seko-api/seko-canvas/v1/canvas-node", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		f.nodeSeq++
		seq := f.nodeSeq
		code, body := f.nodeCode, f.nodeBody
		f.mu.Unlock()
		if code != 200 || body != "" {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
			return
		}
		b, _ := json.Marshal(map[string]any{"code": 200, "msg": "操作成功", "data": map[string]any{
			"nodeId": fmt.Sprintf("node-ref-%d", seq), "nodeGenId": fmt.Sprintf("gen-ref-%d", seq), "nodeGenIds": nil,
		}})
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/seko-api/seko-canvas/v1/canvas-node/gen-image", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		code, body := f.genImageCode, f.genImageRes
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/seko-api/seko-canvas/v1/canvas", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		_, _ = w.Write([]byte(`{"total":1,"rows":[{"id":"canvas-1","canvasTitle":"t"}]}`))
	})
	mux.HandleFunc("/seko-api/seko-canvas/v1/canvas-node/multi-ref-video", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		code, body := f.genVideoCode, f.genVideoRes
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/seko-api/seko-canvas/v1/canvas-node/", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		if !strings.HasSuffix(r.URL.Path, "/detail") {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		code, body := f.detailCode, f.detailBody
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSeko) record(r *http.Request) {
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.mu.Unlock()
}

// count 统计包含 substr 的调用次数。
func (f *fakeSeko) count(substr string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.Contains(c, substr) {
			n++
		}
	}
	return n
}

func (f *fakeSeko) setDetail(status, url string, dur float64) {
	f.setDetailWithPoints(status, url, dur, 0)
}

// setDetailWithPoints 同 setDetail，但 generations[].deductPoints 带上游实际扣分（usage 来源）。
func (f *fakeSeko) setDetailWithPoints(status, url string, dur, pts float64) {
	gen := map[string]any{"id": "gen-1", "nodeId": "node-1", "genStatus": status, "genFileUrl": url, "duration": dur}
	if pts > 0 {
		gen["deductPoints"] = pts
	}
	body, _ := json.Marshal(map[string]any{
		"code": 200, "msg": "操作成功",
		"data": map[string]any{
			"node": map[string]any{"id": "node-1", "nodeType": "VIDEO", "genType": "MULTI_REF_VIDEO",
				"genStatus": status, "genFileUrl": url, "genAudioFileUrl": "", "duration": dur},
			"generations": []map[string]any{gen},
		},
	})
	f.mu.Lock()
	f.detailBody = string(body)
	f.mu.Unlock()
}

func (f *fakeSeko) setDetailHTTP(code int, raw string) {
	f.mu.Lock()
	f.detailCode, f.detailBody = code, raw
	f.mu.Unlock()
}

func (f *fakeSeko) setGenVideo(code int, body string) {
	f.mu.Lock()
	f.genVideoCode, f.genVideoRes = code, body
	f.mu.Unlock()
}

// callCount 统计完全相等的调用（method + " " + path）。
func (f *fakeSeko) callCount(method, path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == method+" "+path {
			n++
		}
	}
	return n
}

func (f *fakeSeko) setGenImage(code int, body string) {
	f.mu.Lock()
	f.genImageCode, f.genImageRes = code, body
	f.mu.Unlock()
}

func (f *fakeSeko) setUploadResponse(code int, body string) {
	f.mu.Lock()
	f.uploadCode, f.uploadBody = code, body
	f.mu.Unlock()
}

func (f *fakeSeko) setNodeCreateResponse(code int, body string) {
	f.mu.Lock()
	f.nodeCode, f.nodeBody = code, body
	f.mu.Unlock()
}

func (f *fakeSeko) uploadsCopy() []fakeUpload {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeUpload(nil), f.uploads...)
}

func (f *fakeSeko) setPoints(total, used float64) {
	f.mu.Lock()
	f.pointsTotal, f.pointsUsed = total, used
	f.mu.Unlock()
}

func (f *fakeSeko) setCheckOK(ok bool) {
	f.mu.Lock()
	f.checkOK = ok
	f.mu.Unlock()
}

// setLoginDone 设置每日登录任务今天是否已领（模拟跨天：false = 新的一天还没领）。
func (f *fakeSeko) setLoginDone(done bool) {
	f.mu.Lock()
	f.loginDone = done
	f.mu.Unlock()
}

// setLoginErr 模拟登录任务接口返回业务错误码（0 = 正常）。
func (f *fakeSeko) setLoginErr(code int) {
	f.mu.Lock()
	f.loginErrCode = code
	f.mu.Unlock()
}

// loginCompleteCalls 返回 /points/tasks/complete 被调用的次数。
func (f *fakeSeko) loginCompleteCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loginCalls
}

// setPointsBizErr 让 /points/view/current 返回业务错误码（0 = 正常）；用于模拟凭据失效。
func (f *fakeSeko) setPointsBizErr(code int) {
	f.mu.Lock()
	f.pointsBizCode = code
	f.mu.Unlock()
}

// setPointsLogs 定制积分明细响应（body 原样返回；bizCode!=0 返回业务错误信封）。
func (f *fakeSeko) setPointsLogs(body string, bizCode int) {
	f.mu.Lock()
	f.logsBody, f.logsBizCode = body, bizCode
	f.mu.Unlock()
}

// pointsLogsCalls 返回 /points/view/logs 被调用次数。
func (f *fakeSeko) pointsLogsCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logsCalls
}

// ---- 测试服务装配 ----

func newArkSvcAt(t *testing.T, f *fakeSeko, storePath string) *Service {
	t.Helper()
	if storePath == "" {
		storePath = filepath.Join(t.TempDir(), "ark_tasks.json")
	}
	cfg := &Config{
		APIKeys:                 []string{"k1", "k2"},
		DefaultModel:            "seko-nb3",
		Accounts:                []Account{{Name: "main", Token: "tok", UserID: "uid", ClientID: "cid"}},
		PollIntervalMS:          10,
		GenerationTimeoutS:      5,
		MaxConcurrentPerAccount: 4,
		TaskStorePath:           storePath,
		ArtifactWaitS:           120,
	}
	cfg.applyDefaults()
	// 多数生命周期测试不关注产物转存：显式关闭（否则会去 GET 假 detail 里的外链，触网）。
	// 转存相关测试用 artifact_test.go 里自己的装配（newArtifactSvc）。
	cfg.ArtifactDir = "-"
	wc := newTestCrypto(t)
	sk := NewSeko(wc)
	sk.Base = f.srv.URL
	svc, err := NewService(cfg, sk)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func arkDo(t *testing.T, svc *Service, method, path, body, key string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	svc.Routes().ServeHTTP(rec, req)
	return rec
}

func decodeObj(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("response is not a JSON object: %v body=%s", err, rec.Body.String())
	}
	return m
}

func errEnvelope(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	m := decodeObj(t, rec)
	e, ok := m["error"].(map[string]any)
	if !ok {
		t.Fatalf("error envelope missing: %s", rec.Body.String())
	}
	return e
}

const arkTestBody = `{"model":"seko-video-2.0","content":[{"type":"text","text":"一只橘猫在雪夜木屋窗台上打哈欠，暖黄灯光"}],"resolution":"720p","ratio":"16:9","duration":5}`

var arkIDRe = regexp.MustCompile(`^cgt-[0-9]{14}-[a-z0-9]{5}$`)

func arkCreateOK(t *testing.T, svc *Service, key, extra string) string {
	t.Helper()
	body := `{"model":"seko-video-2.0","content":[{"type":"text","text":"一只橘猫在雪夜木屋窗台上打哈欠，暖黄灯光"}],"resolution":"720p","ratio":"16:9","duration":5` + extra + `}`
	rec := arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", body, key, nil)
	if rec.Code != 200 {
		t.Fatalf("create failed: %d %s", rec.Code, rec.Body.String())
	}
	id, _ := decodeObj(t, rec)["id"].(string)
	if !arkIDRe.MatchString(id) {
		t.Fatalf("bad task id %q", id)
	}
	return id
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// ---- 1. 创建 → 轮询 → 终态 → 终态不再打扰上游 ----

func TestArkCreateGetLifecycle(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArkSvcAt(t, f, "")

	rec := arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", arkTestBody, "k1", nil)
	if rec.Code != 200 {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	created := decodeObj(t, rec)
	if len(created) != 1 {
		t.Fatalf("create response must contain only id, got %v", created)
	}
	id, _ := created["id"].(string)
	if !arkIDRe.MatchString(id) {
		t.Fatalf("bad id %q", id)
	}
	if f.count("multi-ref-video") != 1 {
		t.Fatalf("expected exactly 1 upstream submit, got %d", f.count("multi-ref-video"))
	}
	if f.count("points/view/check") != 1 {
		t.Fatalf("expected points check before submit, got %d", f.count("points/view/check"))
	}

	// 运行中：无 content / 无 error 键（不是 null）
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	if rec.Code != 200 {
		t.Fatalf("get(running) status=%d %s", rec.Code, rec.Body.String())
	}
	run := decodeObj(t, rec)
	if run["id"] != id || run["status"] != "running" || run["model"] != "seko-video-2.0" {
		t.Fatalf("running object wrong: %v", run)
	}
	if _, has := run["content"]; has {
		t.Fatalf("running must not carry content key: %v", run)
	}
	if _, has := run["error"]; has {
		t.Fatalf("running must not carry error key: %v", run)
	}
	for _, absent := range []string{"duration", "resolution", "ratio", "framespersecond", "usage", "seed", "frames"} {
		if _, has := run[absent]; has {
			t.Fatalf("running must not echo %q yet: %v", absent, run)
		}
	}
	if f.count("detail") != 1 {
		t.Fatalf("get(running) should poll upstream detail exactly once, got %d", f.count("detail"))
	}

	// 成功：有 content.video_url，duration 取整（5.167 → 5，JSON 里是整数不是字符串）
	f.setDetail("GENERATING_COMPLETED", "https://cdn.example.com/v.mp4", 5.167)
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	succ := decodeObj(t, rec)
	if succ["status"] != "succeeded" {
		t.Fatalf("expected succeeded: %v", succ)
	}
	content, _ := succ["content"].(map[string]any)
	if content["video_url"] != "https://cdn.example.com/v.mp4" {
		t.Fatalf("content.video_url wrong: %v", succ["content"])
	}
	if _, hasErr := succ["error"]; hasErr {
		t.Fatalf("succeeded must not carry error key: %v", succ)
	}
	if succ["duration"] != float64(5) {
		t.Fatalf("duration should be floor(5.167)=5, got %v", succ["duration"])
	}
	if !strings.Contains(rec.Body.String(), `"duration":5`) {
		t.Fatalf("duration must be a JSON integer, body=%s", rec.Body.String())
	}
	if succ["resolution"] != "720p" || succ["ratio"] != "16:9" || succ["framespersecond"] != float64(24) {
		t.Fatalf("terminal echo wrong: %v", succ)
	}
	if succ["generate_audio"] != true || succ["draft"] != false || succ["service_tier"] != "default" || succ["output_format"] != "mp4" {
		t.Fatalf("param echo wrong: %v", succ)
	}
	if _, has := succ["usage"]; has {
		t.Fatalf("usage must not be fabricated: %v", succ)
	}
	if _, has := succ["seed"]; has {
		t.Fatalf("seed must not be fabricated: %v", succ)
	}
	if f.count("detail") != 2 {
		t.Fatalf("expected detail calls=2 after second poll, got %d", f.count("detail"))
	}

	// 终态再查：直接回记录，不再打扰上游
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	if decodeObj(t, rec)["status"] != "succeeded" {
		t.Fatalf("terminal GET regressed: %s", rec.Body.String())
	}
	if f.count("detail") != 2 {
		t.Fatalf("terminal task must not be re-polled upstream, detail calls=%d", f.count("detail"))
	}
	// updated_at 是 unix 秒：同秒内迁移可以相等，但不得倒退；状态历史记录两次迁移
	again := decodeObj(t, rec)
	if again["updated_at"].(float64) < again["created_at"].(float64) {
		t.Fatalf("updated_at must not precede created_at")
	}
	if run["updated_at"] != run["created_at"] {
		t.Fatalf("initial updated_at should equal created_at: %v vs %v", run["updated_at"], run["created_at"])
	}
	if tsk, _ := svc.ark.Get(id); tsk == nil || len(tsk.StatusHistory) != 2 || tsk.StatusHistory[0].Status != arkStatusRunning || tsk.StatusHistory[1].Status != arkStatusSucceeded {
		t.Fatalf("status history wrong: %+v", tsk.StatusHistory)
	}
}

// ---- 2. 凭证绑定：换一把钥匙查任务 → 本地 404，且一个上游请求都不发 ----

func TestArkCredentialBinding(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArkSvcAt(t, f, "")
	id := arkCreateOK(t, svc, "k1", "")

	before := len(f.calls)
	rec := arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k2", nil)
	if rec.Code != 404 {
		t.Fatalf("cross-key GET must be 404, got %d %s", rec.Code, rec.Body.String())
	}
	e := errEnvelope(t, rec)
	if e["code"] != "InvalidEndpoint.NotFound" || e["type"] != "NotFound" {
		t.Fatalf("cross-key error envelope wrong: %v", e)
	}
	if len(f.calls) != before {
		t.Fatalf("cross-key GET must not reach upstream; calls delta=%d", len(f.calls)-before)
	}
	if strings.Contains(rec.Body.String(), "node-1") || strings.Contains(rec.Body.String(), "multi-ref-video") {
		t.Fatalf("error envelope leaks upstream internals: %s", rec.Body.String())
	}
	// DELETE 跨钥匙同样 404
	rec = arkDo(t, svc, http.MethodDelete, "/api/v3/contents/generations/tasks/"+id, "", "k2", nil)
	if rec.Code != 404 {
		t.Fatalf("cross-key DELETE must be 404, got %d", rec.Code)
	}
	// 原钥匙正常
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	if rec.Code != 200 {
		t.Fatalf("owner GET failed: %d %s", rec.Code, rec.Body.String())
	}
	// 不存在的任务
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/cgt-20260101000000-zzzzz", "", "k1", nil)
	if rec.Code != 404 || errEnvelope(t, rec)["code"] != "InvalidEndpoint.NotFound" {
		t.Fatalf("unknown task: %d %s", rec.Code, rec.Body.String())
	}
}

// ---- 3. dry-run：完整翻译、零上游调用、零任务落库 ----

func TestArkDryRunNoSideEffects(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArkSvcAt(t, f, "")

	body := `{"model":"seko-video-2.0","content":[{"type":"text","text":"小猫打哈欠 --rs 480p --rt 9:16 --dur 6"}],"callback_url":"https://example.com/hook"}`
	rec := arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", body, "k1", map[string]string{"X-Avm-Dry-Run": "1"})
	if rec.Code != 200 {
		t.Fatalf("dry-run status=%d %s", rec.Code, rec.Body.String())
	}
	plan := decodeObj(t, rec)
	if plan["dry_run"] != true || plan["billed"] != false {
		t.Fatalf("dry-run flags wrong: %v", plan)
	}
	if len(f.calls) != 0 {
		t.Fatalf("dry-run must not call upstream at all, got calls %v", f.calls)
	}
	if svc.ark.Count() != 0 {
		t.Fatalf("dry-run must not create a task record")
	}
	canon, _ := plan["canonical"].(map[string]any)
	if canon["prompt"] != "小猫打哈欠" || canon["resolution"] != "480p" || canon["ratio"] != "9:16" || canon["duration"] != float64(6) {
		t.Fatalf("canonical plan wrong: %v", canon)
	}
	up, _ := plan["upstream"].(map[string]any)
	payload, _ := up["payload"].(map[string]any)
	if payload["resolutionType"] != float64(6) || payload["visionRatioId"] != float64(2) || payload["selectedVideoDuration"] != float64(6) {
		t.Fatalf("upstream payload wrong: %v", payload)
	}
	if payload["videoModel"] != "Seko-2-0-r2v" || payload["videoPrompt"] != "小猫打哈欠" || payload["processedPrompt"] != "小猫打哈欠" {
		t.Fatalf("upstream payload prompt/model wrong: %v", payload)
	}
	if plan["estimated_points"] != float64(6) { // 480p = 1 分/秒 × 6s
		t.Fatalf("estimated_points = %v, want 6", plan["estimated_points"])
	}
	if _, ok := plan["upstream"].(map[string]any)["method"]; !ok {
		t.Fatalf("dry-run should describe upstream call: %v", up)
	}

	// X-Dry-Run 别名也认
	rec = arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", arkTestBody, "k1", map[string]string{"X-Dry-Run": "1"})
	if rec.Code != 200 || len(f.calls) != 0 || svc.ark.Count() != 0 {
		t.Fatalf("X-Dry-Run alias failed: code=%d calls=%d count=%d", rec.Code, len(f.calls), svc.ark.Count())
	}

	// dry-run 仍然要校验：不合法参数照样 400（且零调用）
	rec = arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", `{"model":"seko-video-2.0","content":[{"type":"text","text":"a cat"}],"resolution":"4k"}`, "k1", map[string]string{"X-Avm-Dry-Run": "1"})
	if rec.Code != 400 || errEnvelope(t, rec)["code"] != "InvalidParameter.UnsupportedParameter" {
		t.Fatalf("dry-run must still validate: %d %s", rec.Code, rec.Body.String())
	}
}

// ---- 4. DELETE 规则 ----

func TestArkDeleteRules(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArkSvcAt(t, f, "")
	id := arkCreateOK(t, svc, "k1", "")

	// running：不支持 DELETE（上游无取消端点，不能假装取消）
	rec := arkDo(t, svc, http.MethodDelete, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	if rec.Code != 400 {
		t.Fatalf("DELETE running must be 400, got %d %s", rec.Code, rec.Body.String())
	}
	e := errEnvelope(t, rec)
	if e["code"] != "InvalidParameter" || e["param"] != "id" {
		t.Fatalf("DELETE running envelope wrong: %v", e)
	}
	if _, ok := svc.ark.Get(id); !ok {
		t.Fatalf("record must remain after refused DELETE")
	}

	// 进入终态后可删
	f.setDetail("GENERATING_COMPLETED", "https://cdn.example.com/v.mp4", 5)
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	if decodeObj(t, rec)["status"] != "succeeded" {
		t.Fatalf("expected succeeded before delete: %s", rec.Body.String())
	}
	rec = arkDo(t, svc, http.MethodDelete, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != "{}" {
		t.Fatalf("DELETE terminal must return 200 {}: %d %s", rec.Code, rec.Body.String())
	}
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	if rec.Code != 404 {
		t.Fatalf("deleted task must be gone: %d", rec.Code)
	}
}

// ---- 5. 列表：凭证隔离 + 筛选 + 分页 ----

func TestArkListFiltersAndPaging(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArkSvcAt(t, f, "")
	fp1 := svc.ark.Fingerprint("k1")
	mk := func(id, status string, created int64, fp string) {
		_ = svc.ark.Put(&ArkTask{ID: id, KeyFingerprint: fp, Model: "seko-video-2.0", Status: status, CreatedAt: created, UpdatedAt: created,
			ServiceTier: "default", OutputFormat: "mp4", ExecutionExpiresAfter: 172800, Resolution: "720p", Ratio: "16:9", Duration: 5})
	}
	mk("cgt-20261222080001-aaaaa", arkStatusRunning, 100, fp1)
	mk("cgt-20261222080002-bbbbb", arkStatusSucceeded, 200, fp1)
	mk("cgt-20261222080003-ccccc", arkStatusSucceeded, 300, fp1)
	mk("cgt-20261222080004-ddddd", arkStatusSucceeded, 400, svc.ark.Fingerprint("k2"))

	list := func(query, key string) *httptest.ResponseRecorder {
		return arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks"+query, "", key, nil)
	}
	rec := list("", "k1")
	m := decodeObj(t, rec)
	if m["total"] != float64(3) {
		t.Fatalf("total for k1 = %v, want 3", m["total"])
	}
	items := m["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("items len = %d", len(items))
	}
	first := items[0].(map[string]any)
	if first["id"] != "cgt-20261222080003-ccccc" {
		t.Fatalf("items must be newest first, got %v", first["id"])
	}
	// 列表项与查询同一形状（succeeded 项带 content）
	if c, ok := first["content"].(map[string]any); !ok {
		t.Fatalf("succeeded list item missing content: %v", first)
	} else {
		_ = c
	}

	if got := decodeObj(t, list("?filter.status=succeeded", "k1")); got["total"] != float64(2) {
		t.Fatalf("filter.status total = %v, want 2", got["total"])
	}
	if got := decodeObj(t, list("?filter.model=seko-video-2.0", "k1")); got["total"] != float64(3) {
		t.Fatalf("filter.model total = %v, want 3", got["total"])
	}
	if got := decodeObj(t, list("?filter.model=gpt-other", "k1")); got["total"] != float64(0) {
		t.Fatalf("filter.model mismatch total = %v, want 0", got["total"])
	}
	if got := decodeObj(t, list("?filter.task_ids=cgt-20261222080001-aaaaa&filter.task_ids=cgt-20261222080003-ccccc", "k1")); got["total"] != float64(2) {
		t.Fatalf("repeated filter.task_ids total = %v, want 2", got["total"])
	}
	// 分页：page_size=1&page_num=2 → 第 2 条
	p2 := decodeObj(t, list("?page_size=1&page_num=2", "k1"))
	if p2["total"] != float64(3) || len(p2["items"].([]any)) != 1 || p2["items"].([]any)[0].(map[string]any)["id"] != "cgt-20261222080002-bbbbb" {
		t.Fatalf("paging wrong: %v", p2)
	}
	// 越界页 → 空 items，但 total 仍是总数
	p9 := decodeObj(t, list("?page_size=10&page_num=9", "k1"))
	if p9["total"] != float64(3) || len(p9["items"].([]any)) != 0 {
		t.Fatalf("out-of-range page wrong: %v", p9)
	}
	// 凭证隔离：k2 只看到自己的 1 条
	if got := decodeObj(t, list("", "k2")); got["total"] != float64(1) {
		t.Fatalf("k2 should only see own task: %v", got["total"])
	}
	// 参数校验
	if rec := list("?filter.status=bogus", "k1"); rec.Code != 400 || errEnvelope(t, rec)["param"] != "filter.status" {
		t.Fatalf("bad filter.status: %d %s", rec.Code, rec.Body.String())
	}
	if rec := list("?page_num=0", "k1"); rec.Code != 400 || errEnvelope(t, rec)["param"] != "page_num" {
		t.Fatalf("bad page_num: %d %s", rec.Code, rec.Body.String())
	}
	if rec := list("?page_size=9999", "k1"); rec.Code != 400 || errEnvelope(t, rec)["param"] != "page_size" {
		t.Fatalf("bad page_size: %d %s", rec.Code, rec.Body.String())
	}
}

// ---- 6. 进程重启（新 Service / 新 store 读同一文件）后仍可查 ----

func TestArkRestartPersistence(t *testing.T) {
	f := newFakeSeko(t)
	storePath := filepath.Join(t.TempDir(), "ark_tasks.json")
	svc1 := newArkSvcAt(t, f, storePath)

	// 任务 A：跑到 succeeded
	idA := arkCreateOK(t, svc1, "k1", "")
	f.setDetail("GENERATING_COMPLETED", "https://cdn.example.com/a.mp4", 5.167)
	rec := arkDo(t, svc1, http.MethodGet, "/api/v3/contents/generations/tasks/"+idA, "", "k1", nil)
	if decodeObj(t, rec)["status"] != "succeeded" {
		t.Fatalf("A not succeeded: %s", rec.Body.String())
	}
	// 任务 B：仍是 running（模拟重启时在途）
	f.setDetail("GENERATING", "", 0)
	idB := arkCreateOK(t, svc1, "k1", "")
	rec = arkDo(t, svc1, http.MethodGet, "/api/v3/contents/generations/tasks/"+idB, "", "k1", nil)
	if decodeObj(t, rec)["status"] != "running" {
		t.Fatalf("B not running: %s", rec.Body.String())
	}

	detailBefore := f.count("detail")

	// 「重启」：新的 Service 实例（新 arkStore）读同一个文件
	svc2 := newArkSvcAt(t, f, storePath)
	if svc2.ark.Fingerprint("k1") != svc1.ark.Fingerprint("k1") {
		t.Fatalf("fingerprint must survive restart")
	}
	// A：终态直接可取，且不打扰上游
	rec = arkDo(t, svc2, http.MethodGet, "/api/v3/contents/generations/tasks/"+idA, "", "k1", nil)
	if rec.Code != 200 || decodeObj(t, rec)["status"] != "succeeded" {
		t.Fatalf("after restart A unreadable: %d %s", rec.Code, rec.Body.String())
	}
	if f.count("detail") != detailBefore {
		t.Fatalf("terminal task after restart must not call upstream (detail +%d)", f.count("detail")-detailBefore)
	}
	// B：非终态仍能回查上游并推进到 succeeded
	f.setDetail("GENERATING_COMPLETED", "https://cdn.example.com/b.mp4", 4.2)
	rec = arkDo(t, svc2, http.MethodGet, "/api/v3/contents/generations/tasks/"+idB, "", "k1", nil)
	if rec.Code != 200 || decodeObj(t, rec)["status"] != "succeeded" {
		t.Fatalf("after restart B not advanced: %d %s", rec.Code, rec.Body.String())
	}
	if f.count("detail") != detailBefore+1 {
		t.Fatalf("running task after restart should poll exactly once, got +%d", f.count("detail")-detailBefore)
	}
	// 原实例也能看到 B 的新状态（磁盘是唯一真相；读走内存副本 + 新写入）
	if rec = arkDo(t, svc1, http.MethodGet, "/api/v3/contents/generations/tasks/"+idB, "", "k1", nil); decodeObj(t, rec)["status"] != "succeeded" {
		t.Fatalf("svc1 should see persisted terminal status via disk: %s", rec.Body.String())
	}
}

// ---- 7. 上游错误 → 方舟错误信封（HTTP 200 里的失败也算失败）+ 观测期失败不污染状态 ----

func TestArkUpstreamErrorsMapping(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArkSvcAt(t, f, "")

	cases := []struct {
		name   string
		code   int
		body   string
		status int
		ecode  string
	}{
		{"http 400", 400, `{"code":400,"msg":"bad"}`, 400, "InvalidParameter"},
		{"http 500", 500, `oops`, 500, "InternalServiceError"},
		{"200 body 403 auth", 200, `{"code":403,"msg":"没有权限"}`, 502, "upstream_authentication_failed"},
		{"200 body 401 auth", 200, `{"code":401,"msg":"unauth"}`, 502, "upstream_authentication_failed"},
		{"200 body 429 rate", 200, `{"code":429,"msg":"slow down"}`, 429, "RateLimitExceeded.EndpointRPMExceeded"},
		{"200 body 400 biz", 200, `{"code":400,"msg":"bad param"}`, 400, "InvalidParameter"},
		{"200 body 500 biz", 200, `{"code":500,"msg":"boom"}`, 500, "InternalServiceError"},
	}
	for _, c := range cases {
		f.setGenVideo(c.code, c.body)
		rec := arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", arkTestBody, "k1", nil)
		if rec.Code != c.status {
			t.Fatalf("%s: status=%d want %d body=%s", c.name, rec.Code, c.status, rec.Body.String())
		}
		e := errEnvelope(t, rec)
		if e["code"] != c.ecode {
			t.Fatalf("%s: code=%v want %s", c.name, e["code"], c.ecode)
		}
		if svc.ark.Count() != 0 {
			t.Fatalf("%s: failed submit must not create task", c.name)
		}
	}
	// 上游原始 msg 不应原样出现在对外信封里
	f.setGenVideo(200, `{"code":403,"msg":"INTERNAL-SECRET-UPSTREAM-TEXT"}`)
	rec := arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", arkTestBody, "k1", nil)
	if strings.Contains(rec.Body.String(), "INTERNAL-SECRET-UPSTREAM-TEXT") {
		t.Fatalf("upstream raw message leaked: %s", rec.Body.String())
	}

	// 积分不足：429 QuotaExceeded + Retry-After，且不提交
	f.setGenVideo(200, `{"code":200,"msg":"操作成功","data":{"nodeId":"node-1","nodeGenId":"gen-1"}}`)
	f.setCheckOK(false)
	before := f.count("multi-ref-video")
	rec = arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", arkTestBody, "k1", nil)
	if rec.Code != 429 || errEnvelope(t, rec)["code"] != "QuotaExceeded" || rec.Header().Get("Retry-After") != "60" {
		t.Fatalf("insufficient points: %d %s hdr=%v", rec.Code, rec.Body.String(), rec.Header())
	}
	if f.count("multi-ref-video") != before {
		t.Fatalf("must not submit when points check fails")
	}
	f.setCheckOK(true)

	// 观测期失败：GET detail 5xx → 500 信封；恢复后同一任务仍能正常推进（状态没被污染）
	id := arkCreateOK(t, svc, "k1", "")
	f.setDetailHTTP(500, `upstream exploded`)
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	if rec.Code != 500 || errEnvelope(t, rec)["code"] != "InternalServiceError" {
		t.Fatalf("poll failure must be 500 envelope: %d %s", rec.Code, rec.Body.String())
	}
	if tsk, _ := svc.ark.Get(id); tsk == nil || tsk.Status != arkStatusRunning {
		t.Fatalf("poll failure must not alter task status: %+v", tsk)
	}
	f.setDetailHTTP(200, "")
	f.setDetail("GENERATING_COMPLETED", "https://cdn.example.com/ok.mp4", 5)
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	if rec.Code != 200 || decodeObj(t, rec)["status"] != "succeeded" {
		t.Fatalf("task should recover after transient poll failure: %d %s", rec.Code, rec.Body.String())
	}
}

// ---- 8. 产物闸门 / 终态保护（applyArkObservation 单元级，用合成时间） ----

func TestArkArtifactGateAndTerminalGuard(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArkSvcAt(t, f, "")
	put := func(id string) {
		_ = svc.ark.Put(&ArkTask{ID: id, KeyFingerprint: svc.ark.Fingerprint("k1"), Model: "seko-video-2.0", Status: arkStatusRunning, CreatedAt: 900, UpdatedAt: 900})
	}

	// ① 报成功但无产物：不判 succeeded；记下起点；超过 artifact_wait（120s）才判 failed + ArtifactMissing
	put("t-artifact")
	obs := arkObservation{Status: arkObsArtifactPending}
	if cur, changed := svc.applyArkObservation("t-artifact", obs, 1000); changed || cur.Status != arkStatusRunning {
		t.Fatalf("artifact pending must not change status: %+v changed=%v", cur, changed)
	}
	if tsk, _ := svc.ark.Get("t-artifact"); tsk.ArtifactPendingSince != 1000 || tsk.Status != arkStatusRunning {
		t.Fatalf("artifact pending start not persisted: %+v", tsk)
	}
	if _, changed := svc.applyArkObservation("t-artifact", obs, 1100); changed {
		t.Fatalf("within artifact_wait must stay running")
	}
	cur, changed := svc.applyArkObservation("t-artifact", obs, 1201)
	if !changed || cur.Status != arkStatusFailed || cur.Error == nil || cur.Error.Code != "ArtifactMissing" {
		t.Fatalf("after artifact_wait must fail with ArtifactMissing: %+v", cur)
	}

	// ② 成功终态之后：迟到的 failed / running 观测一律忽略（终态不可被覆盖）
	put("t-guard")
	cur, changed = svc.applyArkObservation("t-guard", arkObservation{Status: arkStatusSucceeded, VideoURL: "https://cdn/v.mp4", Duration: 5}, 1000)
	if !changed || cur.Status != arkStatusSucceeded {
		t.Fatalf("succeed failed: %+v", cur)
	}
	cur, changed = svc.applyArkObservation("t-guard", arkObservation{Status: arkStatusFailed, Err: &arkTaskError{Code: "InternalServiceError", Message: "late"}}, 1002)
	if changed || cur.Status != arkStatusSucceeded || cur.Error != nil {
		t.Fatalf("terminal must not be overwritten by late failure: %+v", cur)
	}
	cur, changed = svc.applyArkObservation("t-guard", arkObservation{Status: arkStatusRunning}, 1003)
	if changed || cur.Status != arkStatusSucceeded {
		t.Fatalf("terminal must not regress to running: %+v", cur)
	}

	// ③ 未知观测（running）不改状态、不改 updated_at
	put("t-run")
	cur, changed = svc.applyArkObservation("t-run", arkObservation{Status: arkStatusRunning}, 2000)
	if changed || cur.Status != arkStatusRunning || cur.UpdatedAt != 900 {
		t.Fatalf("running observation must be a no-op: %+v", cur)
	}
}

// ---- 9. 过期（本地判定 expired）与未知状态词收敛 ----

func TestArkExpiredAndUnknownStatus(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArkSvcAt(t, f, "")
	fp := svc.ark.Fingerprint("k1")
	now := time.Now().Unix()

	// 已过期（created_at 在 3601 秒前，execution_expires_after=3600）
	_ = svc.ark.Put(&ArkTask{ID: "cgt-20260101000000-expir", KeyFingerprint: fp, Model: "seko-video-2.0", Status: arkStatusRunning,
		CreatedAt: now - 3601, UpdatedAt: now - 3601, ExecutionExpiresAfter: 3600, Resolution: "720p", Ratio: "16:9", Duration: 5, ServiceTier: "default", OutputFormat: "mp4"})
	detailBefore := f.count("detail")
	rec := arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/cgt-20260101000000-expir", "", "k1", nil)
	if rec.Code != 200 {
		t.Fatalf("expired GET status=%d %s", rec.Code, rec.Body.String())
	}
	m := decodeObj(t, rec)
	if m["status"] != "expired" {
		t.Fatalf("expected expired: %v", m)
	}
	e, _ := m["error"].(map[string]any)
	if e["code"] != "RequestTimeout" {
		t.Fatalf("expired error code wrong: %v", m["error"])
	}
	if _, has := m["content"]; has {
		t.Fatalf("expired must not carry content: %v", m)
	}
	if f.count("detail") != detailBefore {
		t.Fatalf("expired task must not call upstream")
	}
	// 过期是终态：再查仍 expired 且不调上游
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/cgt-20260101000000-expir", "", "k1", nil)
	if decodeObj(t, rec)["status"] != "expired" || f.count("detail") != detailBefore {
		t.Fatalf("expired must be sticky terminal")
	}

	// 未知状态词（上游返回 "WEIRD_STATE"）→ 收敛为 running
	f.setDetail("WEIRD_STATE", "", 0)
	id := arkCreateOK(t, svc, "k1", "")
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	if decodeObj(t, rec)["status"] != "running" {
		t.Fatalf("unknown upstream status must coerce to running: %s", rec.Body.String())
	}

	// 上游报成功但无产物（HTTP 路径）→ running 而非 succeeded
	f.setDetail("GENERATING_COMPLETED", "", 0)
	rec = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	m = decodeObj(t, rec)
	if m["status"] != "running" {
		t.Fatalf("completed-without-artifact must stay running: %v", m)
	}
	if _, has := m["content"]; has {
		t.Fatalf("no content key without artifact: %v", m)
	}
	if tsk, _ := svc.ark.Get(id); tsk.ArtifactPendingSince == 0 {
		t.Fatalf("artifact pending start not recorded")
	}
}

// ---- 10. 回调：形状 = 查询响应体、同一状态只推一次、失败重试 3 次、cancelled 不推、协调器推进 ----

type cbSink struct {
	mu      sync.Mutex
	bodies  [][]byte
	plan    []int // 第 n 次返回的 HTTP 码；用完后一直用最后一个
	srv     *httptest.Server
	lastHit time.Time
}

func newCbSink(t *testing.T, plan ...int) *cbSink {
	t.Helper()
	c := &cbSink{plan: plan}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.bodies = append(c.bodies, b)
		c.lastHit = time.Now()
		idx := len(c.bodies) - 1
		code := 200
		if len(c.plan) > 0 {
			if idx < len(c.plan) {
				code = c.plan[idx]
			} else {
				code = c.plan[len(c.plan)-1]
			}
		}
		c.mu.Unlock()
		w.WriteHeader(code)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *cbSink) hits() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.bodies)
}

func (c *cbSink) body(i int) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bodies[i]
}

func TestArkCallbackShapeRetryAndDedup(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArkSvcAt(t, f, "")
	svc.arkHTTP = &http.Client{Timeout: 5 * time.Second} // 测试里放开 SSRF 守卫，打本地 httptest 回调接收器

	sink := newCbSink(t) // 永远 200
	id := arkCreateOK(t, svc, "k1", `,"callback_url":"`+sink.srv.URL+`"`)
	if f.count("multi-ref-video") != 1 {
		t.Fatalf("create should submit once")
	}

	f.setDetail("GENERATING_COMPLETED", "https://cdn.example.com/cb.mp4", 5.167)
	rec := arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	getBody := rec.Body.Bytes()

	// 回调体与查询响应体同构（同一个序列化函数）
	if !waitUntil(t, 3*time.Second, func() bool { return sink.hits() >= 1 }) {
		t.Fatalf("callback not delivered")
	}
	var want, got map[string]any
	_ = json.Unmarshal(getBody, &want)
	_ = json.Unmarshal(sink.body(0), &got)
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("callback body != query response body\nwant=%v\ngot=%v", want, got)
	}
	if got["status"] != "succeeded" {
		t.Fatalf("callback should carry terminal status: %v", got)
	}
	// 同一状态只推一次：再查一次不会再推
	_ = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	time.Sleep(150 * time.Millisecond)
	if sink.hits() != 1 {
		t.Fatalf("same status pushed %d times, want 1", sink.hits())
	}
	if !waitUntil(t, 2*time.Second, func() bool {
		tsk, _ := svc.ark.Get(id)
		return tsk != nil && tsk.CallbackStatus == "delivered" && tsk.CallbackAttempts == 1
	}) {
		t.Fatalf("callback bookkeeping not recorded: %+v", func() *ArkTask { x, _ := svc.ark.Get(id); return x }())
	}

	// 重试：前两次 500，第三次 200 → 共 3 次、delivered、attempts=3
	flaky := newCbSink(t, 500, 500, 200)
	f.setDetail("GENERATING", "", 0)
	id2 := arkCreateOK(t, svc, "k1", `,"callback_url":"`+flaky.srv.URL+`"`)
	f.setDetail("GENERATING_COMPLETED", "https://cdn.example.com/cb2.mp4", 5)
	_ = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id2, "", "k1", nil)
	if !waitUntil(t, 3*time.Second, func() bool { return flaky.hits() == 3 }) {
		t.Fatalf("flaky callback hits=%d, want 3", flaky.hits())
	}
	if !waitUntil(t, 2*time.Second, func() bool {
		tsk, _ := svc.ark.Get(id2)
		return tsk != nil && tsk.CallbackStatus == "delivered" && tsk.CallbackAttempts == 3
	}) {
		t.Fatalf("flaky callback bookkeeping wrong")
	}

	// 一直失败：3 次后放弃，记 failed
	dead := newCbSink(t, 500)
	f.setDetail("GENERATING", "", 0)
	id3 := arkCreateOK(t, svc, "k1", `,"callback_url":"`+dead.srv.URL+`"`)
	f.setDetail("GENERATING_COMPLETED", "https://cdn.example.com/cb3.mp4", 5)
	_ = arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id3, "", "k1", nil)
	if !waitUntil(t, 3*time.Second, func() bool { return dead.hits() == 3 }) {
		t.Fatalf("failing callback hits=%d, want 3", dead.hits())
	}
	if !waitUntil(t, 2*time.Second, func() bool {
		tsk, _ := svc.ark.Get(id3)
		return tsk != nil && tsk.CallbackStatus == "failed" && tsk.CallbackAttempts == 3
	}) {
		t.Fatalf("failing callback bookkeeping wrong")
	}
}

func TestArkWorkerAdvancesCallbackTasksWithoutGet(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArkSvcAt(t, f, "")
	svc.arkHTTP = &http.Client{Timeout: 5 * time.Second}
	sink := newCbSink(t)
	id := arkCreateOK(t, svc, "k1", `,"callback_url":"`+sink.srv.URL+`"`)

	// 上游还在跑：协调器一轮 → 无回调、状态仍 running
	svc.arkWorkerTick(context.Background())
	if sink.hits() != 0 {
		t.Fatalf("no callback expected while still running")
	}
	// 上游完成：没人 GET，协调器自己把任务推进到 succeeded 并推送
	f.setDetail("GENERATING_COMPLETED", "https://cdn.example.com/w.mp4", 5)
	svc.arkWorkerTick(context.Background())
	if sink.hits() != 1 {
		t.Fatalf("worker should push callback on transition, hits=%d", sink.hits())
	}
	tsk, _ := svc.ark.Get(id)
	if tsk.Status != arkStatusSucceeded || tsk.CallbackPushedStatus != arkStatusSucceeded {
		t.Fatalf("worker did not advance task: %+v", tsk)
	}
	var body map[string]any
	_ = json.Unmarshal(sink.body(0), &body)
	if body["status"] != "succeeded" || body["content"].(map[string]any)["video_url"] != "https://cdn.example.com/w.mp4" {
		t.Fatalf("worker callback body wrong: %v", body)
	}
	// 再来一轮不会重复推
	svc.arkWorkerTick(context.Background())
	if sink.hits() != 1 {
		t.Fatalf("worker pushed duplicate callback")
	}
}

// ---- 11. 鉴权信封 & SSRF 守卫 ----

func TestArkAuthEnvelopeAndSSRFGuard(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArkSvcAt(t, f, "")

	rec := arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", arkTestBody, "", nil)
	if rec.Code != 401 {
		t.Fatalf("no key: status=%d", rec.Code)
	}
	e := errEnvelope(t, rec)
	if e["code"] != "AuthenticationError" || e["type"] != "Unauthorized" {
		t.Fatalf("auth envelope wrong: %v", e)
	}
	rec = arkDo(t, svc, http.MethodPost, "/api/v3/contents/generations/tasks", arkTestBody, "wrong-key", nil)
	if rec.Code != 401 {
		t.Fatalf("wrong key: status=%d", rec.Code)
	}
	// 401 不泄露任何上游信息、也没发上游请求
	if len(f.calls) != 0 {
		t.Fatalf("unauthorized request must not reach upstream: %v", f.calls)
	}

	// SSRF 守卫：回调出站只允许公网地址
	if arkIsPublicIP(net.ParseIP("127.0.0.1")) || arkIsPublicIP(net.ParseIP("10.0.0.1")) || arkIsPublicIP(net.ParseIP("192.168.1.1")) || arkIsPublicIP(net.ParseIP("169.254.169.254")) || arkIsPublicIP(net.ParseIP("::1")) || arkIsPublicIP(net.ParseIP("100.64.0.1")) {
		t.Fatalf("private/loopback addresses must be rejected by SSRF guard")
	}
	if !arkIsPublicIP(net.ParseIP("8.8.8.8")) || !arkIsPublicIP(net.ParseIP("203.0.113.5")) {
		t.Fatalf("public addresses must pass")
	}
	if _, err := arkGuardedDialContext(context.Background(), "tcp", "127.0.0.1:80"); err == nil {
		t.Fatalf("guarded dialer must refuse loopback")
	}
}
