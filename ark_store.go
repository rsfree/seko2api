package main

// ark_store.go — 方舟任务持久化（文件后端）+ 凭证指纹。
//
// 为什么不能只用内存 dict（video-adapter §4 / seedance-protocol-adapter §6.1）：
//   任务记录要求 7 天内 `GET /tasks/{id}` 仍可查；进程重启就 404 = 调用方以为还在跑的任务凭空消失。
//   单机 / 低频场景选文件（JSON，原子 rename + fsync），不引入 Redis / SQLite 依赖。
//
// 文件格式（0600）：{"version":1,"secret":"<base64 32B>","tasks":{id: ArkTask}}
//   - secret：首次启动随机生成，仅用于 API Key 指纹（HMAC-SHA256(secret, key) 前 16 hex），不落明文、不回显；
//   - 指纹：任务与创建它的那把 API Key 绑定；换了钥匙来查 ⇒ 本地 404，绝不发上游请求。
//
// 写错/损坏的库**直接报错**（不静默退回内存）；Load 宽容到只认结构，不因单条脏数据拒绝启动。

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type arkStoreFile struct {
	Version int                 `json:"version"`
	Secret  string              `json:"secret"`
	Tasks   map[string]*ArkTask `json:"tasks"`
}

type arkStore struct {
	mu     sync.Mutex
	path   string
	secret []byte
	tasks  map[string]*ArkTask
}

// OpenArkStore 打开（或首次创建）文件任务库。路径为空 / 文件损坏 → 报错，不静默降级。
func OpenArkStore(path string) (*arkStore, error) {
	if path == "" {
		return nil, fmt.Errorf("task store path is empty")
	}
	s := &arkStore{path: path, tasks: map[string]*ArkTask{}}
	b, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("read task store %s: %w", path, err)
		}
		sec := make([]byte, 32)
		if _, err := rand.Read(sec); err != nil {
			return nil, fmt.Errorf("generate store secret: %w", err)
		}
		s.secret = sec
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create task store dir: %w", err)
		}
		if err := s.persistLocked(); err != nil {
			return nil, err
		}
		return s, nil
	}
	var f arkStoreFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("parse task store %s: %w", path, err)
	}
	sec, err := base64.StdEncoding.DecodeString(f.Secret)
	if err != nil || len(sec) < 16 {
		return nil, fmt.Errorf("task store %s: missing or invalid secret", path)
	}
	s.secret = sec
	if f.Tasks != nil {
		for id, t := range f.Tasks {
			if t == nil || t.ID == "" {
				continue // 宽容：跳过脏记录
			}
			s.tasks[id] = t
		}
	}
	return s, nil
}

// persistLocked 原子落盘：临时文件 → fsync → rename。调用方须持有 s.mu。
func (s *arkStore) persistLocked() error {
	f := arkStoreFile{Version: 1, Secret: base64.StdEncoding.EncodeToString(s.secret), Tasks: s.tasks}
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".ark_tasks-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Fingerprint 是 API Key 的凭证指纹（HMAC-SHA256(secret, key) 前 16 hex）。
// 用 HMAC 而不是裸 sha256：API Key 是低熵可枚举空间，裸哈希等于可离线穷举。
func (s *arkStore) Fingerprint(apiKey string) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte("ark-key-v1:"))
	mac.Write([]byte(apiKey))
	return hex.EncodeToString(mac.Sum(nil))[:16]
}

// ArtifactSig 是产物下载 URL 的路径签名（capability URL：无需 API Key 即可下载，但必须持有签名）。
// 用 HMAC-SHA256(secret, "ark-file-v1:"+id) 前 16 字节（32 hex）；secret 只存在任务库文件里（0600），
// 所以 URL 不可被枚举/伪造；换 key 也改不了签名（签名绑定任务 id，与 API Key 无关）。
func (s *arkStore) ArtifactSig(id string) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte("ark-file-v1:"))
	mac.Write([]byte(id))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

func (s *arkStore) Get(id string) (*ArkTask, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok {
		return nil, false
	}
	return cloneArkTask(t), true
}

// Put 插入或覆盖一条任务（覆盖用于回调簿记等内部更新）。
func (s *arkStore) Put(t *ArkTask) error {
	if t == nil || t.ID == "" {
		return fmt.Errorf("ark store: empty task id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := cloneArkTask(t)
	prev, had := s.tasks[t.ID]
	s.tasks[t.ID] = cp
	if err := s.persistLocked(); err != nil {
		if had {
			s.tasks[t.ID] = prev
		} else {
			delete(s.tasks, t.ID)
		}
		return err
	}
	return nil
}

// Update 原子读-改-写：fn 在副本上修改，返回 true 表示有变化 → 落盘并返回新值。
// fn 在 store 锁内执行，必须快（不做网络 / 不阻塞）。
func (s *arkStore) Update(id string, fn func(cur *ArkTask) bool) (*ArkTask, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.tasks[id]
	if !ok {
		return nil, false, os.ErrNotExist
	}
	cp := cloneArkTask(cur)
	if !fn(cp) {
		return cloneArkTask(cur), false, nil
	}
	s.tasks[id] = cp
	if err := s.persistLocked(); err != nil {
		s.tasks[id] = cur
		return nil, false, err
	}
	return cloneArkTask(cp), true, nil
}

func (s *arkStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.tasks[id]
	if !ok {
		return nil
	}
	delete(s.tasks, id)
	if err := s.persistLocked(); err != nil {
		s.tasks[id] = prev
		return err
	}
	return nil
}

// List 返回全部任务的副本（调用方自行过滤 / 排序）。
func (s *arkStore) List() []*ArkTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*ArkTask, 0, len(s.tasks))
	for _, t := range s.tasks {
		out = append(out, cloneArkTask(t))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	return out
}

func (s *arkStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tasks)
}

const arkIDAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// NewID 生成方舟形状的任务 id：cgt-YYYYMMDDHHMMSS-xxxxx（时间戳按本地时区，与官方示例同形）。
func (s *arkStore) NewID(now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for attempt := 0; attempt < 8; attempt++ {
		var buf [5]byte
		if _, err := rand.Read(buf[:]); err != nil {
			continue
		}
		var sb [5]byte
		for i := range buf {
			sb[i] = arkIDAlphabet[int(buf[i])%len(arkIDAlphabet)]
		}
		id := "cgt-" + now.Format("20060102150405") + "-" + string(sb[:])
		if _, exists := s.tasks[id]; !exists {
			return id
		}
	}
	// 极端兜底：时间戳 + 纳秒尾数
	return fmt.Sprintf("cgt-%s-%05d", now.Format("20060102150405"), now.Nanosecond()%100000)
}
