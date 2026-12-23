package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type localTransport func(*http.Request) (*http.Response, error)

func (f localTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func localResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), ContentLength: -1}
}

func TestCreateRejectsTrailingInput(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	const body = `{"prompt":"a cat walking"}`
	for _, tc := range []struct {
		path, suffix string
		status       int
	}{
		{"/v1/images/generations", " {}", 400},
		{"/v1/videos", " null", 400},
		{"/v1/videos", strings.Repeat(" ", 1<<20), 400},
		{"/v1/images/generations", strings.Repeat(" ", maxImageGenBodyBytes), 413},
	} {
		rec := arkDo(t, svc, "POST", tc.path, body+tc.suffix, panelTestKeyA, nil)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), codeInvalidParameter) {
			t.Fatalf("%s: %d", tc.path, rec.Code)
		}
	}
	if f.count("") != 0 {
		t.Fatal("malformed request reached upstream")
	}
}

type chunkedJSONReader struct{ io.Reader }

func (r chunkedJSONReader) Read(p []byte) (int, error) {
	if len(p) > 8192 {
		return 0, errors.New("decoder is retaining trailing whitespace")
	}
	return r.Reader.Read(p[:min(len(p), 31)])
}

func TestChunkedJSONTail(t *testing.T) {
	body := "{}" + strings.Repeat(" \r\n\t", 1<<16)
	decode := func(s string, limit int64) error {
		r := io.NopCloser(chunkedJSONReader{strings.NewReader(s)})
		return decodeRequestBody(http.MaxBytesReader(httptest.NewRecorder(), r, limit), &struct{}{})
	}
	if err := decode(body, int64(len(body))); err != nil {
		t.Fatal(err)
	}
	var tooLarge *http.MaxBytesError
	if err := decode(body, int64(len(body)-1)); !errors.As(err, &tooLarge) {
		t.Fatalf("lost body limit error: %v", err)
	}
	for _, s := range []string{"{}{}", body + "null", body + "\v", body + "\u00a0"} {
		if err := decode(s, int64(len(s))); err == nil {
			t.Fatal("accepted non-JSON whitespace or second value")
		}
	}
}

func TestCanceledCreateReleasesSlot(t *testing.T) {
	svc := newTestService(t)
	var calls atomic.Int32
	svc.sk.HTTP.Transport = localTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("canceled request reached transport")
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sem := svc.accts.list()[0].Sem
	handler := svc.Routes()
	for _, busy := range []bool{false, true} {
		if busy {
			sem <- struct{}{}
		}
		for _, path := range []string{"/v1/videos", "/v1/images/generations", "/api/v3/contents/generations/tasks"} {
			body, want := `{"prompt":"a cat walking"}`, 408
			if strings.HasPrefix(path, "/api/") {
				body, want = arkTestBody, 504
			}
			req := httptest.NewRequest("POST", path, strings.NewReader(body)).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+svc.cfg.APIKeys[0])
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != want || (len(sem) == 1) != busy {
				t.Fatalf("%s: status %d, busy %v, slots %d", path, rec.Code, busy, len(sem))
			}
		}
		if busy {
			<-sem
		}
	}
	if calls.Load() != 0 {
		t.Fatal("upstream calls on canceled request")
	}
}

func TestCanvasDiscoveryIndependentAccounts(t *testing.T) {
	svc := newTestService(t)
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	svc.sk.HTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return localResponse(`{"rows":[{"id":"canvas"}]}`), nil
	})
	acc := &Account{Name: "first"}
	var wg sync.WaitGroup
	lookup := func(a *Account) {
		id, err := svc.canvasFor(t.Context(), a)
		if err != nil || id != "canvas" {
			t.Errorf("lookup: %q %v", id, err)
		}
	}
	wg.Go(func() { lookup(acc) })
	<-entered
	for range 8 {
		wg.Go(func() { lookup(acc) })
	}
	fast := make(chan struct{})
	wg.Go(func() {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := svc.canvasFor(ctx, acc); !errors.Is(err, context.Canceled) {
			t.Error("waiter ignored cancellation")
		}
		lookup(&Account{Name: "second"})
		_ = svc.accountViews()
		close(fast)
	})
	select {
	case <-fast:
	case <-time.After(2 * time.Second):
		t.Error("unrelated lookup blocked")
	}
	close(release)
	wg.Wait()
	if calls.Load() != 2 {
		t.Fatalf("got %d lookups", calls.Load())
	}
}

func TestVideoConcurrentCompletion(t *testing.T) {
	svc := newTestService(t)
	svc.sk.HTTP.Transport = localTransport(func(*http.Request) (*http.Response, error) {
		return localResponse(`{"code":200,"data":{"node":{"genStatus":"GENERATING_COMPLETED","genFileUrl":"https://example.invalid/video"}}}`), nil
	})
	task := &videoTask{ID: "v", Account: svc.cfg.Accounts[0].Name}
	svc.videos[task.ID] = task
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			obj, err := svc.videoStatus(t.Context(), svc.videoTaskByID("v"))
			if err != nil || obj.CompletedAt == 0 || obj.CompletedAt != svc.videoTasksCopy()[0].CompletedAt {
				t.Error("inconsistent completion timestamp")
			}
		})
	}
	wg.Wait()
}

func TestPollDeadlineStopsInflightRequest(t *testing.T) {
	svc := newTestService(t)
	svc.cfg.GenerationTimeoutS = 1
	svc.sk.HTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok || time.Until(deadline) > time.Second {
			t.Error("generation deadline missing")
			return nil, errors.New("missing deadline")
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	_, err := svc.pollNode(t.Context(), &svc.cfg.Accounts[0], "v", 1)
	if !errors.Is(err, context.DeadlineExceeded) || svc.mapUpstreamErr(err, "poll").Status != 504 {
		t.Fatalf("poll: %v", err)
	}
}

func TestDownloadLimitNeverReturnsPrefix(t *testing.T) {
	svc := newTestService(t)
	for _, tc := range []struct {
		body   string
		length int64
		ok     bool
	}{{"abcd", 4, true}, {"abcde", 5, false}, {"abcde", -1, false}} {
		svc.dl.Transport = localTransport(func(*http.Request) (*http.Response, error) {
			resp := localResponse(tc.body)
			resp.ContentLength = tc.length
			return resp, nil
		})
		b, err := svc.downloadLimit(t.Context(), "https://example.invalid/content", 4)
		if (err == nil) != tc.ok || (tc.ok && string(b) != tc.body) || (!tc.ok && b != nil) {
			t.Fatalf("length=%d: %q %v", tc.length, b, err)
		}
	}
}

func TestRefreshClaimsAndInvalidBalance(t *testing.T) {
	svc := newTestService(t)
	acc := &svc.cfg.Accounts[0]
	var calls atomic.Int32
	release := make(chan struct{})
	svc.sk.HTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return localResponse(`{"code":200,"data":{"total":8,"usedTotal":2}}`), nil
		}
		return localResponse(`{"code":200,"data":null}`), nil
	})
	svc.kickAccountPointsRefresh(acc)
	if !svc.pointsSnapshotFor(acc.Name).Inflight {
		t.Error("refresh not reserved before launch")
	}
	for range 20 {
		svc.kickAccountPointsRefresh(acc)
		if !svc.refreshAccountPoints(t.Context(), acc, 0).Inflight {
			t.Error("manual refresh did not share flight")
		}
	}
	close(release)
	if !waitUntil(t, 2*time.Second, func() bool { return svc.pointsSnapshotFor(acc.Name).HasValue }) {
		t.Fatal("refresh never finished")
	}
	st := svc.refreshAccountPoints(t.Context(), acc, 0)
	svc.kickAccountPointsRefresh(acc)
	if st.Err == "" || st.Inflight || st.Total != 8 || st.Used != 2 || calls.Load() != 2 {
		t.Fatalf("stale value not preserved: %+v", st)
	}
}

func TestInvalidDetailPreservesPendingGate(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	id := arkCreateOK(t, svc, panelTestKeyA, "")
	f.setDetail("GENERATING_COMPLETED", "", 0)
	get := func() int {
		return arkDo(t, svc, "GET", "/api/v3/contents/generations/tasks/"+id, "", panelTestKeyA, nil).Code
	}
	if get() != 200 {
		t.Fatal("first observation failed")
	}
	before, _ := svc.ark.Get(id)
	f.setDetailHTTP(200, `{"code":200,"data":null}`)
	if get() != 500 {
		t.Fatal("null detail was treated as running")
	}
	after, _ := svc.ark.Get(id)
	if before.ArtifactPendingSince == 0 || before.ArtifactPendingSince != after.ArtifactPendingSince || after.Status != arkStatusRunning {
		t.Fatal("bad observation reset pending gate")
	}
}

func TestEmptyGenerationsCannotResetArtifactGate(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	id := arkCreateOK(t, svc, panelTestKeyA, "")
	since := time.Now().Unix() - int64(svc.cfg.ArtifactWaitS) - 1
	svc.applyArkObservation(id, arkObservation{Status: arkObsArtifactPending}, since)
	get := func() *httptest.ResponseRecorder {
		return arkDo(t, svc, "GET", "/api/v3/contents/generations/tasks/"+id, "", panelTestKeyA, nil)
	}
	for _, gens := range []string{`[{}]`, `[null]`, `[{},null,{"id":"x"}]`} {
		f.setDetailHTTP(200, `{"code":200,"data":{"node":{},"generations":`+gens+`}}`)
		rec := get()
		cur, _ := svc.ark.Get(id)
		if rec.Code != 500 || cur.ArtifactPendingSince != since || cur.Status != arkStatusRunning {
			t.Fatalf("invalid observation reset the gate for %s", gens)
		}
	}
	f.setDetail("GENERATING_COMPLETED", "", 0)
	if rec := get(); rec.Code != 200 || !strings.Contains(rec.Body.String(), "ArtifactMissing") {
		t.Fatal("missing artifact no longer reached terminal failure")
	}
	for _, field := range []string{"genStatus", "genFileUrl", "genType", "genModel"} {
		f.setDetailHTTP(200, `{"code":200,"data":{"node":{},"generations":[null,{"`+field+`":"observed"}]}}`)
		if _, err := svc.sk.NodeDetail(t.Context(), &svc.cfg.Accounts[0], "v"); err != nil {
			t.Errorf("rejected valid generation field %s", field)
		}
	}
}

func TestDuplicateAccountNames(t *testing.T) {
	t.Setenv("SEKO2API_API_KEYS", panelTestKeyA)
	t.Setenv("SEKO2API_TOKEN", "")
	path := filepath.Join(t.TempDir(), "names.json")
	for _, accounts := range []string{
		`[{"name":"same"},{"name":"same"}]`,
		`[{},{"name":"acct-1"}]`,
		`[{"name":"acct-2"},{}]`,
	} {
		if err := os.WriteFile(path, []byte(`{"accounts":`+accounts+`}`), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "duplicate account name") {
			t.Fatalf("duplicate names accepted or missed: %s", accounts)
		}
	}
}

// testUpdateAccount 原地修改账号注册表里某账号的字段（模拟 config 账号被改；注册表是写时复制，测试直接改条目）。
func testUpdateAccount(t *testing.T, svc *Service, name string, fn func(*Account)) {
	t.Helper()
	svc.accts.mu.Lock()
	defer svc.accts.mu.Unlock()
	for i, e := range svc.accts.entries {
		if e.Acc.Name == name {
			cp := *e
			fn(&cp.Acc)
			svc.accts.entries[i] = &cp
			return
		}
	}
	t.Fatalf("account %q not in registry", name)
}

func TestTaskAccountNameReuse(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	id := arkCreateOK(t, svc, panelTestKeyA, `,"callback_url":"https://example.invalid/callback"`)
	video := arkDo(t, svc, "POST", "/v1/videos", `{"prompt":"a cat walking"}`, panelTestKeyA, nil)
	vid := decodeObj(t, video)["id"].(string)
	reopened, err := OpenArkStore(svc.ark.path)
	if err != nil {
		t.Fatal(err)
	}
	svc.ark = reopened
	task, _ := svc.ark.Get(id)
	userID := svc.cfg.Accounts[0].UserID
	if userID == "" || task.AccountUserID != userID || svc.videoTaskByID(vid).AccountUserID != userID {
		t.Fatal("new task missing account identity")
	}
	testUpdateAccount(t, svc, "main", func(a *Account) { a.UserID = "another-user" })
	get := func(path string) *httptest.ResponseRecorder {
		return arkDo(t, svc, "GET", path, "", panelTestKeyA, nil)
	}
	if get("/api/v3/contents/generations/tasks/"+id).Code != 500 || get("/v1/videos/"+vid).Code != 502 {
		t.Fatal("wrong account used for query")
	}
	svc.arkWorkerTick(t.Context())
	if f.count("/detail") != 0 {
		t.Fatal("polled using another account")
	}
	task.ID, task.AccountUserID = "legacy", ""
	putLocalTask(t, svc, task)
	rec := get("/api/v3/contents/generations/tasks/legacy")
	if rec.Code != 200 || f.count("/detail") != 1 {
		t.Fatal("legacy account binding no longer works")
	}
	testUpdateAccount(t, svc, "main", func(a *Account) { a.UserID = userID })
	rec = get("/api/v3/contents/generations/tasks/" + id)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), userID) || strings.Contains(rec.Body.String(), "account_user_id") {
		t.Fatal("original account rejected or identity exposed")
	}
}

func TestRemovedAccountDoesNotFallBack(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	id := arkCreateOK(t, svc, panelTestKeyA, "")
	testUpdateAccount(t, svc, "main", func(a *Account) { a.Name = "replacement" })
	rec := arkDo(t, svc, "GET", "/api/v3/contents/generations/tasks/"+id, "", panelTestKeyA, nil)
	cur, _ := svc.ark.Get(id)
	if rec.Code != 500 || f.count("/detail") != 0 || cur.Status != arkStatusRunning {
		t.Fatal("polled a task with a different account")
	}
}

func TestPollRepeatedFailureKeepsGatewayError(t *testing.T) {
	svc := newTestService(t)
	svc.cfg.GenerationTimeoutS = 1
	svc.cfg.PollIntervalMS = 2000
	svc.sk.HTTP.Transport = localTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("unavailable")
	})
	_, err := svc.pollNode(t.Context(), &svc.cfg.Accounts[0], "v", 1)
	if err == nil || svc.mapUpstreamErr(err, "poll").Status != 502 {
		t.Fatal("upstream failure misclassified as generation timeout")
	}
}

func TestPollClientTimeoutAndParentCancel(t *testing.T) {
	svc := newTestService(t)
	svc.cfg.GenerationTimeoutS = 1
	svc.cfg.PollIntervalMS = 2000
	svc.sk.HTTP.Timeout = 20 * time.Millisecond
	for _, want := range []int{502, 408} {
		parent, cancel := context.WithCancel(t.Context())
		svc.sk.HTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
			if want == 408 {
				cancel()
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		_, err := svc.pollNode(parent, &svc.cfg.Accounts[0], "v", 1)
		cancel()
		if err == nil || svc.mapUpstreamErr(err, "poll").Status != want {
			t.Fatalf("expected %d, got %v", want, err)
		}
	}
}

func TestPixelAreaOverflow(t *testing.T) {
	model := FindModel("seko-nb3")
	for _, sep := range []string{"x", "*", "×"} {
		if _, err := ParseSize(fmt.Sprintf("%d%s2", math.MaxInt, sep), model); err == nil {
			t.Fatal("overflow accepted")
		}
	}
}

func TestInlineReferenceEncoding(t *testing.T) {
	model := FindModel("seko-nb3")
	for _, v := range []string{"DATA:IMAGE/JPEG;BASE64,/9j/ AA", "/9j/AA=="} {
		raw, _ := json.Marshal(v)
		got, err := parseRefImages(raw, model)
		if err != nil || len(got) != 1 || len(got[0].Data) != 4 {
			t.Fatalf("base64 regression: %v", err)
		}
	}
}
