package main

// ark_store_test.go — 文件任务库 / 凭证指纹 / 任务 id 的零成本测试。

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestArkStoreRoundTripAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "ark_tasks.json")
	s, err := OpenArkStore(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	fp1 := s.Fingerprint("k1")
	if len(fp1) != 16 {
		t.Fatalf("fingerprint length = %d, want 16", len(fp1))
	}
	if s.Fingerprint("k1") != fp1 || s.Fingerprint("k2") == fp1 {
		t.Fatalf("fingerprint not stable/distinct")
	}
	// 不是裸 sha256（低熵 key 裸哈希可离线穷举）：16 hex 且不等于 sha256 前缀
	if strings.HasPrefix(sha256Hex("k1"), fp1) {
		t.Fatalf("fingerprint looks like plain sha256")
	}

	task := &ArkTask{ID: "cgt-20261222080000-aaaaa", UpstreamNodeID: "node-1", KeyFingerprint: fp1,
		Model: "seko-video-2.0", Status: arkStatusRunning, CreatedAt: 100, UpdatedAt: 100,
		StatusHistory: []arkStatusEvent{{Status: arkStatusRunning, At: 100}}}
	if err := s.Put(task); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, ok := s.Get(task.ID)
	if !ok || got.UpstreamNodeID != "node-1" {
		t.Fatalf("get after put: %+v %v", got, ok)
	}

	// Update：fn 返回 false → 不算变化
	_, changed, err := s.Update(task.ID, func(cur *ArkTask) bool { return false })
	if err != nil || changed {
		t.Fatalf("no-op update: changed=%v err=%v", changed, err)
	}
	// Update：fn 返回 true → 落盘
	upd, changed, err := s.Update(task.ID, func(cur *ArkTask) bool {
		cur.Status = arkStatusSucceeded
		cur.VideoURL = "https://cdn/v.mp4"
		cur.UpdatedAt = 200
		cur.StatusHistory = append(cur.StatusHistory, arkStatusEvent{Status: arkStatusSucceeded, At: 200})
		return true
	})
	if err != nil || !changed || upd.Status != arkStatusSucceeded {
		t.Fatalf("update: %+v changed=%v err=%v", upd, changed, err)
	}

	// 跨实例可读：新建 store 读同一个文件（= 进程重启）
	s2, err := OpenArkStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if s2.Fingerprint("k1") != fp1 {
		t.Fatalf("fingerprint changed after reopen (secret not persisted)")
	}
	got2, ok := s2.Get(task.ID)
	if !ok || got2.Status != arkStatusSucceeded || got2.VideoURL != "https://cdn/v.mp4" || len(got2.StatusHistory) != 2 {
		t.Fatalf("reopened task wrong: %+v ok=%v", got2, ok)
	}
	if s2.Count() != 1 {
		t.Fatalf("count after reopen = %d", s2.Count())
	}

	// 文件权限 0600
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("task store file mode = %o, want 600", st.Mode().Perm())
	}

	// Delete 后查不到；再 reopen 也不复活
	if err := s2.Delete(task.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok := s2.Get(task.ID); ok {
		t.Fatalf("task still present after delete")
	}
	s3, _ := OpenArkStore(path)
	if _, ok := s3.Get(task.ID); ok {
		t.Fatalf("deleted task resurrected after reopen")
	}
}

func TestArkStoreCorruptFileFailsLoudly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ark_tasks.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenArkStore(path); err == nil {
		t.Fatal("corrupt task store must fail loudly, not silently reset")
	}
	// 结构对上但没有 secret 也报错
	if err := os.WriteFile(path, []byte(`{"version":1,"tasks":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenArkStore(path); err == nil {
		t.Fatal("store without secret must fail")
	}
	if _, err := OpenArkStore(""); err == nil {
		t.Fatal("empty path must fail")
	}
}

func TestArkStoreNewIDShapeAndUniqueness(t *testing.T) {
	s, err := OpenArkStore(filepath.Join(t.TempDir(), "t.json"))
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`^cgt-[0-9]{14}-[a-z0-9]{5}$`)
	seen := map[string]bool{}
	now := time.Date(2026, 12, 22, 8, 0, 0, 0, time.Local)
	for i := 0; i < 200; i++ {
		id := s.NewID(now)
		if !re.MatchString(id) {
			t.Fatalf("id %q does not match cgt-YYYYMMDDHHMMSS-xxxxx", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
	if !strings.HasPrefix(s.NewID(now), "cgt-20261222080000-") {
		t.Fatalf("id timestamp not derived from now")
	}
}

func TestArkStoreListSorted(t *testing.T) {
	s, _ := OpenArkStore(filepath.Join(t.TempDir(), "t.json"))
	_ = s.Put(&ArkTask{ID: "cgt-a", CreatedAt: 100, Status: arkStatusRunning})
	_ = s.Put(&ArkTask{ID: "cgt-b", CreatedAt: 300, Status: arkStatusRunning})
	_ = s.Put(&ArkTask{ID: "cgt-c", CreatedAt: 200, Status: arkStatusRunning})
	list := s.List()
	if len(list) != 3 || list[0].ID != "cgt-b" || list[2].ID != "cgt-a" {
		t.Fatalf("list order wrong: %v %v %v", list[0].ID, list[1].ID, list[2].ID)
	}
	// 返回的是副本：改返回值不影响库内
	list[0].Status = arkStatusFailed
	if got, _ := s.Get("cgt-b"); got.Status != arkStatusRunning {
		t.Fatalf("List returned aliased task (mutation leaked)")
	}
}
