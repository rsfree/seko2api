package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
)

func putLocalTask(t *testing.T, svc *Service, task *ArkTask) {
	t.Helper()
	if err := svc.ark.Put(task); err != nil {
		t.Fatal(err)
	}
}

func TestArtifactSingleFlightAndDelete(t *testing.T) {
	for _, del := range []bool{false, true} {
		t.Run(fmt.Sprintf("delete=%v", del), func(t *testing.T) {
			svc := newArtifactSvc(t, newFakeSeko(t))
			const id = "task"
			putLocalTask(t, svc, &ArkTask{ID: id, Status: arkStatusSucceeded, VideoURL: "https://example.invalid/clip"})
			entered, release := make(chan struct{}), make(chan struct{})
			var hits atomic.Int32
			svc.artifactHTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
				if hits.Add(1) == 1 {
					close(entered)
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return localResponse(string(mp4Stub)), nil
			})
			var wg sync.WaitGroup
			fetch := func() {
				got := svc.archiveArkTask(t.Context(), id)
				if !del && (got == nil || got.ArchivedURL == "" || got.ArtifactAttempts != 1) {
					t.Error("shared result missing")
				}
			}
			wg.Go(fetch)
			<-entered
			if del {
				if err := svc.ark.Delete(id); err != nil {
					t.Error(err)
				}
				svc.removeArkArtifact(id)
			} else {
				for range 16 {
					wg.Go(fetch)
				}
			}
			close(release)
			wg.Wait()
			if hits.Load() != 1 || len(svc.artifactBusy) != 0 || len(svc.artifactSlots) != 0 {
				t.Fatalf("hits=%d, busy=%d, slots=%d", hits.Load(), len(svc.artifactBusy), len(svc.artifactSlots))
			}
			if del {
				if _, ok := svc.ark.Get(id); ok {
					t.Fatal("deleted task resurrected")
				}
				if _, err := os.Stat(svc.artifactPath(id)); !os.IsNotExist(err) {
					t.Fatalf("orphaned artifact: %v", err)
				}
			}
		})
	}
}

func TestArtifactGateCancellationAndRetry(t *testing.T) {
	svc := newArtifactSvc(t, newFakeSeko(t))
	var started atomic.Int32
	svc.artifactHTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
		started.Add(1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	for i := range cap(svc.artifactSlots) + 3 {
		id := fmt.Sprint(i)
		putLocalTask(t, svc, &ArkTask{ID: id, Status: arkStatusSucceeded, VideoURL: "https://example.invalid/clip?private-value", ArtifactAttempts: arkArtifactMaxAttempts - 1})
		wg.Go(func() { svc.archiveArkTask(ctx, id) })
	}
	if !waitUntil(t, 2*time.Second, func() bool {
		svc.artifactMu.Lock()
		defer svc.artifactMu.Unlock()
		return len(svc.artifactBusy) == svc.ark.Count() && int(started.Load()) == cap(svc.artifactSlots)
	}) {
		t.Error("download limit not reached")
	}
	cancel()
	wg.Wait()
	if len(svc.artifactBusy) != 0 || len(svc.artifactSlots) != 0 || int(started.Load()) != cap(svc.artifactSlots) {
		t.Fatal("slot leak or excess downloads")
	}
	for _, task := range svc.ark.List() {
		if task.ArtifactAttempts != arkArtifactMaxAttempts-1 {
			t.Fatal("cancellation charged as a failed download")
		}
	}
	var hits atomic.Int32
	svc.artifactHTTP.Transport = localTransport(func(*http.Request) (*http.Response, error) {
		hits.Add(1)
		return nil, errors.New("unreachable")
	})
	for range 20 {
		wg.Go(func() { svc.tryStoreArkArtifact("0") })
	}
	wg.Wait()
	cur, _ := svc.ark.Get("0")
	if hits.Load() != 1 || cur.ArtifactAttempts != arkArtifactMaxAttempts || cur.ArtifactLastError == "" || strings.Contains(cur.ArtifactLastError, "private-value") {
		t.Fatal("retry limit or error redaction failed")
	}
}

func TestArtifactErrorRedaction(t *testing.T) {
	svc := newArtifactSvc(t, newFakeSeko(t))
	const id = "clip"
	putLocalTask(t, svc, &ArkTask{ID: id, Status: arkStatusSucceeded, VideoURL: "https://example.invalid/clip"})
	readErr := &net.OpError{Op: "read", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.7"), Port: 443}, Err: syscall.ECONNRESET}
	svc.artifactHTTP.Transport = localTransport(func(*http.Request) (*http.Response, error) {
		resp := localResponse("")
		resp.Body = io.NopCloser(iotest.ErrReader(readErr))
		return resp, nil
	})
	if got := svc.tryStoreArkArtifact(id); got.ArtifactLastError != "fetch artifact: connection reset" {
		t.Fatal("network error not reduced to a safe category")
	}
	svc.cfg.ArtifactDir = svc.ark.path // 临时任务库是文件，创建同名目录必失败。
	if got := svc.tryStoreArkArtifact(id); got.ArtifactLastError != "artifact storage failed" {
		t.Fatal("local error not reduced to a safe category")
	}
	for _, raw := range []string{"copy artifact: " + readErr.Error(), "rename artifact: " + svc.ark.path,
		"fetch artifact: upstream http 500 https://example.invalid/private"} {
		views, _ := taskViews([]*ArkTask{{ID: id, ArtifactLastError: raw}}, nil)
		if views[0].ArtifactError != "artifact transfer failed" {
			t.Fatal("raw historical error exposed")
		}
	}
}

type slotWaitContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (ctx *slotWaitContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func TestArtifactRechecksAfterWaitingForSlot(t *testing.T) {
	svc := newArtifactSvc(t, newFakeSeko(t))
	svc.artifactSlots = make(chan struct{}, 1)
	svc.artifactSlots <- struct{}{}
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	deadlines := make(chan time.Time, 3)
	svc.artifactHTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
		deadline, _ := r.Context().Deadline()
		deadlines <- deadline
		return localResponse(string(mp4Stub)), nil
	})
	for _, id := range []string{"removed", "changed", "valid"} {
		putLocalTask(t, svc, &ArkTask{ID: id, Status: arkStatusSucceeded, VideoURL: "https://example.invalid/" + id})
		ctx := &slotWaitContext{Context: parent, waiting: make(chan struct{})}
		wg.Go(func() { svc.archiveArkTask(ctx, id) })
		select {
		case <-ctx.waiting:
		case <-time.After(2 * time.Second):
			t.Fatal("download never queued")
		}
	}
	if err := svc.ark.Delete("removed"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.ark.Update("changed", func(cur *ArkTask) bool {
		cur.VideoURL = "https://example.invalid/replacement"
		return true
	}); err != nil {
		t.Fatal(err)
	}
	earliest := time.Now().Add(svc.cfg.ArtifactFetchTimeout())
	<-svc.artifactSlots
	wg.Wait()
	if len(deadlines) != 1 || (<-deadlines).Before(earliest) {
		t.Fatal("stale download or shortened fetch budget")
	}
	if got, _ := svc.ark.Get("valid"); got.ArchivedURL == "" {
		t.Fatal("valid task was not stored")
	}
	if got, _ := svc.ark.Get("changed"); got.ArtifactAttempts != 0 {
		t.Fatal("stale URL consumed retry")
	}
	for _, id := range []string{"removed", "changed"} {
		if _, err := os.Stat(svc.artifactPath(id)); !os.IsNotExist(err) {
			t.Fatal("stale file left behind")
		}
	}
}

func TestArtifactAndGuardedDialDeadlines(t *testing.T) {
	svc := newTestService(t)
	if svc.artifactHTTP.Transport.(*http.Transport).DialContext == nil {
		t.Fatal("artifact dialer has no explicit timeout")
	}
	var deadline time.Time
	lookup := func(ctx context.Context, host string) ([]net.IPAddr, error) {
		deadline, _ = ctx.Deadline()
		if left := time.Until(deadline); left <= 0 || left > 10*time.Second {
			t.Fatal("DNS has no global deadline")
		}
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}, {IP: net.ParseIP("192.0.2.1")}, {IP: net.ParseIP("192.0.2.2")}}, nil
	}
	calls := 0
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if d, _ := ctx.Deadline(); !d.Equal(deadline) || addr == "127.0.0.1:443" {
			t.Fatal("dial skipped guard or reset deadline")
		}
		calls++
		return nil, errors.New("unreachable")
	}
	if _, err := dialPublic(context.Background(), "tcp", "example.invalid:443", lookup, dial); err == nil || calls != 2 {
		t.Fatal("expected two public address attempts")
	}
	short, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, _ = dialPublic(short, "tcp", "example.invalid:443", lookup, dial)
	if want, _ := short.Deadline(); !deadline.Equal(want) {
		t.Fatal("caller deadline extended")
	}
}

func TestMP4BoxBoundaries(t *testing.T) {
	var b bytes.Buffer
	writeBox(&b, "free", nil)
	b.Write([]byte{0, 0, 0, 1})
	b.WriteString("moov")
	b.Write(binary.BigEndian.AppendUint64(nil, math.MaxInt64))
	if _, ok := readMP4Box(bytes.NewReader(b.Bytes()), 8, int64(b.Len())); ok {
		t.Fatal("overflowing box accepted")
	}
	b.Reset()
	payload := make([]byte, 84)
	payload[0] = 1
	writeBox(&b, "tkhd", payload)
	b.Write(bytes.Repeat([]byte{1}, 12))
	if w, h := probeMP4Dims(bytes.NewReader(b.Bytes()), int64(b.Len())); w != 0 || h != 0 {
		t.Fatal("version 1 dimensions read from next box")
	}
}

func TestWorkerBoundedAndCancelable(t *testing.T) {
	svc := newTestService(t)
	for i := range 9 {
		putLocalTask(t, svc, &ArkTask{ID: fmt.Sprint(i), Account: svc.cfg.Accounts[0].Name, Status: arkStatusRunning,
			CreatedAt: time.Now().Unix(), ExecutionExpiresAfter: 3600, CallbackURL: "https://example.invalid/callback"})
	}
	var calls, active atomic.Int32
	svc.sk.HTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
		active.Add(1)
		defer active.Add(-1)
		calls.Add(1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { svc.arkWorkerTick(ctx); close(done) }()
	if !waitUntil(t, 2*time.Second, func() bool { return active.Load() == 4 }) {
		t.Error("polls did not overlap within bound")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not stop")
	}
	if calls.Load() != 4 || active.Load() != 0 {
		t.Fatalf("calls=%d active=%d", calls.Load(), active.Load())
	}
}

func TestCallbackOutOfOrderAndCancel(t *testing.T) {
	svc := newTestService(t)
	const id = "cb"
	putLocalTask(t, svc, &ArkTask{ID: id, Status: arkStatusRunning, CallbackURL: "https://example.invalid/callback"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	var hits atomic.Int32
	svc.arkHTTP.Transport = localTransport(func(r *http.Request) (*http.Response, error) {
		if hits.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		} else {
			cancel()
			return nil, context.Canceled
		}
		return localResponse(""), nil
	})
	svc.dispatchArkCallback(t.Context(), id, true)
	<-entered
	svc.dispatchArkCallback(t.Context(), id, false)
	if _, _, err := svc.ark.Update(id, func(cur *ArkTask) bool { cur.Status = arkStatusFailed; return true }); err != nil {
		t.Fatal(err)
	}
	svc.dispatchArkCallback(ctx, id, false)
	close(release)
	svc.jobs.Wait()
	cur, _ := svc.ark.Get(id)
	if hits.Load() != 2 || cur.CallbackPushedStatus != arkStatusFailed || cur.CallbackStatus != "failed" || cur.CallbackAttempts != 1 || len(svc.callbackSlots) != 0 {
		t.Fatal("duplicate push, cancellation ignored, or late response overwrote newer callback")
	}
}
