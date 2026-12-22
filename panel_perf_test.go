package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func statsFixture(t testing.TB, n int) *Service {
	t.Helper()
	tasks := make(map[string]*ArkTask, n)
	for i := range n {
		id := fmt.Sprintf("task-%05d", i)
		tasks[id] = &ArkTask{
			ID: id, CreatedAt: int64(i / 2), Status: arkStatusSucceeded,
			Model: "seko-video-2.0", Prompt: strings.Repeat("画", 250),
			VideoURL: "https://example.invalid/video", ActualPoints: 2,
			StatusHistory: []arkStatusEvent{{Status: arkStatusSucceeded}},
		}
	}
	path := filepath.Join(t.TempDir(), "tasks.json")
	data, err := json.Marshal(arkStoreFile{Version: 1, Secret: base64.StdEncoding.EncodeToString(make([]byte, 32)), Tasks: tasks})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(&Config{TaskStorePath: path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func BenchmarkPanelStats1000(b *testing.B) {
	svc := statsFixture(b, 1000)
	req := httptest.NewRequest("GET", "/v1/stats", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		svc.handlePanelStats(httptest.NewRecorder(), req)
	}
}

func BenchmarkPanelLogFull(b *testing.B) {
	p := newPanelState()
	for range panelLogCap {
		p.recordRequest(reqLogEntry{TS: 1})
	}
	b.ResetTimer()
	for range b.N {
		p.recordRequest(reqLogEntry{TS: 1})
	}
}

func BenchmarkRefInline(b *testing.B) {
	data := make([]byte, 1<<20)
	copy(data, []byte{0xff, 0xd8, 0xff})
	raw, err := json.Marshal("data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data))
	if err != nil {
		b.Fatal(err)
	}
	model := FindModel("seko-nb3")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := parseRefImages(raw, model); err != nil {
			b.Fatal(err)
		}
	}
}
