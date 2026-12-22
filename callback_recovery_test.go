package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestCallbackDrainAndTerminalRecovery(t *testing.T) {
	svc := newTestService(t)
	svc.cfg.ArkWorkerIntervalS = 3600
	stopCtx, stop := context.WithCancel(t.Context())
	defer stop()
	cancelCallbacks := svc.startBackground(stopCtx)
	defer cancelCallbacks()
	key := svc.cfg.APIKeys[0]
	task := ArkTask{ID: "drain", KeyFingerprint: svc.ark.Fingerprint(key), Account: svc.cfg.Accounts[0].Name,
		Status: arkStatusRunning, CreatedAt: time.Now().Unix(), ExecutionExpiresAfter: 3600,
		CallbackURL: "https://example.invalid/callback"}
	putLocalTask(t, svc, &task)
	var hits atomic.Int32
	svc.arkHTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		return localResponse(""), nil
	})
	svc.sk.HTTP.Transport = localTransport(func(*http.Request) (*http.Response, error) {
		stop() // 模拟在途 GET 取得终态之前收到退出信号。
		return localResponse(`{"code":200,"data":{"node":{"genStatus":"GENERATING_FAILED"}}}`), nil
	})
	get := func(id string) {
		if rec := arkDo(t, svc, "GET", "/api/v3/contents/generations/tasks/"+id, "", key, nil); rec.Code != 200 {
			t.Fatalf("GET %s: %d", id, rec.Code)
		}
		if stopCtx.Err() == nil {
			t.Fatal("drain did not start during GET")
		}
		svc.jobs.Wait()
	}
	get("drain")
	got, _ := svc.ark.Get("drain")
	if hits.Load() != 1 || got.CallbackStatus != "delivered" || got.CallbackAttempts != 1 {
		t.Fatal("shutdown interrupted callback from draining GET")
	}
	cancelCallbacks()

	for id, status := range map[string]string{"get": arkStatusFailed, "worker": arkStatusExpired, "cancel": arkStatusCancelled} {
		task.ID, task.Status = id, status
		putLocalTask(t, svc, &task)
	}
	restarted, err := NewService(svc.cfg, svc.sk)
	if err != nil {
		t.Fatal(err)
	}
	restarted.arkHTTP = svc.arkHTTP
	svc = restarted
	get("cancel")
	get("get")
	get("get")
	if hits.Load() != 2 {
		t.Fatal("GET did not recover exactly one unclaimed callback")
	}
	svc.arkWorkerTick(t.Context())
	svc.arkWorkerTick(t.Context())
	got, _ = svc.ark.Get("worker")
	if hits.Load() != 3 || got.CallbackStatus != "delivered" || got.CallbackPushedStatus != arkStatusExpired {
		t.Fatal("worker failed to recover pending callback or resent an already claimed status")
	}
}

func TestCallbackSaturationDefersWithoutBlocking(t *testing.T) {
	svc := newTestService(t)
	key := svc.cfg.APIKeys[0]
	putLocalTask(t, svc, &ArkTask{ID: "full", Status: arkStatusRunning, CreatedAt: 1, ExecutionExpiresAfter: 1,
		KeyFingerprint: svc.ark.Fingerprint(key), CallbackURL: "https://example.invalid/callback"})
	var hits atomic.Int32
	var body []byte
	svc.arkHTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		body, _ = io.ReadAll(r.Body)
		return localResponse(""), nil
	})
	for range cap(svc.callbackSlots) {
		svc.callbackSlots <- struct{}{}
	}
	done := make(chan struct{})
	var response []byte
	go func() {
		defer close(done)
		rec := arkDo(t, svc, "GET", "/api/v3/contents/generations/tasks/full", "", key, nil)
		response = rec.Body.Bytes()
		svc.arkWorkerTick(t.Context())
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		<-svc.callbackSlots
		<-done
		svc.jobs.Wait()
		t.Fatal("GET or worker blocked on saturated callback slots")
	}
	svc.jobs.Wait()
	got, _ := svc.ark.Get("full")
	if got.Status != arkStatusExpired || got.CallbackPushedStatus != "" || hits.Load() != 0 {
		t.Fatal("saturated dispatch lost pending status")
	}
	for range cap(svc.callbackSlots) {
		<-svc.callbackSlots
	}
	svc.arkWorkerTick(t.Context())
	svc.arkWorkerTick(t.Context())
	if hits.Load() != 1 || !bytes.Equal(body, bytes.TrimSpace(response)) {
		t.Fatal("deferred callback differs from GET or was not delivered exactly once")
	}
}
