package main

// ref.go — 参考图（图生图 / 多图生图）输入：解析、下载、物化为画布节点。
//
// Seko NB3 的参考图不是「直接传字节」：实测（2026-12-22）三步链路——
//  1. 上传图片字节：POST /guodong-api/resource/oss/upload（multipart/form-data，字段 file）→ data.path
//  2. 在画布上建 IMAGE 节点：POST /seko-api/seko-canvas/v1/canvas-node
//     body {bizId:"", canvasId, filePath, fileSource:"USER_UPLOAD", nodeType:"IMAGE", storyId:"", refNodeIds:[], prompt:"", visionRatioId:1}
//     → data.nodeId（节点 genType=IMAGE_UPLOAD）
//  3. 正常提交 gen-image，把 refNodeIds 填成上一步的 nodeId 列表
//     → 单张 = 图生图；多张 = 多图参考（站点模型元数据 desc="支持多图参考"、maxReferenceCount=14、maxReferenceImageSizeBytes=7 MiB）
//
// 对外契约（POST /v1/images/generations 的 image 字段）：
//
//	"image": "data:image/jpeg;base64,..."                    单张（图生图）
//	"image": ["data:image/png;base64,...", "https://..."]    多张（多图生图，最多 model.MaxRefs 张）
//
// 每项可以是 data URL、http(s) URL 或裸 base64；只接受 JPEG / PNG / WebP，单张 ≤ 7 MiB。
// 外链下载走 SSRF 守卫（只允许公网地址，DNS 解析后按 IP 直连）。
// 参考图与文生图同价（实测单图/双图 1K 均扣 1 分，deductPoints=1）。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// maxRefImageBytes 单张参考图字节上限，与站点 sky-nano-banana-3 的 maxReferenceImageSizeBytes（7340032）一致。
const maxRefImageBytes = 7 << 20

// refImageInput 是解析后的单张参考图输入（URL 项此时只有 URL，字节在下载时校验）。
type refImageInput struct {
	Index int
	Data  []byte // data URL / 裸 base64 已解码的字节
	URL   string // http(s) 外链
	Ext   string // jpg | png | webp（Data 非空时有效）
	Mime  string // image/jpeg | image/png | image/webp
}

// refImageError 是调用方输入错误（映射为 400 InvalidParameter）。
type refImageError struct{ msg string }

func (e *refImageError) Error() string { return e.msg }

func refErr(format string, a ...any) *refImageError {
	return &refImageError{msg: fmt.Sprintf(format, a...)}
}

// sniffRefImage 按魔数识别 JPEG / PNG / WebP。
func sniffRefImage(b []byte) (ext, mime string, ok bool) {
	switch {
	case len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF:
		return "jpg", "image/jpeg", true
	case len(b) >= 8 && string(b[:8]) == "\x89PNG\r\n\x1a\n":
		return "png", "image/png", true
	case len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "webp", "image/webp", true
	}
	return "", "", false
}

// decodeRefBase64 解标准 base64（容忍换行/空白）；也接受去填充写法。
func decodeRefBase64(s string) ([]byte, error) {
	if strings.ContainsAny(s, " \t\n\r") {
		s = strings.Map(func(r rune) rune {
			switch r {
			case ' ', '\t', '\n', '\r':
				return -1
			}
			return r
		}, s)
	}
	if len(s)%4 == 0 {
		return base64.StdEncoding.DecodeString(s)
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// checkRefBytes 校验字节：非空、非超限、可识别格式；返回规范化的 ext / mime。
func checkRefBytes(index int, b []byte) (ext, mime string, err error) {
	if len(b) == 0 {
		return "", "", refErr("image[%d] is empty", index)
	}
	if len(b) > maxRefImageBytes {
		return "", "", refErr("image[%d] is too large (%d bytes; max %d bytes / 7 MiB)", index, len(b), maxRefImageBytes)
	}
	ext, mime, ok := sniffRefImage(b)
	if !ok {
		return "", "", refErr("image[%d] is not a JPEG/PNG/WebP image", index)
	}
	return ext, mime, nil
}

// parseRefImages 解析请求里的 image 字段：字符串或字符串数组（data URL / http(s) URL / 裸 base64）。
// 未提供返回 (nil, nil)。
func parseRefImages(raw json.RawMessage, m *ModelDef) ([]refImageInput, error) {
	if rawEmpty(raw) {
		return nil, nil
	}
	raw = bytes.TrimSpace(raw)
	var items []json.RawMessage
	if raw[0] == '[' {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, refErr("image must be a string or an array of strings")
		}
	} else {
		items = []json.RawMessage{raw}
	}
	if len(items) == 0 {
		return nil, nil
	}
	if m != nil {
		if m.MaxRefs <= 0 {
			// maxReferenceCount=0 的模型（极致美学系列 / z-image / Seko Image 等）gen-image 不接受参考图 ⇒ 显式 400。
			return nil, refErr("reference images (image field) are not supported by %s", m.Name)
		}
		if len(items) > m.MaxRefs {
			return nil, refErr("too many reference images: %d (max %d for %s)", len(items), m.MaxRefs, m.Name)
		}
	}
	out := make([]refImageInput, 0, len(items))
	for i, it := range items {
		var v string
		if err := json.Unmarshal(it, &v); err != nil {
			return nil, refErr("image[%d] must be a string (data URL, http(s) URL, or base64)", i)
		}
		in, err := parseOneRefImage(i, strings.TrimSpace(v))
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, nil
}

func parseOneRefImage(i int, v string) (refImageInput, error) {
	if v == "" {
		return refImageInput{}, refErr("image[%d] is empty", i)
	}
	// 只折叠协议前缀，避免为整张 base64 图片分配小写副本。
	lower := strings.ToLower(v[:min(len(v), len("https://"))])
	if strings.HasPrefix(lower, "data:") {
		comma := strings.IndexByte(v, ',')
		if comma < 0 {
			return refImageInput{}, refErr("image[%d]: malformed data URL", i)
		}
		meta := strings.ToLower(strings.TrimSpace(v[len("data:"):comma]))
		if !strings.HasSuffix(meta, ";base64") {
			return refImageInput{}, refErr("image[%d]: data URL must be base64-encoded", i)
		}
		switch strings.TrimSuffix(meta, ";base64") {
		case "image/jpeg", "image/jpg":
		case "image/png", "image/webp":
		default:
			return refImageInput{}, refErr("image[%d]: unsupported data URL type %q (JPEG/PNG/WebP only)", i, strings.TrimSuffix(meta, ";base64"))
		}
		b, err := decodeRefBase64(v[comma+1:])
		if err != nil {
			return refImageInput{}, refErr("image[%d]: invalid base64 data", i)
		}
		ext, mime, err := checkRefBytes(i, b)
		if err != nil {
			return refImageInput{}, err
		}
		return refImageInput{Index: i, Data: b, Ext: ext, Mime: mime}, nil
	}
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		if len(v) > 2048 {
			return refImageInput{}, refErr("image[%d]: URL is too long (max 2048 characters)", i)
		}
		return refImageInput{Index: i, URL: v}, nil
	}
	// 裸 base64
	b, err := decodeRefBase64(v)
	if err != nil {
		return refImageInput{}, refErr("image[%d] is not a data URL, http(s) URL, or base64 image", i)
	}
	ext, mime, err := checkRefBytes(i, b)
	if err != nil {
		return refImageInput{}, err
	}
	return refImageInput{Index: i, Data: b, Ext: ext, Mime: mime}, nil
}

// fetchRefImageURL 下载外链参考图（SSRF 守卫：非公网地址拒绝；只读 maxRefImageBytes+1 字节）。
func (svc *Service) fetchRefImageURL(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, refErr("invalid reference image URL")
	}
	req.Header.Set("user-agent", browserUA)
	req.Header.Set("accept", "image/*,*/*;q=0.8")
	resp, err := svc.refHTTP.Do(req)
	if err != nil {
		if errors.Is(err, errArkCallbackBlocked) {
			return nil, refErr("reference image URL resolves to a non-public address")
		}
		return nil, refErr("failed to download reference image URL")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, refErr("reference image URL returned HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxRefImageBytes+1))
	if err != nil {
		return nil, refErr("failed to download reference image URL")
	}
	return b, nil
}

// refUpstreamError 包装参考图物化阶段的上游错误（由 handler 交给 mapUpstreamErr 翻译）。
type refUpstreamError struct {
	stage string
	err   error
}

func (e *refUpstreamError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *refUpstreamError) Unwrap() error { return e.err }

// materializeRefNodes 把参考图逐张上传为 OSS 文件并在画布上建 IMAGE 节点，返回 refNodeIds（顺序与输入一致）。
// 返回 *refImageError 表示调用方输入/外链下载问题；*refUpstreamError 表示上游上传/建节点失败。
func (svc *Service) materializeRefNodes(ctx context.Context, acc *Account, canvasID string, inputs []refImageInput) ([]string, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(inputs))
	for _, in := range inputs {
		data, ext, mime := in.Data, in.Ext, in.Mime
		if in.URL != "" {
			b, err := svc.fetchRefImageURL(ctx, in.URL)
			if err != nil {
				return nil, err
			}
			ext, mime, err = checkRefBytes(in.Index, b)
			if err != nil {
				return nil, err
			}
			data = b
		}
		name := fmt.Sprintf("seko2api-ref-%d-%d.%s", time.Now().Unix(), in.Index+1, ext)
		path, err := svc.sk.UploadImage(ctx, acc, name, mime, data)
		if err != nil {
			return nil, &refUpstreamError{stage: "upload reference image", err: err}
		}
		nodeID, err := svc.sk.CreateRefNode(ctx, acc, canvasID, path)
		if err != nil {
			return nil, &refUpstreamError{stage: "create reference node", err: err}
		}
		ids = append(ids, nodeID)
	}
	return ids, nil
}
