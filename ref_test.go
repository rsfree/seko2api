package main

// ref_test.go — 参考图（图生图 / 多图生图）的零计费测试。
//
// 假上游：fakeSeko（新增 /guodong-api/resource/oss/upload、/seko-api/.../canvas-node、/seko-api/.../canvas-node/gen-image 三个桩）。
// 覆盖：image 字段解析（data URL / http(s) URL / 裸 base64 / 数组 / 各种坏输入）、
// 单图与多图参考的完整链路（上传→建节点→gen-image→轮询→响应）、外链 SSRF 守卫、
// 上游失败映射（上传 500 / 建节点业务码 403）、mask 仍显式 400、请求体超限 413。

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ---- 测试用小图 ----

func tinyJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	img.Set(1, 1, color.RGBA{0, 0, 255, 255})
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return b.Bytes()
}

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 3, 3))
	img.Set(1, 1, color.RGBA{0, 255, 0, 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return b.Bytes()
}

func dataURL(mime string, b []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(b)
}

// newRefImageServer 提供 /img.jpg（tinyJPEG）与 /img.png（tinyPNG）的假图床。
func newRefImageServer(t *testing.T, jpg, pngBytes []byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/img.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpg)
	})
	mux.HandleFunc("/img.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// ---- 解析单测 ----

func TestParseRefImages(t *testing.T) {
	jpg := tinyJPEG(t)
	pngBytes := tinyPNG(t)
	model := FindModel("seko-nb3")

	// 未提供
	for _, raw := range []string{`null`, `""`, `[]`, ``} {
		if in, err := parseRefImages(json.RawMessage(raw), model); err != nil || in != nil {
			t.Fatalf("raw %q: got (%v, %v), want (nil, nil)", raw, in, err)
		}
	}

	// 单张 data URL
	raw, _ := json.Marshal(dataURL("image/jpeg", jpg))
	in, err := parseRefImages(raw, model)
	if err != nil || len(in) != 1 {
		t.Fatalf("single data URL: (%d, %v)", len(in), err)
	}
	if in[0].Ext != "jpg" || in[0].Mime != "image/jpeg" || !bytes.Equal(in[0].Data, jpg) || in[0].URL != "" {
		t.Fatalf("single data URL parsed unexpected: %+v", in[0])
	}

	// 多张混合：data URL（PNG）+ http URL
	raw, _ = json.Marshal([]string{dataURL("image/png", pngBytes), "https://example.com/a.webp"})
	in, err = parseRefImages(raw, model)
	if err != nil || len(in) != 2 {
		t.Fatalf("mixed array: (%d, %v)", len(in), err)
	}
	if in[0].Ext != "png" || in[0].Mime != "image/png" || !bytes.Equal(in[0].Data, pngBytes) {
		t.Fatalf("array[0] unexpected: %+v", in[0])
	}
	if in[1].URL != "https://example.com/a.webp" || in[1].Data != nil {
		t.Fatalf("array[1] unexpected: %+v", in[1])
	}

	// 裸 base64（无 data: 前缀）
	raw, _ = json.Marshal(base64.StdEncoding.EncodeToString(jpg))
	in, err = parseRefImages(raw, model)
	if err != nil || len(in) != 1 || in[0].Ext != "jpg" {
		t.Fatalf("raw base64: (%+v, %v)", in, err)
	}

	// 声明 image/jpg 也接受
	raw, _ = json.Marshal(dataURL("image/jpg", jpg))
	if in, err := parseRefImages(raw, model); err != nil || len(in) != 1 || in[0].Mime != "image/jpeg" {
		t.Fatalf("image/jpg: (%+v, %v)", in, err)
	}

	// ---- 坏输入 ----
	big := append([]byte{0xFF, 0xD8, 0xFF}, make([]byte, maxRefImageBytes)...) // 7MiB+3
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"number", `123`, "image[0] must be a string"},
		{"array with object", `[{"url":"https://x/a.jpg"}]`, "image[0] must be a string"},
		{"empty string", `""`, "is empty"}, // rawEmpty("" ) 视作未提供 → 但数组里的空串要报错
		{"array empty item", `[""]`, "image[0] is empty"},
		{"bad mime", `"data:text/plain;base64,aGVsbG8="`, "unsupported data URL type"},
		{"not base64 data url", `"data:image/jpeg,abc"`, "must be base64-encoded"},
		{"malformed data url", `"data:image/jpeg;base64"`, "malformed data URL"},
		{"invalid base64", `"data:image/jpeg;base64,@@@"`, "invalid base64 data"},
		{"not an image", `"aGVsbG8gd29ybGQ="`, "not a JPEG/PNG/WebP image"},
		{"not base64 at all", `"hello, world!"`, "not a data URL, http(s) URL, or base64 image"},
		{"plain text", `"hello world"`, "not a JPEG/PNG/WebP image"},
		{"too large", `"` + dataURL("image/jpeg", big) + `"`, "too large"},
	}
	for _, c := range cases {
		// 顶层 "" 被 rawEmpty 当作未提供，这条换成数组形式验证空项
		raw := c.raw
		if c.name == "empty string" {
			raw = `[""]`
		}
		_, err := parseRefImages(json.RawMessage(raw), model)
		if err == nil {
			t.Fatalf("%s: expected error, got nil", c.name)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: err = %q, want contains %q", c.name, err.Error(), c.want)
		}
	}

	// 超过 14 张
	items := make([]string, 15)
	for i := range items {
		items[i] = dataURL("image/jpeg", jpg)
	}
	raw, _ = json.Marshal(items)
	if _, err := parseRefImages(raw, model); err == nil || !strings.Contains(err.Error(), "too many reference images: 15 (max 14 for seko-nb3)") {
		t.Fatalf("15 refs err = %v", err)
	}

	// 超过 2048 字符的 URL
	longURL, _ := json.Marshal("https://example.com/" + strings.Repeat("a", 2100))
	if _, err := parseRefImages(longURL, model); err == nil || !strings.Contains(err.Error(), "URL is too long") {
		t.Fatalf("long url err = %v", err)
	}
}

func TestSniffRefImage(t *testing.T) {
	if ext, mime, ok := sniffRefImage(tinyJPEG(t)); !ok || ext != "jpg" || mime != "image/jpeg" {
		t.Fatalf("jpeg sniff = %q %q %v", ext, mime, ok)
	}
	if ext, mime, ok := sniffRefImage(tinyPNG(t)); !ok || ext != "png" || mime != "image/png" {
		t.Fatalf("png sniff = %q %q %v", ext, mime, ok)
	}
	if ext, mime, ok := sniffRefImage([]byte("RIFF\x10\x00\x00\x00WEBPVP8X")); !ok || ext != "webp" || mime != "image/webp" {
		t.Fatalf("webp sniff = %q %q %v", ext, mime, ok)
	}
	for _, bad := range [][]byte{nil, []byte("GIF89a...."), []byte("%PDF-1.7"), []byte("hello world")} {
		if _, _, ok := sniffRefImage(bad); ok {
			t.Fatalf("sniff(%q) should fail", bad)
		}
	}
}

// ---- 生图链路（单图 / 多图） ----

func TestImagesGenerateSingleReference(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	jpg := tinyJPEG(t)
	imgSrv := newRefImageServer(t, jpg, nil)
	f.setDetailWithPoints("GENERATING_COMPLETED", imgSrv.URL+"/img.jpg", 1.0, 1)

	body, _ := json.Marshal(map[string]any{
		"model":           "seko-nb3",
		"prompt":          "turn the shiba into a cat wearing sunglasses",
		"size":            "16:9",
		"response_format": "url",
		"image":           dataURL("image/jpeg", jpg),
	})
	rec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", string(body), panelTestKeyA, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp imageGenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode resp: %v body=%s", err, rec.Body.String())
	}
	if len(resp.Data) != 1 || resp.Data[0].URL != imgSrv.URL+"/img.jpg" {
		t.Fatalf("resp data unexpected: %+v", resp.Data)
	}
	if resp.Usage.GeneratedImages != 1 || resp.Usage.Points != 1 {
		t.Fatalf("resp usage unexpected: %+v", resp.Usage)
	}
	if resp.Size != "2x2" {
		t.Fatalf("resp size = %q, want 2x2 (from probeDims on tiny jpeg)", resp.Size)
	}

	// 上游调用序列：上传 1 次 → 建节点 1 次 → gen-image 1 次
	ups := f.uploadsCopy()
	if len(ups) != 1 {
		t.Fatalf("uploads = %d, want 1", len(ups))
	}
	if ups[0].ContentType != "image/jpeg" || !bytes.Equal(ups[0].Data, jpg) || ups[0].Size != len(jpg) {
		t.Fatalf("upload payload unexpected: ct=%q size=%d name=%q", ups[0].ContentType, ups[0].Size, ups[0].Filename)
	}
	if !strings.HasPrefix(ups[0].Filename, "seko2api-ref-") || !strings.HasSuffix(ups[0].Filename, ".jpg") {
		t.Fatalf("upload filename = %q", ups[0].Filename)
	}
	if n := f.callCount(http.MethodPost, "/guodong-api/resource/oss/upload"); n != 1 {
		t.Fatalf("upload calls = %d", n)
	}
	if n := f.callCount(http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node"); n != 1 {
		t.Fatalf("node-create calls = %d", n)
	}
	if n := f.callCount(http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node/gen-image"); n != 1 {
		t.Fatalf("gen-image calls = %d", n)
	}
}

func TestImagesGenerateMultiReference(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	jpg := tinyJPEG(t)
	pngBytes := tinyPNG(t)
	imgSrv := newRefImageServer(t, jpg, pngBytes)
	// 测试里允许外链指向本机 httptest（生产默认走 SSRF 守卫客户端，见 TestRefImageSSRFBlocked）
	svc.refHTTP = imgSrv.Client()
	f.setDetailWithPoints("GENERATING_COMPLETED", imgSrv.URL+"/img.jpg", 1.0, 1)

	body, _ := json.Marshal(map[string]any{
		"model":  "seko-nb3",
		"prompt": "put the cat from image 1 next to the latte from image 2",
		"size":   "1:1",
		"image":  []string{dataURL("image/png", pngBytes), imgSrv.URL + "/img.jpg"},
	})
	rec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", string(body), panelTestKeyA, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	ups := f.uploadsCopy()
	if len(ups) != 2 {
		t.Fatalf("uploads = %d, want 2", len(ups))
	}
	if ups[0].ContentType != "image/png" || !bytes.Equal(ups[0].Data, pngBytes) || !strings.HasSuffix(ups[0].Filename, ".png") {
		t.Fatalf("upload[0] unexpected: ct=%q name=%q", ups[0].ContentType, ups[0].Filename)
	}
	if ups[1].ContentType != "image/jpeg" || !bytes.Equal(ups[1].Data, jpg) || !strings.HasSuffix(ups[1].Filename, ".jpg") {
		t.Fatalf("upload[1] unexpected: ct=%q name=%q", ups[1].ContentType, ups[1].Filename)
	}
	if n := f.callCount(http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node"); n != 2 {
		t.Fatalf("node-create calls = %d, want 2", n)
	}
	if n := f.callCount(http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node/gen-image"); n != 1 {
		t.Fatalf("gen-image calls = %d, want 1", n)
	}
}

func TestRefImageInputErrorsHTTP(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	jpg := tinyJPEG(t)

	cases := []struct {
		name string
		body string
		code int
		want string
	}{
		{"mask unsupported", `{"model":"seko-nb3","prompt":"a cat walking","mask":"data:image/png;base64,AAAA"}`, 400, "mask is not supported by seko-nb3"},
		{"bad image type", `{"model":"seko-nb3","prompt":"a cat walking","image":123}`, 400, "image[0] must be a string"},
		{"not an image", `{"model":"seko-nb3","prompt":"a cat walking","image":"aGVsbG8gd29ybGQ="}`, 400, "not a JPEG/PNG/WebP image"},
		{"too many", func() string {
			items := make([]string, 15)
			for i := range items {
				items[i] = dataURL("image/jpeg", jpg)
			}
			b, _ := json.Marshal(map[string]any{"model": "seko-nb3", "prompt": "a cat walking", "image": items})
			return string(b)
		}(), 400, "too many reference images: 15 (max 14 for seko-nb3)"},
		{"not json", `not-json`, 400, "request body must be a JSON object"},
	}
	for _, c := range cases {
		rec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", c.body, panelTestKeyA, nil)
		if rec.Code != c.code {
			t.Fatalf("%s: status = %d, want %d body=%s", c.name, rec.Code, c.code, rec.Body.String())
		}
		var env struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		if env.Error.Code != codeInvalidParameter || !strings.Contains(env.Error.Message, c.want) {
			t.Fatalf("%s: error = %+v, want message containing %q", c.name, env.Error, c.want)
		}
	}
	if n := f.callCount(http.MethodPost, "/guodong-api/resource/oss/upload"); n != 0 {
		t.Fatalf("uploads should not happen for rejected inputs, got %d", n)
	}
}

func TestRefImageSSRFBlocked(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f) // 默认 refHTTP：SSRF 守卫（只允许公网地址）
	body := `{"model":"seko-nb3","prompt":"a cat walking","image":"http://127.0.0.1:9/x.jpg"}`
	rec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", body, panelTestKeyA, nil)
	if rec.Code != 400 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "reference image URL resolves to a non-public address") {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if len(f.uploadsCopy()) != 0 || f.callCount(http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node/gen-image") != 0 {
		t.Fatalf("blocked URL must not reach upload/gen-image")
	}
}

func TestRefImageURLHTTPError(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	imgSrv := newRefImageServer(t, tinyJPEG(t), nil)
	svc.refHTTP = imgSrv.Client()
	body := `{"model":"seko-nb3","prompt":"a cat walking","image":"` + imgSrv.URL + `/missing.jpg"}`
	rec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", body, panelTestKeyA, nil)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "reference image URL returned HTTP 404") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(f.uploadsCopy()) != 0 {
		t.Fatalf("404 reference should not be uploaded")
	}
}

func TestRefImageUpstreamFailures(t *testing.T) {
	t.Run("upload 500 maps to 502", func(t *testing.T) {
		f := newFakeSeko(t)
		svc := newPanelSvc(t, f)
		f.setUploadResponse(500, "boom")
		jpg := tinyJPEG(t)
		body, _ := json.Marshal(map[string]any{"model": "seko-nb3", "prompt": "a cat walking", "image": dataURL("image/jpeg", jpg)})
		rec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", string(body), panelTestKeyA, nil)
		if rec.Code != 502 || !strings.Contains(rec.Body.String(), "upstream service error") {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if n := f.callCount(http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node"); n != 0 {
			t.Fatalf("node-create calls = %d, want 0", n)
		}
		if n := f.callCount(http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node/gen-image"); n != 0 {
			t.Fatalf("gen-image calls = %d, want 0", n)
		}
	})

	t.Run("node create biz 403 maps to 502", func(t *testing.T) {
		f := newFakeSeko(t)
		svc := newPanelSvc(t, f)
		f.setNodeCreateResponse(200, `{"code":403,"msg":"没有权限"}`)
		jpg := tinyJPEG(t)
		body, _ := json.Marshal(map[string]any{"model": "seko-nb3", "prompt": "a cat walking", "image": dataURL("image/jpeg", jpg)})
		rec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", string(body), panelTestKeyA, nil)
		if rec.Code != 502 || !strings.Contains(rec.Body.String(), "upstream account is not permitted") {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if rec.Body.String() == "" || strings.Contains(rec.Body.String(), "没有权限") {
			t.Fatalf("upstream raw message must not leak: %s", rec.Body.String())
		}
		if n := f.callCount(http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node/gen-image"); n != 0 {
			t.Fatalf("gen-image calls = %d, want 0", n)
		}
	})
}

func TestImagesRequestBodyTooLarge(t *testing.T) {
	f := newFakeSeko(t)
	svc := newPanelSvc(t, f)
	// > 24 MiB 的 JSON 体（拿合法前缀凑长度）
	body := `{"model":"seko-nb3","prompt":"a cat walking","padding":"` + strings.Repeat("a", maxImageGenBodyBytes+16) + `"}`
	rec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", body, panelTestKeyA, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 body=%s", rec.Code, rec.Body.String()[:200])
	}
	if !strings.Contains(rec.Body.String(), fmt.Sprintf("request body too large (limit %d MiB)", maxImageGenBodyBytes>>20)) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

// ---- 大 C2PA 头下的宽高解析（多图参考产物的 JPEG 头部可达 100KB+） ----

func appendJPEGSeg(b *bytes.Buffer, marker byte, payload []byte) {
	n := len(payload) + 2
	b.Write([]byte{0xFF, marker, byte(n >> 8), byte(n)})
	b.Write(payload)
}

func TestImageDimsSkipsLargeC2PASegments(t *testing.T) {
	var b bytes.Buffer
	b.Write([]byte{0xFF, 0xD8})
	appendJPEGSeg(&b, 0xE0, make([]byte, 14))    // APP0（len=16）
	appendJPEGSeg(&b, 0xEB, make([]byte, 65016)) // APP11/C2PA 第一段（len=65018）
	appendJPEGSeg(&b, 0xEB, make([]byte, 37504)) // APP11/C2PA 第二段（len=37506）→ SOF 落在 102KB 处
	appendJPEGSeg(&b, 0xC0, []byte{8, 0x02, 0xF4, 0x05, 0x40, 3, 1, 0x22, 0, 2, 0x11, 1, 3, 0x11, 1})
	b.Write([]byte{0xFF, 0xD9})

	all := b.Bytes()
	if w, h, ok := imageDims(all); !ok || w != 1344 || h != 756 {
		t.Fatalf("imageDims = (%d, %d, %v), want (1344, 756, true)", w, h, ok)
	}
	// 旧的 64KiB 窗口确实解析不到（复现「多图参考响应缺 size」的根因）
	if _, _, ok := imageDims(all[:64<<10]); ok {
		t.Fatalf("expected 64KiB prefix to be insufficient for large C2PA header")
	}
	if dimsProbeBytes < len(all) {
		t.Fatalf("dimsProbeBytes=%d must cover %d-byte header", dimsProbeBytes, len(all))
	}
}
