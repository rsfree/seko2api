package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStoreReadsDuringUpdate(t *testing.T) {
	s := newTestService(t).ark
	task := &ArkTask{ID: "a", Status: arkStatusRunning, StatusHistory: []arkStatusEvent{{Status: arkStatusRunning}}}
	if err := s.Put(task); err != nil {
		t.Fatal(err)
	}
	task.StatusHistory[0].Status = "changed"
	entered, resume := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, _, err := s.Update("a", func(cur *ArkTask) bool {
			cur.Status = arkStatusFailed
			cur.Error = &arkTaskError{Code: "failed"}
			cur.StatusHistory[0].Status = arkStatusFailed
			close(entered)
			<-resume
			return true
		})
		done <- err
	}()
	<-entered
	read := make(chan bool, 1)
	go func() {
		got, ok := s.Get("a")
		read <- ok && got.Status == arkStatusRunning && s.Count() == 1 && s.List()[0].StatusHistory[0].Status == arkStatusRunning
	}()
	select {
	case ok := <-read:
		if !ok {
			t.Error("uncommitted state visible")
		}
	case <-time.After(2 * time.Second):
		t.Error("reader blocked by writer")
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	list := s.List()
	list[0].Error.Code = "changed"
	list[0].StatusHistory[0].Status = "changed"
	got, _ := s.Get("a")
	if got.Error.Code != "failed" || got.StatusHistory[0].Status != arkStatusFailed {
		t.Fatal("published task aliased by List")
	}
}

func TestStoreFailedWritesStayPrivate(t *testing.T) {
	s := newTestService(t).ark
	if err := s.Put(&ArkTask{ID: "a", Status: arkStatusRunning}); err != nil {
		t.Fatal(err)
	}
	path := s.path
	s.path = filepath.Dir(path) // rename 到目录必失败
	if err := s.Put(&ArkTask{ID: "b"}); err == nil {
		t.Fatal("put succeeded")
	}
	if _, changed, err := s.Update("a", func(cur *ArkTask) bool { cur.Status = arkStatusFailed; return true }); err == nil || changed {
		t.Fatal("update succeeded")
	}
	if err := s.Delete("a"); err == nil {
		t.Fatal("delete succeeded")
	}
	reopened, err := OpenArkStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, store := range []*arkStore{s, reopened} {
		got, ok := store.Get("a")
		if !ok || got.Status != arkStatusRunning || store.Count() != 1 {
			t.Fatal("failed write changed store")
		}
	}
}

func TestStoreSerializesWriters(t *testing.T) {
	s := newTestService(t).ark
	if err := s.Put(&ArkTask{ID: "a"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			updated, _, err := s.Update("a", func(cur *ArkTask) bool { cur.Priority++; return true })
			if err != nil {
				t.Error(err)
				return
			}
			updated.Priority = -1
			_ = s.List()
		})
	}
	wg.Wait()
	reopened, err := OpenArkStore(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := reopened.Get("a"); got.Priority != 16 || s.List()[0].Priority != 16 {
		t.Fatal("lost concurrent update")
	}
}

func TestStoreCreateCollision(t *testing.T) {
	s := newTestService(t).ark
	const id = "same"
	results := make(chan error, 8)
	for i := range cap(results) {
		go func() { results <- s.Create(&ArkTask{ID: id, Prompt: fmt.Sprint(i)}) }()
	}
	wins := 0
	for range cap(results) {
		switch err := <-results; err {
		case nil:
			wins++
		case errArkTaskExists:
		default:
			t.Fatalf("unexpected create error: %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("successful creates: %d", wins)
	}
	winner, _ := s.Get(id)
	second := &ArkTask{ID: id, Prompt: "retry"}
	if err := s.createWithRetry(second); err != nil || !arkIDRe.MatchString(second.ID) {
		t.Fatalf("failed to assign another ID: %v", err)
	}
	reopened, err := OpenArkStore(s.path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reopened.Get(id)
	if !ok || got.Prompt != winner.Prompt || reopened.Count() != 2 {
		t.Fatal("collision replaced original record")
	}
	second.ID = id
	if err := reopened.Put(second); err != nil {
		t.Fatal(err)
	}
	if got, _ := reopened.Get(id); got.Prompt != "retry" {
		t.Fatal("Put no longer overwrites")
	}
}

func TestStatsFullTotalsAndBoundedViews(t *testing.T) {
	svc := statsFixture(t, 202)
	for i := range 101 {
		id := fmt.Sprintf("video-%03d", i)
		svc.videos[id] = &videoTask{ID: id, CreatedAt: int64(i)}
	}
	svc.panel.recordImage(imageGenRecord{TS: 101, URL: "https://example.invalid/img"})
	rec := httptest.NewRecorder()
	svc.handlePanelStats(rec, httptest.NewRequest("GET", "/v1/stats", nil))
	var stats panelStats
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.TasksTotal != 303 || stats.Usage.TaskTotal != 303 || stats.Usage.PointsActualVideo != 404 ||
		stats.ArtifactsTotal != 203 || len(stats.Tasks) != panelTaskCap || len(stats.Artifacts) != panelArtifactCap {
		t.Fatal("display limits affected full totals")
	}
	if stats.Tasks[0].ID != "video-100" || stats.Tasks[1].ID != "task-00201" || stats.Tasks[99].ID != "video-067" ||
		stats.Artifacts[0].ID != "img-1" || stats.Artifacts[99].ID != "task-00103" {
		t.Fatal("wrong ordering at view boundaries")
	}
}

func TestPanelHistoryWrapAndLogRedaction(t *testing.T) {
	p := newPanelState()
	const count = panelLogCap*2 + 17
	for range count {
		p.recordRequest(reqLogEntry{})
		p.recordImage(imageGenRecord{})
	}
	logs, images := p.logsCopy(), p.imagesCopy()
	if len(logs) != panelLogCap || len(images) != panelImageCap {
		t.Fatal("history grew beyond caps")
	}
	for i, entry := range logs {
		if entry.Seq != int64(count-panelLogCap+1+i) {
			t.Fatalf("log order at %d", i)
		}
	}
	for i, img := range images {
		if img.ID != int64(count-i) {
			t.Fatalf("image order at %d", i)
		}
	}
	svc := newTestService(t)
	panelGet(t, svc, "/files/id/private-part")
	if strings.Contains(svc.panel.logsCopy()[0].Endpoint, "private-part") {
		t.Fatal("unmatched file path leaked into logs")
	}
}
