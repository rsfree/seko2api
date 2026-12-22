package main

// artifact.go — 产物转存（v0.4）：把上游 video_url 的 mp4 抓回本地，用带签名的自有 URL 交付。
//
// 为什么：方舟契约里 content.video_url 是**临时载体**（官方 24h 失效），而 Seko 直链
// （seko-resource.sensetime.com/...mp4，实测 Cache-Control max-age=7776000、无签名参数）寿命无承诺、
// 且域名属于上游。转存后：
//   - content.video_url = {base}/files/{taskId}/{sig}/video.mp4 —— 对外域名稳定、不暴露上游主机；
//   - {sig} = HMAC-SHA256(store.secret, "ark-file-v1:"+taskId) 前 32 hex：capability URL，
//     播放器/客户端无需带 API Key 即可下载，但无法枚举或伪造（secret 只在 0600 任务库里）；
//   - 抓取失败不改变任务状态（仍是 succeeded，video_url 兜底上游直链），后续 GET / 协调器会重试，
//     最多 arkArtifactMaxAttempts 次；成功后落盘记录 sha256 / 字节数。
//
// 校验：HTTP 200 + 非空 + ≤ artifact_max_mb + 头部像 ISO-BMFF（offset 4 为 ftyp/moov/mdat/free/skip/wide），
// 防止把上游错误页当视频存下来。写盘走 临时文件 → fsync → rename（原子），权限 0600、目录 0700。

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	arkArtifactMaxAttempts = 5
	arkArtifactVideoName   = "video.mp4"
)

// artifactPath 是任务产物在本地磁盘的路径（id 来自任务库的 key，不含路径分隔符）。
func (svc *Service) artifactPath(id string) string {
	return filepath.Join(svc.cfg.ArtifactDir, id+".mp4")
}

// requestBaseURL 取创建请求的对外基址（scheme://host）：优先 X-Forwarded-Proto（反向代理），
// 其次 r.TLS，最后 http。
func requestBaseURL(r *http.Request) string {
	if r == nil || r.Host == "" {
		return ""
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if xf := r.Header.Get("X-Forwarded-Proto"); xf != "" {
		if i := strings.IndexByte(xf, ','); i >= 0 {
			xf = xf[:i]
		}
		switch v := strings.ToLower(strings.TrimSpace(xf)); v {
		case "http", "https":
			scheme = v
		}
	}
	return scheme + "://" + r.Host
}

// publicBaseAtCreate：配置的 artifact_base_url 优先；否则用创建请求的 scheme+host。
func (svc *Service) publicBaseAtCreate(r *http.Request) string {
	if b := strings.TrimRight(strings.TrimSpace(svc.cfg.ArtifactBaseURL), "/"); b != "" {
		return b
	}
	return strings.TrimRight(requestBaseURL(r), "/")
}

// artifactURLFor 给任务拼带签名的下载 URL；拿不到基址时返回空串（调用方应视为转存不可用）。
func (svc *Service) artifactURLFor(t *ArkTask) string {
	base := strings.TrimRight(strings.TrimSpace(svc.cfg.ArtifactBaseURL), "/")
	if base == "" {
		base = strings.TrimRight(t.PublicBase, "/")
	}
	if base == "" {
		return ""
	}
	return base + "/files/" + t.ID + "/" + svc.ark.ArtifactSig(t.ID) + "/" + arkArtifactVideoName
}

// tryStoreArkArtifact 尝试把任务的上游 mp4 转存到本地。返回最新记录（任何失败都不改任务状态）。
// 并发安全：同一任务同一时刻只有一个下载在跑（其余调用直接读当前记录返回）。
func (svc *Service) tryStoreArkArtifact(id string) *ArkTask {
	t0, ok := svc.ark.Get(id)
	if !ok {
		return nil
	}
	if !svc.cfg.ArtifactEnabled() || t0.Status != arkStatusSucceeded || t0.ArchivedURL != "" ||
		t0.VideoURL == "" || t0.ArtifactAttempts >= arkArtifactMaxAttempts {
		return t0
	}
	archiveURL := svc.artifactURLFor(t0)
	if archiveURL == "" {
		return t0 // 没有对外基址：不做无意义的下载（下次带基址的请求再试）
	}

	svc.artifactMu.Lock()
	if svc.artifactBusy == nil {
		svc.artifactBusy = map[string]bool{}
	}
	if svc.artifactBusy[id] {
		svc.artifactMu.Unlock()
		return t0
	}
	svc.artifactBusy[id] = true
	svc.artifactMu.Unlock()
	defer func() {
		svc.artifactMu.Lock()
		delete(svc.artifactBusy, id)
		svc.artifactMu.Unlock()
	}()

	meta, err := svc.storeArkArtifact(id, t0.VideoURL)
	now := time.Now().Unix()
	if err != nil {
		log.Printf("ark artifact: store failed id=%s err=%v", id, err)
		updated, _, _ := svc.ark.Update(id, func(cur *ArkTask) bool {
			if cur.Status != arkStatusSucceeded || cur.ArchivedURL != "" {
				return false
			}
			cur.ArtifactAttempts++
			cur.ArtifactLastError = truncateRunes(err.Error(), 200)
			return true
		})
		if updated == nil {
			return t0
		}
		return updated
	}

	updated, _, uerr := svc.ark.Update(id, func(cur *ArkTask) bool {
		if cur.Status != arkStatusSucceeded || cur.ArchivedURL != "" {
			return false
		}
		cur.ArtifactAttempts++
		cur.ArchivedURL = archiveURL
		cur.ArtifactBytes = meta.Size
		cur.ArtifactSHA256 = meta.SHA256
		cur.ArtifactWidth = meta.Width
		cur.ArtifactHeight = meta.Height
		cur.ArtifactStoredAt = now
		cur.ArtifactLastError = ""
		return true
	})
	if uerr != nil || updated == nil {
		log.Printf("ark artifact: record update failed id=%s err=%v", id, uerr)
		if updated == nil {
			return t0
		}
	}
	log.Printf("ark artifact: stored id=%s bytes=%d sha256=%s url=%s", id, meta.Size, meta.SHA256[:12], archiveURL)
	return updated
}

type arkArtifactMeta struct {
	Size   int64
	SHA256 string
	Width  int // 实测显示宽（mp4 tkhd；解析失败为 0）
	Height int
}

// storeArkArtifact 下载 + 校验 + 原子落盘到 artifactPath(id)。
func (svc *Service) storeArkArtifact(id, rawURL string) (*arkArtifactMeta, error) {
	ctx, cancel := context.WithTimeout(context.Background(), svc.cfg.ArtifactFetchTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("bad artifact url: %w", err)
	}
	req.Header.Set("User-Agent", "seko2api/"+serviceVersion)
	client := svc.artifactHTTP
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch artifact: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch artifact: upstream http %d", resp.StatusCode)
	}
	if err := os.MkdirAll(svc.cfg.ArtifactDir, 0o700); err != nil {
		return nil, fmt.Errorf("create artifact dir: %w", err)
	}
	tmp, err := os.CreateTemp(svc.cfg.ArtifactDir, ".ark-artifact-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("create temp artifact: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	max := svc.cfg.ArtifactMaxBytes()
	if max <= 0 {
		max = 512 << 20
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, max+1))
	if copyErr != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("copy artifact: %w", copyErr)
	}
	if n == 0 {
		_ = tmp.Close()
		return nil, errors.New("empty artifact body")
	}
	if n > max {
		_ = tmp.Close()
		return nil, fmt.Errorf("artifact exceeds size limit (%d MB)", svc.cfg.ArtifactMaxMB)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("rewind artifact: %w", err)
	}
	var head [12]byte
	hn, _ := io.ReadFull(tmp, head[:])
	if hn < len(head) || !isISOBaseMediaHead(head[:]) {
		_ = tmp.Close()
		return nil, errors.New("artifact is not an mp4 (unexpected file header)")
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("sync artifact: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("close artifact: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return nil, fmt.Errorf("chmod artifact: %w", err)
	}
	if err := os.Rename(tmpName, svc.artifactPath(id)); err != nil {
		return nil, fmt.Errorf("rename artifact: %w", err)
	}
	cleanup = false
	meta := &arkArtifactMeta{Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}
	if f, ferr := os.Open(svc.artifactPath(id)); ferr == nil {
		meta.Width, meta.Height = probeMP4Dims(f, n)
		_ = f.Close()
	}
	return meta, nil
}

// ---- mp4 宽高探测（给 usage token 估算提供实测像素） ----

// probeMP4Dims 从 mp4 的 moov → trak → tkhd 里读**显示宽高**（16.16 定点数，取整）。
// 只认 ISO-BMFF 的标准嵌套（moov/trak 容器，tkhd 叶子），不扫字符串（避免误命中）。
// 任一环节不合法（截断/非标准/没找到）返回 0, 0 —— 调用方视为「无实测像素」，不猜。
func probeMP4Dims(r io.ReaderAt, size int64) (int, int) {
	if r == nil || size < 8 {
		return 0, 0
	}
	return findMP4TkhdDims(r, 0, size, 0)
}

func findMP4TkhdDims(r io.ReaderAt, start, end int64, depth int) (int, int) {
	if depth > 4 {
		return 0, 0
	}
	for off := start; off+8 <= end; {
		b, ok := readMP4Box(r, off, end)
		if !ok {
			return 0, 0
		}
		switch b.typ {
		case "tkhd":
			// 音轨的 tkhd 宽高为 0：跳过，继续找视频轨（后面还有 trak）。
			if w, h := parseMP4Tkhd(r, b); w > 0 && h > 0 {
				return w, h
			}
		case "moov", "trak":
			if w, h := findMP4TkhdDims(r, b.off+b.hdr, b.off+b.size, depth+1); w > 0 && h > 0 {
				return w, h
			}
		}
		off = b.off + b.size
	}
	return 0, 0
}

type mp4Box struct {
	typ  string
	off  int64 // box 起点（含头）
	size int64 // 整盒大小（含头）
	hdr  int64 // 头长度（8 或 16）
}

func readMP4Box(r io.ReaderAt, off, end int64) (mp4Box, bool) {
	if off+8 > end {
		return mp4Box{}, false
	}
	var h [16]byte
	if _, err := r.ReadAt(h[:8], off); err != nil {
		return mp4Box{}, false
	}
	sz := int64(uint32(h[0])<<24 | uint32(h[1])<<16 | uint32(h[2])<<8 | uint32(h[3]))
	typ := string(h[4:8])
	hdr := int64(8)
	switch sz {
	case 0: // 延伸到文件尾
		sz = end - off
	case 1: // 64 位 largesize
		if off+16 > end {
			return mp4Box{}, false
		}
		if _, err := r.ReadAt(h[8:16], off+8); err != nil {
			return mp4Box{}, false
		}
		var ls uint64
		for _, c := range h[8:16] {
			ls = ls<<8 | uint64(c)
		}
		sz = int64(ls)
		hdr = 16
	}
	if sz < hdr || off+sz > end {
		return mp4Box{}, false
	}
	return mp4Box{typ: typ, off: off, size: sz, hdr: hdr}, true
}

// parseMP4Tkhd 读 tkhd 的 width/height：v0 在载荷偏移 76..84，v1 在 88..96（16.16 定点，取高 16 位）。
func parseMP4Tkhd(r io.ReaderAt, b mp4Box) (int, int) {
	payload := b.size - b.hdr
	if payload < 84 {
		return 0, 0
	}
	var buf [96]byte
	n, _ := r.ReadAt(buf[:], b.off+b.hdr)
	wOff := 76
	if buf[0] == 1 {
		wOff = 88
	}
	if wOff+8 > n {
		return 0, 0
	}
	u32 := func(p []byte) uint32 { return uint32(p[0])<<24 | uint32(p[1])<<16 | uint32(p[2])<<8 | uint32(p[3]) }
	w := int(u32(buf[wOff:wOff+4]) >> 16)
	h := int(u32(buf[wOff+4:wOff+8]) >> 16)
	return w, h
}

// isISOBaseMediaHead：ISO-BMFF 文件 offset 4..8 是 box 类型（常见首 box：ftyp/moov/mdat/free/skip/wide）。
func isISOBaseMediaHead(b []byte) bool {
	if len(b) < 8 {
		return false
	}
	switch string(b[4:8]) {
	case "ftyp", "moov", "mdat", "free", "skip", "wide":
		return true
	}
	return false
}

// removeArkArtifact 删除本地产物文件（任务记录被 DELETE 时调用）。
func (svc *Service) removeArkArtifact(id string) {
	if !svc.cfg.ArtifactEnabled() {
		return
	}
	if err := os.Remove(svc.artifactPath(id)); err != nil && !os.IsNotExist(err) {
		log.Printf("ark artifact: remove failed id=%s err=%v", id, err)
	}
}

// handleArkFile — GET /files/{id}/{sig}/video.mp4（公开能力 URL：不查 API Key，只验路径签名）。
// 签名不对 / 任务不存在 / 未转存 → 一律 404（不区分原因，不泄露任务是否存在）。
func (svc *Service) handleArkFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sig := r.PathValue("sig")
	name := r.PathValue("name")
	want := svc.ark.ArtifactSig(id)
	if name != arkArtifactVideoName || subtle.ConstantTimeCompare([]byte(sig), []byte(want)) != 1 {
		http.NotFound(w, r)
		return
	}
	t, ok := svc.ark.Get(id)
	if !ok || t.Status != arkStatusSucceeded || t.ArchivedURL == "" {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(svc.artifactPath(id))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Disposition", `inline; filename="`+id+`.mp4"`)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	if t.ArtifactSHA256 != "" {
		w.Header().Set("ETag", `"`+t.ArtifactSHA256+`"`)
	}
	http.ServeContent(w, r, id+".mp4", st.ModTime(), f)
}

// truncateRunes 截断到 n 个字符（日志/记录里的错误信息）。
func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
