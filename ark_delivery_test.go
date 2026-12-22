package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRecoverInterruptedCallbackClaim(t *testing.T) {
	svc := newTestService(t)
	const target = "https://example.invalid/callback"
	key := svc.cfg.APIKeys[0]
	for _, tc := range []struct {
		id, status, result string
		attempts           int
	}{
		{"interrupted", arkStatusExpired, "", 0},
		{"delivered", arkStatusExpired, "delivered", 1},
		{"failed", arkStatusExpired, "failed", 3},
		{"recorded", arkStatusExpired, "delivered", 0},
		{"attempted", arkStatusExpired, "", 1},
		{"cancelled", arkStatusCancelled, "", 0},
	} {
		putLocalTask(t, svc, &ArkTask{
			ID: tc.id, KeyFingerprint: svc.ark.Fingerprint(key), Status: tc.status, CallbackURL: target,
			CallbackPushedStatus: tc.status, CallbackStatus: tc.result, CallbackAttempts: tc.attempts,
		})
	}
	before := svc.ark.List()
	svc, err := NewService(svc.cfg, svc.sk)
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	svc.arkHTTP.Transport = localTransport(func(*http.Request) (*http.Response, error) {
		hits.Add(1)
		return localResponse(""), nil
	})
	cancel := svc.startBackground(t.Context())
	defer cancel()
	onDisk, err := OpenArkStore(svc.ark.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range before {
		got, ok := onDisk.Get(task.ID)
		want := task.CallbackPushedStatus
		if task.ID == "interrupted" {
			want = ""
		}
		if !ok || got.CallbackPushedStatus != want || got.CallbackStatus != task.CallbackStatus || got.CallbackAttempts != task.CallbackAttempts {
			t.Fatalf("incorrect recovery of %s", task.ID)
		}
	}
	svc.arkWorkerTick(t.Context())
	rec := arkDo(t, svc, "GET", "/api/v3/contents/generations/tasks/interrupted", "", key, nil)
	svc.jobs.Wait()
	got, _ := svc.ark.Get("interrupted")
	if rec.Code != 200 || hits.Load() != 1 || got.CallbackPushedStatus != arkStatusExpired || got.CallbackStatus != "delivered" || got.CallbackAttempts != 1 {
		t.Fatal("interrupted claim was not redelivered exactly once")
	}
}

func TestCallbackSlotReleaseDrainsWithoutWorker(t *testing.T) {
	f := newFakeSeko(t)
	svc := newArtifactSvc(t, f)
	f.setDetail("GENERATING_COMPLETED", "https://example.invalid/video.mp4", 5)
	svc.artifactHTTP.Transport = localTransport(func(*http.Request) (*http.Response, error) {
		resp := localResponse("")
		resp.StatusCode = http.StatusBadGateway
		return resp, nil
	})
	key := svc.cfg.APIKeys[0]
	entered := make(chan struct{}, cap(svc.callbackSlots))
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer func() { unblock(); svc.jobs.Wait() }()
	var deferred, fallback, unexpected atomic.Int32
	svc.arkHTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/blocked":
			entered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		case "/deferred":
			deferred.Add(1)
		case "/fallback":
			fallback.Add(1)
		default:
			unexpected.Add(1)
		}
		return localResponse(""), nil
	})
	const path = "/api/v3/contents/generations/tasks/"
	seed := func(id, endpoint string, created int64) {
		putLocalTask(t, svc, &ArkTask{ID: id, Status: arkStatusRunning, CreatedAt: created, ExecutionExpiresAfter: 3600,
			Account: svc.cfg.Accounts[0].Name, KeyFingerprint: svc.ark.Fingerprint(key), CallbackURL: "https://example.invalid/" + endpoint})
	}
	for i := range cap(svc.callbackSlots) {
		id := fmt.Sprint(i)
		seed(id, "blocked", 1)
		if rec := arkDo(t, svc, "GET", path+id, "", key, nil); rec.Code != 200 {
			t.Fatal("initial GET failed")
		}
	}
	for range cap(svc.callbackSlots) {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("callbacks did not fill the slots")
		}
	}
	seed("running", "unrelated", time.Now().Unix())
	seed("fifth", "deferred", 1)
	done := make(chan int, 1)
	go func() { done <- arkDo(t, svc, "GET", path+"fifth", "", key, nil).Code }()
	select {
	case code := <-done:
		if code != 200 || deferred.Load() != 0 {
			t.Fatal("GET failed or exceeded callback concurrency")
		}
	case <-time.After(time.Second):
		unblock()
		<-done
		t.Fatal("GET blocked on a callback slot")
	}
	seed("sixth", "fallback", time.Now().Unix())
	rec := arkDo(t, svc, "GET", path+"sixth", "", key, nil)
	sixth, _ := svc.ark.Get("sixth")
	if rec.Code != 200 || sixth.ArtifactAttempts != 1 || fallback.Load() != 0 {
		t.Fatal("expected a failed transfer with its callback still pending")
	}
	unblock()
	svc.jobs.Wait()
	got, _ := svc.ark.Get("fifth")
	if deferred.Load() != 1 || fallback.Load() != 1 || unexpected.Load() != 0 || got.CallbackStatus != "delivered" || got.CallbackAttempts != 1 || len(svc.callbackSlots) != 0 {
		t.Fatal("slot release did not drain both pending terminal callbacks exactly once")
	}
}

func TestCanceledArchiveWaiterCannotClaimCallback(t *testing.T) {
	svc := newArtifactSvc(t, newFakeSeko(t))
	key := svc.cfg.APIKeys[0]
	const id = "video"
	const upstream = "https://example.invalid/video.mp4"
	task := &ArkTask{ID: id, Status: arkStatusRunning, CreatedAt: time.Now().Unix(), ExecutionExpiresAfter: 3600, Duration: 5,
		Account: svc.cfg.Accounts[0].Name, KeyFingerprint: svc.ark.Fingerprint(key), CallbackURL: "https://example.invalid/callback"}
	putLocalTask(t, svc, task)
	svc.sk.HTTP.Transport = localTransport(func(*http.Request) (*http.Response, error) {
		return localResponse(`{"code":200,"data":{"node":{"genStatus":"GENERATING_COMPLETED","genFileUrl":"` + upstream + `"}}}`), nil
	})
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	svc.artifactHTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
		close(started)
		select {
		case <-release:
			return localResponse(string(mp4Stub)), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	var hits atomic.Int32
	var body []byte
	svc.arkHTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
		if hits.Add(1) == 1 {
			body, _ = io.ReadAll(r.Body)
		}
		return localResponse(""), nil
	})
	const path = "/api/v3/contents/generations/tasks/" + id
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- arkDo(t, svc, "GET", path, "", key, nil) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first GET did not start download")
	}
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := &slotWaitContext{Context: parent, waiting: make(chan struct{})}
	req := httptest.NewRequest("GET", path, nil).WithContext(ctx)
	req.SetPathValue("id", id)
	waiterDone := make(chan struct{})
	go func() {
		defer close(waiterDone)
		svc.handleArkGet(httptest.NewRecorder(), req, task.KeyFingerprint)
	}()
	select {
	case <-ctx.waiting:
	case <-time.After(2 * time.Second):
		t.Fatal("second GET did not join download")
	}
	cancel()
	select {
	case <-waiterDone:
	case <-time.After(time.Second):
		t.Fatal("canceled waiter did not return")
	}
	svc.jobs.Wait()
	cur, _ := svc.ark.Get(id)
	if hits.Load() != 0 || cur.CallbackPushedStatus != "" {
		t.Error("canceled waiter claimed unarchived callback")
	}
	unblock()
	rec := <-first
	svc.jobs.Wait()
	var payload struct {
		Content struct {
			VideoURL string `json:"video_url"`
		} `json:"content"`
		Usage struct {
			Total int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 || !bytes.Equal(body, bytes.TrimSpace(rec.Body.Bytes())) || !strings.HasPrefix(payload.Content.VideoURL, svc.cfg.ArtifactBaseURL+"/files/") || payload.Usage.Total <= 0 {
		t.Fatal("callback did not match the archived GET and its usage")
	}
}

func TestArtifactSlotWaitBoundAndRetry(t *testing.T) {
	svc := newArtifactSvc(t, newFakeSeko(t))
	putLocalTask(t, svc, &ArkTask{ID: "queued", Status: arkStatusSucceeded, VideoURL: "https://example.invalid/queued"})
	var downloads atomic.Int32
	svc.artifactHTTP.Transport = localTransport(func(*http.Request) (*http.Response, error) {
		downloads.Add(1)
		return localResponse(string(mp4Stub)), nil
	})
	for range cap(svc.artifactSlots) {
		svc.artifactSlots <- struct{}{}
	}
	get := func(ctx context.Context) int {
		req := httptest.NewRequest("GET", "/api/v3/contents/generations/tasks/queued", nil).WithContext(ctx)
		req.SetPathValue("id", "queued")
		rec := httptest.NewRecorder()
		svc.handleArkGet(rec, req, "")
		return rec.Code
	}
	parent, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if get(parent) != 200 || parent.Err() != nil {
		t.Fatal("slot wait exceeded its own deadline")
	}
	got, _ := svc.ark.Get("queued")
	if got.ArtifactAttempts != 0 || got.ArtifactLastError != "" || downloads.Load() != 0 || len(svc.artifactBusy) != 0 {
		t.Fatal("slot timeout consumed an attempt or leaked a flight")
	}
	for range cap(svc.artifactSlots) {
		<-svc.artifactSlots
	}
	if get(parent) != 200 {
		t.Fatal("retry GET failed")
	}
	got, _ = svc.ark.Get("queued")
	if got.ArtifactAttempts != 1 || got.ArchivedURL == "" || downloads.Load() != 1 {
		t.Fatal("retry after capacity returned did not archive exactly once")
	}
}
