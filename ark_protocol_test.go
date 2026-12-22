package main

// ark_protocol_test.go — 方舟协议转换层的零成本测试（纯函数，不发任何请求、不花积分）。

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const (
	arkMinimalBody = `{"model":"seko-video-2.0","content":[{"type":"text","text":"a cat running in the snow"}]}`
	arkGoodPrompt  = "一只橘猫在雪夜木屋窗台上打哈欠，暖黄灯光，窗外飘雪，镜头缓慢推近"
)

func mustParseArk(t *testing.T, body string) *arkCreatePlan {
	t.Helper()
	plan, aerr := parseArkCreate([]byte(body))
	if aerr != nil {
		t.Fatalf("parseArkCreate(%s) unexpected error: %+v", body, aerr)
	}
	return plan
}

func TestParseArkCreateDefaultsAndMapping(t *testing.T) {
	plan := mustParseArk(t, arkMinimalBody)
	if plan.RequestedModel != "seko-video-2.0" || plan.Model == nil || plan.Model.Upstream != "Seko-2-0-r2v" {
		t.Fatalf("model mapping wrong: %+v", plan)
	}
	if plan.Resolution.Name != "720p" || plan.Resolution.Type != 1 {
		t.Fatalf("default resolution = %+v, want 720p/type 1", plan.Resolution)
	}
	if plan.Ratio.Name != "16:9" || plan.Ratio.ID != 1 {
		t.Fatalf("default ratio = %+v, want 16:9/id 1", plan.Ratio)
	}
	if plan.Duration != 5 {
		t.Fatalf("default duration = %d, want 5", plan.Duration)
	}
	if plan.ExecutionExpiresAfter != 172800 {
		t.Fatalf("default execution_expires_after = %d, want 172800", plan.ExecutionExpiresAfter)
	}
	if plan.Points() != 10 {
		t.Fatalf("720p·5s points = %d, want 10", plan.Points())
	}

	up := plan.UpstreamRequest("canvas-123")
	if up.ResolutionType != 1 || up.VisionRatioID != 1 || up.SelectedVideoDuration != 5 {
		t.Fatalf("upstream numeric mapping wrong: %+v", up)
	}
	if up.VideoModel != "Seko-2-0-r2v" || up.CanvasID != "canvas-123" {
		t.Fatalf("upstream model/canvas wrong: %+v", up)
	}
	if up.VideoPrompt != plan.Prompt || up.ProcessedPrompt != plan.Prompt {
		t.Fatalf("videoPrompt/processedPrompt must equal the normalized prompt: %q / %q", up.VideoPrompt, up.ProcessedPrompt)
	}
	if up.ReferenceNodes == nil || len(up.ReferenceNodes) != 0 {
		t.Fatalf("referenceNodes must be an empty array, got %#v", up.ReferenceNodes)
	}
	// 序列化后字段名逐字与实测一致（上游请求体字段名：videoPrompt / processedPrompt / selectedVideoDuration …）
	b, _ := json.Marshal(up)
	for _, key := range []string{`"referenceNodes":[]`, `"resolutionType":1`, `"selectedVideoDuration":5`, `"videoModel":"Seko-2-0-r2v"`, `"videoPrompt":`, `"processedPrompt":`, `"visionRatioId":1`, `"canvasId":"canvas-123"`} {
		if !strings.Contains(string(b), key) {
			t.Fatalf("upstream payload missing %s: %s", key, b)
		}
	}
}

func TestParseArkCreateRatioAndResolutionMatrix(t *testing.T) {
	// 比例 → visionRatioId（与 settings.visionRatios 一致）
	ratioCases := map[string]int{"16:9": 1, "9:16": 2, "4:3": 3, "3:4": 4, "21:9": 5, "1:1": 6}
	for ratio, wantID := range ratioCases {
		body := fmt.Sprintf(`{"model":"seko-video-2.0","content":[{"type":"text","text":%q}],"ratio":%q}`, arkGoodPrompt, ratio)
		plan := mustParseArk(t, body)
		if plan.Ratio.ID != wantID || plan.Ratio.Name != ratio {
			t.Fatalf("ratio %s → %+v, want id %d", ratio, plan.Ratio, wantID)
		}
		up := plan.UpstreamRequest("c")
		if up.VisionRatioID != wantID {
			t.Fatalf("ratio %s → upstream visionRatioId %d, want %d", ratio, up.VisionRatioID, wantID)
		}
	}

	// 分辨率 → resolutionType：480p=6 / 720p=1
	for _, c := range []struct {
		name  string
		typ   int
		pts5  int
		pts15 int
	}{
		{"480p", 6, 5, 15},
		{"720p", 1, 10, 30},
		{"480P", 6, 5, 15}, // 大小写容错
	} {
		plan := mustParseArk(t, fmt.Sprintf(`{"model":"seko-video-2.0","content":[{"type":"text","text":%q}],"resolution":%q}`, arkGoodPrompt, c.name))
		if plan.Resolution.Type != c.typ {
			t.Fatalf("resolution %s → upstream type %d, want %d", c.name, plan.Resolution.Type, c.typ)
		}
		if plan.Points() != c.pts5 {
			t.Fatalf("resolution %s 5s points = %d, want %d", c.name, plan.Points(), c.pts5)
		}
		plan15 := mustParseArk(t, fmt.Sprintf(`{"model":"seko-video-2.0","content":[{"type":"text","text":%q}],"resolution":%q,"duration":15}`, arkGoodPrompt, c.name))
		if plan15.Points() != c.pts15 {
			t.Fatalf("resolution %s 15s points = %d, want %d", c.name, plan15.Points(), c.pts15)
		}
	}
}

func TestParseArkCreateDurationBounds(t *testing.T) {
	for _, d := range []int{4, 5, 10, 15} {
		plan := mustParseArk(t, fmt.Sprintf(`{"model":"seko-video-2.0","content":[{"type":"text","text":%q}],"duration":%d}`, arkGoodPrompt, d))
		if plan.Duration != d {
			t.Fatalf("duration %d not preserved: %d", d, plan.Duration)
		}
	}
	// 5.0 这种整数值浮点也接受
	plan := mustParseArk(t, fmt.Sprintf(`{"model":"seko-video-2.0","content":[{"type":"text","text":%q}],"duration":5.0}`, arkGoodPrompt))
	if plan.Duration != 5 {
		t.Fatalf("duration 5.0 → %d, want 5", plan.Duration)
	}
	// null 字段等于没给
	plan = mustParseArk(t, fmt.Sprintf(`{"model":"seko-video-2.0","content":[{"type":"text","text":%q}],"duration":null,"resolution":null}`, arkGoodPrompt))
	if plan.Duration != 5 || plan.Resolution.Name != "720p" {
		t.Fatalf("null fields must behave as absent: %+v", plan)
	}
}

func TestParseArkCreateTextHandling(t *testing.T) {
	// 多个 text 项按顺序换行拼接；空 text / null 元素被归一化删掉
	body := `{"model":"seko-video-2.0","content":[null,{"type":"text","text":"  "},{"type":"text","text":"第一句"},{"type":"text","text":"第二句"}]}`
	plan := mustParseArk(t, body)
	if plan.Prompt != "第一句\n第二句" {
		t.Fatalf("multi-text join = %q, want 第一句\\n第二句", plan.Prompt)
	}
	// 未知顶层字段透传忽略、不报错
	plan = mustParseArk(t, `{"model":"seko-video-2.0","content":[{"type":"text","text":"a cat walking in snow"}],"foo":123,"extra":{"x":1}}`)
	if plan.Prompt != "a cat walking in snow" {
		t.Fatalf("unexpected prompt %q", plan.Prompt)
	}
	// safety_identifier 原样保留
	plan = mustParseArk(t, `{"model":"seko-video-2.0","content":[{"type":"text","text":"a cat walking in snow"}],"safety_identifier":"user-hash-123"}`)
	if plan.SafetyIdentifier != "user-hash-123" {
		t.Fatalf("safety_identifier lost: %+v", plan)
	}
	if v, ok := plan.Canonical()["safety_identifier"]; !ok || v != "user-hash-123" {
		t.Fatalf("canonical echo missing safety_identifier: %+v", plan.Canonical())
	}
}

func TestParseArkCreateRejections(t *testing.T) {
	type want struct {
		status int
		code   string
		param  string
		substr string
	}
	tmpl := func(extra string) string {
		return fmt.Sprintf(`{"model":"seko-video-2.0","content":[{"type":"text","text":%q}]%s}`, arkGoodPrompt, extra)
	}
	cases := []struct {
		name string
		body string
		w    want
	}{
		{"bad json", `not-json`, want{400, "InvalidParameter", "", "JSON object"}},
		{"array body", `[]`, want{400, "InvalidParameter", "", "JSON object"}},
		{"missing content", `{"model":"seko-video-2.0"}`, want{400, "MissingParameter", "content", "content is required"}},
		{"empty content", `{"model":"seko-video-2.0","content":[]}`, want{400, "InvalidParameter", "content", "at least one non-empty text"}},
		{"content not array", `{"model":"seko-video-2.0","content":"hello"}`, want{400, "InvalidParameter", "content", "content must be an array"}},
		{"content only null", `{"model":"seko-video-2.0","content":[null]}`, want{400, "InvalidParameter", "content", "at least one non-empty text"}},
		{"content only blank text", `{"model":"seko-video-2.0","content":[{"type":"text","text":"   "}]}`, want{400, "InvalidParameter", "content", "at least one non-empty text"}},
		{"content item not object", `{"model":"seko-video-2.0","content":["hello"]}`, want{400, "InvalidParameter", "content[0]", "must be an object"}},
		{"content missing type", `{"model":"seko-video-2.0","content":[{"text":"x"}]}`, want{400, "InvalidParameter", "content[0].type", "type is required"}},
		{"unknown content type", `{"model":"seko-video-2.0","content":[{"type":"hologram","x":1}]}`, want{400, "InvalidParameter", "content[0].type", "unsupported content type"}},
		{"image content unsupported", `{"model":"seko-video-2.0","content":[{"type":"text","text":"a cat"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"},"role":"reference_image"}]}`, want{400, "InvalidParameter.UnsupportedParameter", "content[1]", "image_url content is not supported"}},
		{"video content unsupported", `{"model":"seko-video-2.0","content":[{"type":"video_url","video_url":{"url":"https://example.com/a.mp4"},"role":"reference_video"}]}`, want{400, "InvalidParameter.UnsupportedParameter", "content[0]", "video_url content is not supported"}},
		{"audio content unsupported", `{"model":"seko-video-2.0","content":[{"type":"audio_url","audio_url":{"url":"https://example.com/a.mp3"},"role":"reference_audio"}]}`, want{400, "InvalidParameter.UnsupportedParameter", "content[0]", "audio_url content is not supported"}},
		{"draft_task unsupported", `{"model":"seko-video-2.0","content":[{"type":"draft_task","draft_task":{"id":"d1"}}]}`, want{400, "InvalidParameter.UnsupportedParameter", "content[0]", "draft_task content is not supported"}},
		{"missing model", `{"content":[{"type":"text","text":"a cat walking"}]}`, want{400, "MissingParameter", "model", "model is required"}},
		{"blank model", `{"model":"  ","content":[{"type":"text","text":"a cat walking"}]}`, want{400, "MissingParameter", "model", "model is required"}},
		{"unknown model", `{"model":"doubao-seedance-2-0","content":[{"type":"text","text":"a cat walking"}]}`, want{404, "InvalidEndpointOrModel.NotFound", "", "not available"}},
		{"prompt too short", `{"model":"seko-video-2.0","content":[{"type":"text","text":"ab"}]}`, want{400, "InvalidParameter", "content", "too short"}},
		{"prompt too long", `{"model":"seko-video-2.0","content":[{"type":"text","text":"` + strings.Repeat("a", 7001) + `"}]}`, want{400, "InvalidParameter", "content", "too long"}},
		{"res 1080p paid", tmpl(`, "resolution":"1080p"`), want{400, "InvalidParameter.UnsupportedParameter", "resolution", "not available"}},
		{"res 4k paid", tmpl(`, "resolution":"4k"`), want{400, "InvalidParameter.UnsupportedParameter", "resolution", "not available"}},
		{"res junk", tmpl(`, "resolution":"8k"`), want{400, "InvalidParameter", "resolution", "invalid resolution"}},
		{"res number", tmpl(`, "resolution":720`), want{400, "InvalidParameter", "resolution", "must be a string"}},
		{"ratio adaptive", tmpl(`, "ratio":"adaptive"`), want{400, "InvalidParameter.UnsupportedParameter", "ratio", "adaptive"}},
		{"ratio junk", tmpl(`, "ratio":"2:1"`), want{400, "InvalidParameter", "ratio", "invalid ratio"}},
		{"duration -1", tmpl(`, "duration":-1`), want{400, "InvalidParameter.UnsupportedParameter", "duration", "duration=-1"}},
		{"duration too big", tmpl(`, "duration":16`), want{400, "InvalidParameter", "duration", "out of range"}},
		{"duration too small", tmpl(`, "duration":3`), want{400, "InvalidParameter", "duration", "out of range"}},
		{"duration fractional", tmpl(`, "duration":5.5`), want{400, "InvalidParameter", "duration", "must be an integer"}},
		{"duration string", tmpl(`, "duration":"5"`), want{400, "InvalidParameter", "duration", "must be an integer"}},
		{"frames", tmpl(`, "frames":29`), want{400, "InvalidParameter.UnsupportedParameter", "frames", "frames is not supported"}},
		{"generate_audio false", tmpl(`, "generate_audio":false`), want{400, "InvalidParameter.UnsupportedParameter", "generate_audio", "always produces an audio track"}},
		{"generate_audio junk", tmpl(`, "generate_audio":"no"`), want{400, "InvalidParameter", "generate_audio", "must be a boolean"}},
		{"watermark true", tmpl(`, "watermark":true`), want{400, "InvalidParameter.UnsupportedParameter", "watermark", "watermark=true"}},
		{"camera_fixed true", tmpl(`, "camera_fixed":true`), want{400, "InvalidParameter.UnsupportedParameter", "camera_fixed", "camera_fixed=true"}},
		{"seed non-default", tmpl(`, "seed":42`), want{400, "InvalidParameter.UnsupportedParameter", "seed", "seed is not supported"}},
		{"service_tier flex", tmpl(`, "service_tier":"flex"`), want{400, "InvalidParameter.UnsupportedParameter", "service_tier", "only default"}},
		{"output_format mov", tmpl(`, "output_format":"mov"`), want{400, "InvalidParameter.UnsupportedParameter", "output_format", "only mp4"}},
		{"draft true", tmpl(`, "draft":true`), want{400, "InvalidParameter.UnsupportedParameter", "draft", "draft=true"}},
		{"return_last_frame", tmpl(`, "return_last_frame":true`), want{400, "InvalidParameter.UnsupportedParameter", "return_last_frame", "return_last_frame=true"}},
		{"tools", tmpl(`, "tools":[{"type":"web_search"}]`), want{400, "InvalidParameter.UnsupportedParameter", "tools", "tools are not supported"}},
		{"omni_reference_task_type edit", tmpl(`, "omni_reference_task_type":"edit"`), want{400, "InvalidParameter.UnsupportedParameter", "omni_reference_task_type", "only auto"}},
		{"priority non-zero", tmpl(`, "priority":5`), want{400, "InvalidParameter.UnsupportedParameter", "priority", "priority is not supported"}},
		{"execution_expires_after low", tmpl(`, "execution_expires_after":100`), want{400, "InvalidParameter", "execution_expires_after", "out of range"}},
		{"execution_expires_after high", tmpl(`, "execution_expires_after":300000`), want{400, "InvalidParameter", "execution_expires_after", "out of range"}},
		{"safety_identifier too long", tmpl(`, "safety_identifier":"` + strings.Repeat("x", 65) + `"`), want{400, "InvalidParameter", "safety_identifier", "too long"}},
		{"callback_url scheme", tmpl(`, "callback_url":"ftp://example.com/cb"`), want{400, "InvalidParameter", "callback_url", "absolute http(s)"}},
		{"callback_url relative", tmpl(`, "callback_url":"/cb"`), want{400, "InvalidParameter", "callback_url", "absolute http(s)"}},
	}
	for _, c := range cases {
		_, aerr := parseArkCreate([]byte(c.body))
		if aerr == nil {
			t.Fatalf("%s: expected rejection, got plan", c.name)
		}
		if aerr.Status != c.w.status || aerr.Code != c.w.code {
			t.Fatalf("%s: got %d/%s, want %d/%s (msg=%s)", c.name, aerr.Status, aerr.Code, c.w.status, c.w.code, aerr.Message)
		}
		if aerr.Param != c.w.param {
			t.Fatalf("%s: param=%q, want %q (msg=%s)", c.name, aerr.Param, c.w.param, aerr.Message)
		}
		if !strings.Contains(aerr.Message, c.w.substr) {
			t.Fatalf("%s: message %q does not contain %q", c.name, aerr.Message, c.w.substr)
		}
		if aerr.Type == "" {
			t.Fatalf("%s: empty type", c.name)
		}
	}

	// 这些是合法的（不拒绝）
	okBodies := []string{
		tmpl(`, "resolution":"480p","duration":4`),
		tmpl(`, "generate_audio":true`),
		tmpl(`, "watermark":false,"camera_fixed":false`),
		tmpl(`, "seed":-1`),
		tmpl(`, "service_tier":"default"`),
		tmpl(`, "output_format":"mp4"`),
		tmpl(`, "draft":false,"return_last_frame":false`),
		tmpl(`, "omni_reference_task_type":"auto"`),
		tmpl(`, "priority":0`),
		tmpl(`, "tools":[]`),
		tmpl(`, "execution_expires_after":3600`),
		tmpl(`, "execution_expires_after":259200`),
		tmpl(`, "callback_url":"https://example.com/hook"`),
		tmpl(`, "safety_identifier":"` + strings.Repeat("x", 64) + `"`),
	}
	for _, b := range okBodies {
		if _, aerr := parseArkCreate([]byte(b)); aerr != nil {
			t.Fatalf("should accept %s, got %+v", b, aerr)
		}
	}
}

func TestStripArkPromptSuffixes(t *testing.T) {
	// 短写：--rs / --rt / --dur
	body := `{"model":"seko-video-2.0","content":[{"type":"text","text":"小猫打哈欠 --rs 480p --rt 9:16 --dur 6"}]}`
	plan := mustParseArk(t, body)
	if plan.Prompt != "小猫打哈欠" {
		t.Fatalf("prompt not stripped: %q", plan.Prompt)
	}
	if plan.Resolution.Name != "480p" || plan.Ratio.Name != "9:16" || plan.Duration != 6 {
		t.Fatalf("suffix params not applied: %+v", plan)
	}

	// 全称：--resolution / --ratio / --duration / --seed / --camerafixed / --watermark
	body = `{"model":"seko-video-2.0","content":[{"type":"text","text":"a dog surfing --resolution 480p --ratio 4:3 --duration 8 --seed -1 --camerafixed false --watermark false"}]}`
	plan = mustParseArk(t, body)
	if plan.Prompt != "a dog surfing" {
		t.Fatalf("full-name suffixes not stripped: %q", plan.Prompt)
	}
	if plan.Resolution.Name != "480p" || plan.Ratio.Name != "4:3" || plan.Duration != 8 {
		t.Fatalf("full-name suffix params wrong: %+v", plan)
	}
	if len(plan.Warnings) != 0 {
		t.Fatalf("no warnings expected, got %v", plan.Warnings)
	}

	// 结构化字段优先；后缀值被忽略并记 warning
	body = `{"model":"seko-video-2.0","content":[{"type":"text","text":"小猫打哈欠 --dur 9"}],"duration":5}`
	plan = mustParseArk(t, body)
	if plan.Duration != 5 {
		t.Fatalf("body field must win: duration=%d, want 5", plan.Duration)
	}
	if plan.Prompt != "小猫打哈欠" {
		t.Fatalf("suffix must still be stripped from prompt: %q", plan.Prompt)
	}
	if len(plan.Warnings) == 0 || !strings.Contains(strings.Join(plan.Warnings, "|"), "ignored") {
		t.Fatalf("conflict must be recorded in warnings: %v", plan.Warnings)
	}

	// 后缀值非法 → 400（不是静默忽略）
	if _, aerr := parseArkCreate([]byte(`{"model":"seko-video-2.0","content":[{"type":"text","text":"小猫打哈欠 --dur abc"}]}`)); aerr == nil || aerr.Param != "duration" || aerr.Status != 400 {
		t.Fatalf("bad --dur should 400 param=duration: %+v", aerr)
	}
	// 后缀 seed 具体数值 → 不支持
	if _, aerr := parseArkCreate([]byte(`{"model":"seko-video-2.0","content":[{"type":"text","text":"小猫打哈欠 --seed 11"}]}`)); aerr == nil || aerr.Code != "InvalidParameter.UnsupportedParameter" || aerr.Param != "seed" {
		t.Fatalf("--seed 11 should be unsupported: %+v", aerr)
	}
	// 后缀 --wm true → 不支持
	if _, aerr := parseArkCreate([]byte(`{"model":"seko-video-2.0","content":[{"type":"text","text":"小猫打哈欠 --wm true"}]}`)); aerr == nil || aerr.Param != "watermark" {
		t.Fatalf("--wm true should be unsupported: %+v", aerr)
	}

	// 无法识别的后缀不吞：保留在 prompt 里并记 warning
	body = `{"model":"seko-video-2.0","content":[{"type":"text","text":"小猫打哈欠 --foo bar"}]}`
	plan = mustParseArk(t, body)
	if plan.Prompt != "小猫打哈欠 --foo bar" {
		t.Fatalf("unrecognized suffix must not be swallowed: %q", plan.Prompt)
	}
	if len(plan.Warnings) == 0 {
		t.Fatalf("unrecognized suffix should warn")
	}
	// 正文中间的破折号不受影响（只扫尾部）
	body = `{"model":"seko-video-2.0","content":[{"type":"text","text":"一个关于 A -- B 的故事，最后画面停留在 98 -- 99 秒"}]}`
	plan = mustParseArk(t, body)
	if plan.Prompt != "一个关于 A -- B 的故事，最后画面停留在 98 -- 99 秒" {
		t.Fatalf("mid-text dashes must stay intact: %q", plan.Prompt)
	}
	// 全是后缀 → 剥完为空 → 400
	if _, aerr := parseArkCreate([]byte(`{"model":"seko-video-2.0","content":[{"type":"text","text":"--rs 480p --dur 5"}]}`)); aerr == nil || aerr.Status != 400 {
		t.Fatalf("prompt emptied by suffix stripping must 400: %+v", aerr)
	}
}

func TestObserveArkDetail(t *testing.T) {
	mk := func(status, url, audio string, dur float64, gens ...GenItem) *NodeDetail {
		d := &NodeDetail{}
		d.Node.GenStatus = status
		d.Node.GenFileURL = url
		d.Node.GenAudioFileURL = audio
		d.Node.Duration = dur
		d.Generations = gens
		return d
	}
	// GENERATING → running
	if o := observeArkDetail(mk("GENERATING", "", "", 0)); o.Status != arkStatusRunning {
		t.Fatalf("GENERATING → %s, want running", o.Status)
	}
	// 完成且有 url → succeeded
	o := observeArkDetail(mk("GENERATING_COMPLETED", "https://cdn/x.mp4", "https://cdn/x.mp3", 5.167))
	if o.Status != arkStatusSucceeded || o.VideoURL != "https://cdn/x.mp4" || o.Duration != 5.167 {
		t.Fatalf("completed → %+v", o)
	}
	// url 只在 generations[0] 里也能取到
	o = observeArkDetail(mk("GENERATING_COMPLETED", "", "", 0, GenItem{GenStatus: "GENERATING_COMPLETED", GenFileURL: "https://cdn/y.mp4", Duration: 5.1}))
	if o.Status != arkStatusSucceeded || o.VideoURL != "https://cdn/y.mp4" || o.Duration != 5.1 {
		t.Fatalf("generations fallback → %+v", o)
	}
	// 非终态但产物已出现 → 直接 succeeded（产物是硬证据）
	o = observeArkDetail(mk("GENERATING", "https://cdn/z.mp4", "", 0))
	if o.Status != arkStatusSucceeded {
		t.Fatalf("artifact before status word → %+v", o)
	}
	// TIMEOUT → failed
	o = observeArkDetail(mk("TIMEOUT", "", "", 0))
	if o.Status != arkStatusFailed || o.Err == nil || o.Err.Code != "InternalServiceError" || !strings.Contains(o.Err.Message, "TIMEOUT") {
		t.Fatalf("TIMEOUT → %+v", o)
	}
	// 其它失败态
	for _, st := range []string{"GENERATING_FAILED", "ERROR", "CANCELED", "REJECTED"} {
		if o := observeArkDetail(mk(st, "", "", 0)); o.Status != arkStatusFailed {
			t.Fatalf("%s → %s, want failed", st, o.Status)
		}
	}
	// 成功但无产物 → artifact_pending（不是 succeeded！）
	if o := observeArkDetail(mk("GENERATING_COMPLETED", "", "", 0)); o.Status != arkObsArtifactPending {
		t.Fatalf("completed without url → %+v, want artifact_pending", o)
	}
	// 未知状态词 → running（收敛为非终态，绝不落终态）
	for _, st := range []string{"WHATEVER", "COMPLETED", "processing", ""} {
		if o := observeArkDetail(mk(st, "", "", 0)); o.Status != arkStatusRunning {
			t.Fatalf("unknown status %q → %+v, want running", st, o)
		}
	}
	// nil detail → running
	if o := observeArkDetail(nil); o.Status != arkStatusRunning {
		t.Fatalf("nil detail → %+v", o)
	}
}

// 官方字段全集（硬编码，来自 video-adapter protocol.md §3.2 字段表；不从实现里引用常量——
// 门禁不能自引用，否则把白名单改宽会让断言一起放水）。
var arkOfficialTaskFields = map[string]bool{
	"id": true, "model": true, "status": true, "content": true, "error": true,
	"created_at": true, "updated_at": true, "usage": true, "duration": true, "frames": true,
	"framespersecond": true, "resolution": true, "ratio": true, "seed": true, "service_tier": true,
	"generate_audio": true, "output_format": true, "draft": true, "priority": true,
	"safety_identifier": true, "tools": true, "execution_expires_after": true, "draft_task_id": true,
}

func TestRenderArkTaskWhitelistAndTypes(t *testing.T) {
	base := &ArkTask{
		ID: "cgt-20261222080000-abcde", UpstreamNodeID: "node-1", Account: "main", KeyFingerprint: "fp",
		Model: "seko-video-2.0", Prompt: "secret prompt should never appear", Duration: 5,
		Resolution: "720p", Ratio: "16:9", ExecutionExpiresAfter: 172800, ServiceTier: "default",
		OutputFormat: "mp4", CreatedAt: 100, UpdatedAt: 100, Status: arkStatusRunning,
		VideoURL: "https://cdn/v.mp4", AudioURL: "https://cdn/a.mp3", CallbackURL: "https://example.com/cb",
	}

	// 1) running：无 content、无 error、无 usage / duration / resolution 等终态字段
	running := renderArkTask(base)
	for _, k := range []string{"content", "error", "usage", "duration", "resolution", "ratio", "framespersecond", "seed", "frames"} {
		if _, ok := running[k]; ok {
			t.Fatalf("running task must not carry key %q: %v", k, running)
		}
	}
	runningWant := map[string]bool{"id": true, "model": true, "status": true, "created_at": true, "updated_at": true, "service_tier": true, "execution_expires_after": true, "generate_audio": true, "draft": true, "priority": true, "output_format": true}
	if len(running) != len(runningWant) {
		t.Fatalf("running key set mismatch: got %v", keysOf(running))
	}
	for k := range running {
		if !runningWant[k] {
			t.Fatalf("unexpected running key %q", k)
		}
	}

	// 2) succeeded：有 content.video_url；无 error 键；duration 是 int（floor 实际时长）
	ok := cloneArkTask(base)
	ok.Status = arkStatusSucceeded
	ok.DurationActual = 5.167
	ok.UpdatedAt = 120
	ok.SafetyIdentifier = "sid"
	succ := renderArkTask(ok)
	if _, hasErr := succ["error"]; hasErr {
		t.Fatalf("succeeded must not carry error key: %v", succ)
	}
	content, isMap := succ["content"].(map[string]any)
	if !isMap || content["video_url"] != "https://cdn/v.mp4" {
		t.Fatalf("content.video_url wrong: %v", succ["content"])
	}
	if len(content) != 1 {
		t.Fatalf("content should only carry video_url (no fabricated last_frame_url): %v", content)
	}
	if d, isInt := succ["duration"].(int); !isInt || d != 5 {
		t.Fatalf("duration must be int 5 (floor 5.167), got %#v", succ["duration"])
	}
	if succ["resolution"] != "720p" || succ["ratio"] != "16:9" {
		t.Fatalf("resolution/ratio echo wrong: %v %v", succ["resolution"], succ["ratio"])
	}
	if fps, isInt := succ["framespersecond"].(int); !isInt || fps != 24 {
		t.Fatalf("framespersecond must be int 24: %#v", succ["framespersecond"])
	}
	if succ["generate_audio"] != true || succ["draft"] != false || succ["priority"] != 0 || succ["service_tier"] != "default" || succ["output_format"] != "mp4" {
		t.Fatalf("echo params wrong: %v", succ)
	}
	if succ["safety_identifier"] != "sid" {
		t.Fatalf("safety_identifier not echoed: %v", succ)
	}
	if _, has := succ["usage"]; has {
		t.Fatalf("succeeded without observed points must not fabricate usage: %v", succ["usage"])
	}
	// succeeded + 已转存：content.video_url 用自有签名 URL，不暴露上游直链
	arch := cloneArkTask(ok)
	arch.ArchivedURL = "https://seko.example/files/cgt-x/sig/video.mp4"
	arch.ActualPoints = 2.5
	av := renderArkTask(arch)
	if c, _ := av["content"].(map[string]any); c["video_url"] != arch.ArchivedURL {
		t.Fatalf("archived video_url not preferred: %v", av["content"])
	}
	if u, _ := av["usage"].(map[string]any); u["points"] != 2.5 {
		t.Fatalf("usage.points must pass through observed (possibly fractional) points: %v", av["usage"])
	}

	// 3) failed：有 error{code,message}，无 content；观测到扣分时带 usage.points（失败照扣也要如实计费）
	failed := cloneArkTask(base)
	failed.Status = arkStatusFailed
	failed.ActualPoints = 10
	failed.Error = &arkTaskError{Code: "InternalServiceError", Message: "upstream generation failed (status=TIMEOUT)"}
	fr := renderArkTask(failed)
	if u, ok := fr["usage"].(map[string]any); !ok || u["points"] != float64(10) {
		t.Fatalf("failed task with observed points must carry usage.points=10, got %v", fr["usage"])
	}
	if _, hasContent := fr["content"]; hasContent {
		t.Fatalf("failed must not carry content: %v", fr)
	}
	errObj, isMap := fr["error"].(map[string]any)
	if !isMap || errObj["code"] != "InternalServiceError" || !strings.Contains(errObj["message"].(string), "TIMEOUT") {
		t.Fatalf("failed error wrong: %v", fr["error"])
	}
	if len(errObj) != 2 {
		t.Fatalf("task error must only carry code/message: %v", errObj)
	}

	// 4) expired：error code RequestTimeout
	exp := cloneArkTask(base)
	exp.Status = arkStatusExpired
	exp.Error = &arkTaskError{Code: "RequestTimeout", Message: "task expired"}
	er := renderArkTask(exp)
	if e, ok := er["error"].(map[string]any); !ok || e["code"] != "RequestTimeout" {
		t.Fatalf("expired error wrong: %v", er["error"])
	}

	// 5) 所有状态的键 ⊆ 官方字段全集；内部字段（prompt / upstream id / callback）永不出现
	for _, view := range []map[string]any{running, succ, fr, er} {
		for k := range view {
			if !arkOfficialTaskFields[k] {
				t.Fatalf("rendered key %q is not an official Ark task field", k)
			}
		}
		for _, secret := range []string{"secret prompt should never appear", "node-1", "example.com/cb", "fp"} {
			b, _ := json.Marshal(view)
			if strings.Contains(string(b), secret) {
				t.Fatalf("internal value %q leaked into task object: %s", secret, b)
			}
		}
	}

	// 6) 实现白名单 == 硬编码官方集里的「本渠道承诺集」；防漂移：ArkTaskKeys 与上面验证过的渲染结果一致
	for k := range runningWant {
		if !containsStr(ArkTaskKeys, k) {
			t.Fatalf("ArkTaskKeys missing running key %q", k)
		}
	}
	for _, k := range ArkTaskKeys {
		if !arkOfficialTaskFields[k] {
			t.Fatalf("ArkTaskKeys contains non-official field %q", k)
		}
	}
	seen := map[string]bool{}
	for _, view := range []map[string]any{running, succ, fr, er} {
		for k := range view {
			seen[k] = true
		}
	}
	for _, k := range ArkTaskKeys {
		if !seen[k] {
			t.Fatalf("ArkTaskKeys declares %q but no rendered state ever produced it", k)
		}
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func containsStr(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func TestArkExpiredRule(t *testing.T) {
	task := &ArkTask{Status: arkStatusRunning, CreatedAt: 1000, ExecutionExpiresAfter: 3600}
	if arkExpired(task, 1000+3600) {
		t.Fatal("not expired at exactly the boundary (only after)")
	}
	if !arkExpired(task, 1000+3601) {
		t.Fatal("should be expired after execution_expires_after")
	}
	task.Status = arkStatusSucceeded
	if arkExpired(task, 1000+999999) {
		t.Fatal("terminal task never expires")
	}
}

func TestArkErrorEnvelopeShape(t *testing.T) {
	e := arkUnsupported("resolution", "resolution %s is not available", "1080p")
	b, _ := json.Marshal(arkErrorEnvelope{Error: arkErrorBody{Code: e.Code, Message: e.Message, Type: e.Type, Param: e.Param}})
	var m map[string]map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("bad envelope json: %v", err)
	}
	body := m["error"]
	for _, k := range []string{"code", "message", "type", "param"} {
		if body[k] == nil || body[k] == "" {
			t.Fatalf("envelope missing %q: %s", k, b)
		}
	}
	if len(body) != 4 {
		t.Fatalf("envelope should only contain code/message/type/param: %s", b)
	}
	if body["code"] != "InvalidParameter.UnsupportedParameter" || body["type"] != "BadRequest" {
		t.Fatalf("code/type wrong: %s", b)
	}
}

func TestObserveArkDetailPoints(t *testing.T) {
	mk := func(st, url string, dur float64, pts ...float64) *NodeDetail {
		var d NodeDetail
		d.Node.GenStatus = st
		d.Node.GenFileURL = url
		d.Node.Duration = dur
		for _, p := range pts {
			d.Generations = append(d.Generations, GenItem{GenStatus: st, GenFileURL: url, Duration: dur, DeductPoints: p})
		}
		return &d
	}
	if o := observeArkDetail(mk("GENERATING_COMPLETED", "https://cdn/v.mp4", 5.167, 10)); o.Status != arkStatusSucceeded || o.Points != 10 {
		t.Fatalf("points not observed on success: %+v", o)
	}
	if o := observeArkDetail(mk("GENERATING", "", 0)); o.Status != arkStatusRunning || o.Points != 0 {
		t.Fatalf("running must not carry points: %+v", o)
	}
	if o := observeArkDetail(mk("TIMEOUT", "", 0, 5)); o.Status != arkStatusFailed || o.Points != 5 {
		t.Fatalf("failed detail: upstream may still charge, points must be observed: %+v", o)
	}
	if o := observeArkDetail(mk("GENERATING_COMPLETED", "https://cdn/v.mp4", 5, 1, 2)); o.Points != 3 {
		t.Fatalf("multiple generations should sum deductPoints: %+v", o)
	}
}
