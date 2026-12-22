package main

// artifact_test.go — 产物转存（v0.4）+ usage 计量（deductPoints）的零计费测试。
//
// 假上游：fakeSeko（明文 JSON）+ 本地 mp4 服务（可控模式：正常 / HTTP 500 / HTML 错误页 / 空体 / 超限）。
// 不触外网、不扣积分。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// mp4Stub 是最小 ISO-BMFF 头（offset 4 = "ftyp"）+ 可校验的负载字节。
var mp4Stub = append([]byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0}, []byte("seko2api-artifact-test-payload")...)

const (
	mp4ModeOK = iota
	mp4Mode500
	mp4ModeHTML
	mp4ModeEmpty
	mp4ModeBig
)

// newMP4Server 起一个假产物服务；mode 可在测试中途切换。
func newMP4Server(t *testing.T) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var mode atomic.Int32
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/v.mp4" {
			http.NotFound(w, r)
			return
		}
		switch mode.Load() {
		case mp4Mode500:
			http.Error(w, "upstream boom", http.StatusInternalServerError)
		case mp4ModeHTML:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><body>error page, not a video</body></html>"))
		case mp4ModeEmpty:
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(nil)
		case mp4ModeBig:
			w.Header().Set("Content-Type", "video/mp4")
			big := make([]byte, 1<<20+64)
			copy(big, mp4Stub)
			_, _ = w.Write(big)
		default:
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(mp4Stub)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &mode, &hits
}

// newArtifactSvc 装配一个开启产物转存的服务（任务库存 t.TempDir()，artifact_base_url 固定 https://seko.example）。
func newArtifactSvc(t *testing.T, f *fakeSeko) *Service {
	t.Helper()
	storePath := filepath.Join(t.TempDir(), "ark_tasks.json")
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
	cfg.ArtifactDir = filepath.Join(t.TempDir(), "artifacts")
	cfg.ArtifactBaseURL = "https://seko.example"
	cfg.ArtifactFetchTimeoutS = 5
	cfg.ArtifactMaxMB = 1
	wc := newTestCrypto(t)
	sk := NewSeko(wc)
	sk.Base = f.srv.URL
	svc, err := NewService(cfg, sk)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

var archivedURLRe = regexp.MustCompile(`^https://seko\.example/files/(cgt-[0-9]{14}-[a-z0-9]{5})/([0-9a-f]{32})/video\.mp4$`)

func TestArtifactRehostLifecycle(t *testing.T) {
	f := newFakeSeko(t)
	mp4srv, mode, hits := newMP4Server(t)
	svc := newArtifactSvc(t, f)
	_ = mode

	id := arkCreateOK(t, svc, "k1", "")
	f.setDetailWithPoints("GENERATING_COMPLETED", mp4srv.URL+"/v.mp4", 5.167, 10)

	rec := arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	if rec.Code != 200 {
		t.Fatalf("get status=%d body=%s", rec.Code, rec.Body.String())
	}
	obj := decodeObj(t, rec)
	if obj["status"] != "succeeded" {
		t.Fatalf("expected succeeded: %v", obj)
	}
	content, _ := obj["content"].(map[string]any)
	videoURL, _ := content["video_url"].(string)
	m := archivedURLRe.FindStringSubmatch(videoURL)
	if m == nil || m[1] != id {
		t.Fatalf("content.video_url should be the signed local URL, got %q", videoURL)
	}
	if strings.Contains(videoURL, mp4srv.URL) || strings.Contains(videoURL, "127.0.0.1") {
		t.Fatalf("archived URL must not leak upstream host: %q", videoURL)
	}
	// usage.points 来自上游 generations[].deductPoints
	if u, ok := obj["usage"].(map[string]any); !ok || u["points"] != float64(10) {
		t.Fatalf("usage.points wrong: %v", obj["usage"])
	}
	if obj["duration"] != float64(5) {
		t.Fatalf("duration should still be floor(5.167)=5: %v", obj["duration"])
	}

	// 记录落的元数据
	tsk, _ := svc.ark.Get(id)
	if tsk.ArchivedURL != videoURL || tsk.ArtifactBytes != int64(len(mp4Stub)) || tsk.ArtifactAttempts != 1 || tsk.ArtifactLastError != "" {
		t.Fatalf("task artifact metadata wrong: %+v", tsk)
	}
	sum := sha256.Sum256(mp4Stub)
	if tsk.ArtifactSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha256 mismatch: %s", tsk.ArtifactSHA256)
	}
	onDisk, err := os.ReadFile(filepath.Join(svc.cfg.ArtifactDir, id+".mp4"))
	if err != nil || !bytes.Equal(onDisk, mp4Stub) {
		t.Fatalf("artifact file wrong: err=%v len=%d", err, len(onDisk))
	}

	// 用 video_url 的路径下载（不带 API Key：capability URL）
	path := strings.TrimPrefix(videoURL, "https://seko.example")
	dl := arkDo(t, svc, http.MethodGet, path, "", "", nil)
	if dl.Code != 200 || !bytes.Equal(dl.Body.Bytes(), mp4Stub) {
		t.Fatalf("download status=%d len=%d body=%q", dl.Code, dl.Body.Len(), dl.Body.String()[:minInt(len(dl.Body.String()), 80)])
	}
	if ct := dl.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Fatalf("content-type=%q", ct)
	}
	if et := dl.Header().Get("ETag"); et != `"`+hex.EncodeToString(sum[:])+`"` {
		t.Fatalf("etag=%q", et)
	}
	if cd := dl.Header().Get("Content-Disposition"); !strings.Contains(cd, id+".mp4") {
		t.Fatalf("content-disposition=%q", cd)
	}

	// Range：http.ServeContent 原生支持
	rg := arkDo(t, svc, http.MethodGet, path, "", "", map[string]string{"Range": "bytes=0-7"})
	if rg.Code != http.StatusPartialContent || !bytes.Equal(rg.Body.Bytes(), mp4Stub[:8]) {
		t.Fatalf("range status=%d bodylen=%d", rg.Code, rg.Body.Len())
	}
	if cr := rg.Header().Get("Content-Range"); !strings.HasPrefix(cr, "bytes 0-7/") {
		t.Fatalf("content-range=%q", cr)
	}

	// 终态再查：不打扰上游、不重复下载，URL 稳定
	before := hits.Load()
	rec2 := arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil)
	obj2 := decodeObj(t, rec2)
	if c2, _ := obj2["content"].(map[string]any); c2["video_url"] != videoURL {
		t.Fatalf("video_url must be stable across polls: %v vs %v", c2["video_url"], videoURL)
	}
	if hits.Load() != before {
		t.Fatalf("terminal GET re-downloaded artifact: hits %d -> %d", before, hits.Load())
	}
	if f.count("detail") != 1 {
		t.Fatalf("terminal GET must not re-poll upstream detail, got %d", f.count("detail"))
	}

	// 签名校验：错签名 / 错文件名 / 未知任务 一律 404
	goodSig := m[2]
	bad := []string{
		"/files/" + id + "/" + strings.Repeat("0", 32) + "/video.mp4",
		"/files/" + id + "/" + goodSig + "/audio.mp3",
		"/files/" + id + "/" + goodSig[:31] + "/video.mp4",
		"/files/cgt-20260101000000-zzzzz/" + goodSig + "/video.mp4",
	}
	for _, p := range bad {
		r := arkDo(t, svc, http.MethodGet, p, "", "", nil)
		if r.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", p, r.Code)
		}
	}
}

func TestArtifactRehostFallbackAndRetry(t *testing.T) {
	f := newFakeSeko(t)
	mp4srv, mode, _ := newMP4Server(t)
	svc := newArtifactSvc(t, f)

	id := arkCreateOK(t, svc, "k1", "")
	upstream := mp4srv.URL + "/v.mp4"

	// 1) 上游返回 HTML 错误页：拒绝存垃圾，回退上游直链，任务仍是 succeeded
	mode.Store(mp4ModeHTML)
	f.setDetailWithPoints("GENERATING_COMPLETED", upstream, 5.167, 10)
	obj := decodeObj(t, arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil))
	if obj["status"] != "succeeded" {
		t.Fatalf("status=%v", obj["status"])
	}
	if c, _ := obj["content"].(map[string]any); c["video_url"] != upstream {
		t.Fatalf("non-mp4 artifact must fall back to upstream url: %v", obj["content"])
	}
	tsk, _ := svc.ark.Get(id)
	if tsk.ArchivedURL != "" || tsk.ArtifactAttempts != 1 || !strings.Contains(tsk.ArtifactLastError, "not an mp4") {
		t.Fatalf("attempt bookkeeping wrong: %+v", tsk)
	}
	if _, err := os.Stat(filepath.Join(svc.cfg.ArtifactDir, id+".mp4")); !os.IsNotExist(err) {
		t.Fatalf("rejected artifact must not be stored on disk (err=%v)", err)
	}

	// 2) 上游 500：再记一次失败（终态 GET 走补抓分支，不再查 detail）
	mode.Store(mp4Mode500)
	obj = decodeObj(t, arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil))
	if c, _ := obj["content"].(map[string]any); c["video_url"] != upstream {
		t.Fatalf("after 500 fallback wrong: %v", obj["content"])
	}
	tsk, _ = svc.ark.Get(id)
	if tsk.ArtifactAttempts != 2 || !strings.Contains(tsk.ArtifactLastError, "http 500") {
		t.Fatalf("attempt 2 bookkeeping wrong: %+v", tsk)
	}

	// 3) 恢复：补抓成功，video_url 切换为自有 URL
	mode.Store(mp4ModeOK)
	obj = decodeObj(t, arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil))
	videoURL, _ := obj["content"].(map[string]any)["video_url"].(string)
	if !archivedURLRe.MatchString(videoURL) {
		t.Fatalf("recovered artifact should switch to signed URL, got %q", videoURL)
	}
	tsk, _ = svc.ark.Get(id)
	if tsk.ArchivedURL != videoURL || tsk.ArtifactAttempts != 3 || tsk.ArtifactLastError != "" {
		t.Fatalf("recovered bookkeeping wrong: %+v", tsk)
	}

	// 4) 次数上限：失败 5 次后不再尝试下载（也不影响任务状态）
	id2 := arkCreateOK(t, svc, "k2", "")
	up2 := mp4srv.URL + "/v.mp4"
	mode.Store(mp4Mode500)
	f.setDetailWithPoints("GENERATING_COMPLETED", up2, 5.167, 10)
	for i := 0; i < 7; i++ {
		arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id2, "", "k2", nil)
	}
	t2, _ := svc.ark.Get(id2)
	if t2.ArtifactAttempts != arkArtifactMaxAttempts {
		t.Fatalf("attempts should stop at %d, got %d", arkArtifactMaxAttempts, t2.ArtifactAttempts)
	}
	if t2.Status != arkStatusSucceeded {
		t.Fatalf("artifact failures must not change task status: %s", t2.Status)
	}
}

func TestArtifactRehostSizeLimitAndEmpty(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode int32
		want string
	}{
		{"oversize", mp4ModeBig, "exceeds size limit"},
		{"empty", mp4ModeEmpty, "empty artifact body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSeko(t)
			mp4srv, mode, _ := newMP4Server(t)
			svc := newArtifactSvc(t, f)
			mode.Store(tc.mode)
			id := arkCreateOK(t, svc, "k1", "")
			f.setDetailWithPoints("GENERATING_COMPLETED", mp4srv.URL+"/v.mp4", 5.167, 10)
			obj := decodeObj(t, arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil))
			if obj["status"] != "succeeded" {
				t.Fatalf("status=%v", obj["status"])
			}
			tsk, _ := svc.ark.Get(id)
			if tsk.ArchivedURL != "" || !strings.Contains(tsk.ArtifactLastError, tc.want) {
				t.Fatalf("want error containing %q, got %q (archived=%q)", tc.want, tsk.ArtifactLastError, tsk.ArchivedURL)
			}
			if _, err := os.Stat(filepath.Join(svc.cfg.ArtifactDir, id+".mp4")); !os.IsNotExist(err) {
				t.Fatalf("failed artifact left a file on disk")
			}
		})
	}
}

func TestArtifactRehostDisabled(t *testing.T) {
	f := newFakeSeko(t)
	mp4srv, _, hits := newMP4Server(t)
	svc := newArkSvcAt(t, f, "") // ArtifactDir = "-"（关闭）
	id := arkCreateOK(t, svc, "k1", "")
	up := mp4srv.URL + "/v.mp4"
	f.setDetailWithPoints("GENERATING_COMPLETED", up, 5.167, 10)
	obj := decodeObj(t, arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+id, "", "k1", nil))
	if c, _ := obj["content"].(map[string]any); c["video_url"] != up {
		t.Fatalf("disabled rehost must return upstream url, got %v", obj["content"])
	}
	if hits.Load() != 0 {
		t.Fatalf("disabled rehost must not fetch artifacts, hits=%d", hits.Load())
	}
	if u, _ := obj["usage"].(map[string]any); u["points"] != float64(10) {
		t.Fatalf("usage must work independently of rehost: %v", obj["usage"])
	}
}

func TestArtifactDeleteRemovesFileAndURL(t *testing.T) {
	f := newFakeSeko(t)
	mp4srv, _, _ := newMP4Server(t)
	svc := newArtifactSvc(t, f)
	now := time.Now().Unix()
	tsk := &ArkTask{
		ID: "cgt-20261222080000-abcde", UpstreamNodeID: "node-9", Account: "main",
		KeyFingerprint: svc.ark.Fingerprint("k1"), Model: "seko-video-2.0",
		Duration: 5, Resolution: "720p", Ratio: "16:9", ExecutionExpiresAfter: 172800,
		ServiceTier: "default", OutputFormat: "mp4", Status: arkStatusSucceeded,
		VideoURL: mp4srv.URL + "/v.mp4", DurationActual: 5.167, ActualPoints: 10,
		PublicBase: "https://seko.example", CreatedAt: now, UpdatedAt: now,
	}
	if err := svc.ark.Put(tsk); err != nil {
		t.Fatal(err)
	}
	stored := svc.tryStoreArkArtifact(tsk.ID)
	if stored == nil || stored.ArchivedURL == "" {
		t.Fatalf("store failed: %+v", stored)
	}
	path := strings.TrimPrefix(stored.ArchivedURL, "https://seko.example")
	if rec := arkDo(t, svc, http.MethodGet, path, "", "", nil); rec.Code != 200 {
		t.Fatalf("file should be downloadable before delete: %d", rec.Code)
	}

	rec := arkDo(t, svc, http.MethodDelete, "/api/v3/contents/generations/tasks/"+tsk.ID, "", "k1", nil)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != "{}" {
		t.Fatalf("delete: %d %q", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(svc.cfg.ArtifactDir, tsk.ID+".mp4")); !os.IsNotExist(err) {
		t.Fatalf("artifact file should be removed on delete (err=%v)", err)
	}
	if r := arkDo(t, svc, http.MethodGet, path, "", "", nil); r.Code != http.StatusNotFound {
		t.Fatalf("capability URL must 404 after delete, got %d", r.Code)
	}
	if r := arkDo(t, svc, http.MethodGet, "/api/v3/contents/generations/tasks/"+tsk.ID, "", "k1", nil); r.Code != http.StatusNotFound {
		t.Fatalf("task must 404 after delete, got %d", r.Code)
	}
}

func TestArtifactPublicBaseDerivation(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8790/api/v3/contents/generations/tasks", nil)
	if got := requestBaseURL(r); got != "http://127.0.0.1:8790" {
		t.Fatalf("direct request base=%q", got)
	}
	r2 := httptest.NewRequest(http.MethodPost, "http://internal:8790/api/v3/contents/generations/tasks", nil)
	r2.Host = "seko.1task.cn"
	r2.Header.Set("X-Forwarded-Proto", "https, http")
	if got := requestBaseURL(r2); got != "https://seko.1task.cn" {
		t.Fatalf("proxied request base=%q", got)
	}
	if got := requestBaseURL(nil); got != "" {
		t.Fatalf("nil request base=%q", got)
	}

	// 配置的 artifact_base_url 覆盖请求 Host，且容忍尾斜杠
	f := newFakeSeko(t)
	svc := newArtifactSvc(t, f)
	svc.cfg.ArtifactBaseURL = "https://fixed.example/"
	tsk := &ArkTask{ID: "cgt-20261222080000-abcde", PublicBase: "http://ignored.example"}
	got := svc.artifactURLFor(tsk)
	want := "https://fixed.example/files/cgt-20261222080000-abcde/" + svc.ark.ArtifactSig(tsk.ID) + "/video.mp4"
	if got != want {
		t.Fatalf("config base override: got %q want %q", got, want)
	}
	// 两边都没有基址 → 空串（调用方视为转存不可用）
	svc.cfg.ArtifactBaseURL = ""
	tsk.PublicBase = ""
	if got := svc.artifactURLFor(tsk); got != "" {
		t.Fatalf("no base should yield empty url, got %q", got)
	}
}

func TestArtifactWorkerStoresTerminalSucceeded(t *testing.T) {
	f := newFakeSeko(t)
	mp4srv, _, _ := newMP4Server(t)
	svc := newArtifactSvc(t, f)
	now := time.Now().Unix()
	tsk := &ArkTask{
		ID: "cgt-20261222080001-abcdf", UpstreamNodeID: "node-9", Account: "main",
		KeyFingerprint: svc.ark.Fingerprint("k1"), Model: "seko-video-2.0",
		Duration: 5, Resolution: "720p", Ratio: "16:9", ExecutionExpiresAfter: 172800,
		ServiceTier: "default", OutputFormat: "mp4", Status: arkStatusSucceeded,
		VideoURL: mp4srv.URL + "/v.mp4", DurationActual: 5.167, PublicBase: "https://seko.example",
		CreatedAt: now, UpdatedAt: now,
	}
	if err := svc.ark.Put(tsk); err != nil {
		t.Fatal(err)
	}
	svc.arkWorkerTick(context.Background())
	cur, _ := svc.ark.Get(tsk.ID)
	if cur.ArchivedURL == "" {
		t.Fatalf("worker should rehost terminal succeeded task without artifact: %+v", cur)
	}
	if _, err := os.Stat(filepath.Join(svc.cfg.ArtifactDir, tsk.ID+".mp4")); err != nil {
		t.Fatalf("artifact file missing after worker tick: %v", err)
	}
	// 转发路径里的 capabilities URL 可下载
	p := strings.TrimPrefix(cur.ArchivedURL, "https://seko.example")
	if rec := arkDo(t, svc, http.MethodGet, p, "", "", nil); rec.Code != 200 {
		t.Fatalf("worker-stored artifact not downloadable: %d", rec.Code)
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
