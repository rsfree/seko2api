package main

// ark_protocol.go — 方舟（火山 Seedance 原生）视频生成协议的**纯转换层**（零 IO、零全局状态）。
//
// 这一层按 `video-adapter` 技能定义的 canonical 契约把「方舟请求」折叠成「SekoVideo 2.0 上游请求」，
// 并把上游的节点状态归一回方舟的六态任务对象。约定：
//
//	POST /api/v3/contents/generations/tasks        → 200 {"id": "cgt-…"}（只有 id）
//	GET  /api/v3/contents/generations/tasks/{id}   → canonical 任务对象
//
// 与其它 2api 适配层一样：差异只出现在映射层；判定顺序固定
// `content → model → 场景互斥 → 参数取值域 → 参数双载体归一`。
//
// 本渠道（SekoVideo 2.0 · 全能参考 · `Seko-2-0-r2v`，2026-12-22 实测）能力快照：
//
//	输入：纯文本（referenceNodes 需要画布素材节点，尚未打通 ⇒ 任何 image/video/audio/draft_task 都 400）
//	分辨率：480p(=resolutionType 6) / 720p(=1) 可用；1080p(2) / 2k(3) 需 BASIC 会员 ⇒ 400
//	比例：16:9 / 9:16 / 4:3 / 3:4 / 21:9 / 1:1；adaptive 上游不认 ⇒ 400
//	时长：4–15 的整数秒（不支持 -1 让模型自选）；frames 不支持
//	音频：上游固定出带 aac 音轨的 mp4 ⇒ generate_audio 恒为 true，传 false 显式 400
//	其它：seed / camera_fixed / watermark / drafts / tools / priority / service_tier=flex / output_format=mov
//	      一律 400 InvalidParameter.UnsupportedParameter（不静默丢、不假装支持）
//
// 状态归一（六态）：上游 node.genStatus GENERATING → running；GENERATING_COMPLETED + 有 genFileUrl → succeeded；
// TIMEOUT/FAIL* → failed；产物先出现（即使状态词还没翻）→ succeeded（产物是硬证据）；
// 报成功但无产物 → 继续按 running 等（产物闸门），超 artifact_wait 判 failed + ArtifactMissing；
// 非终态超过 execution_expires_after → expired（本地判定，永不来自上游）；queued / cancelled 在本渠道不产生
// （提交即进入上游 GENERATING；上游无取消端点，DELETE 只删终态记录）。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ---- 六态 ----

const (
	arkStatusQueued    = "queued"
	arkStatusRunning   = "running"
	arkStatusSucceeded = "succeeded"
	arkStatusFailed    = "failed"
	arkStatusExpired   = "expired"
	arkStatusCancelled = "cancelled"
)

func arkIsTerminal(s string) bool {
	switch s {
	case arkStatusSucceeded, arkStatusFailed, arkStatusExpired, arkStatusCancelled:
		return true
	}
	return false
}

func arkIsValidStatus(s string) bool {
	switch s {
	case arkStatusQueued, arkStatusRunning, arkStatusSucceeded, arkStatusFailed, arkStatusExpired, arkStatusCancelled:
		return true
	}
	return false
}

// ---- 错误信封（方舟形状：{"error":{"code","message","type","param?}}） ----

// arkError 是 Ark 面出口错误。HTTP 码与 code / type 的对应见 video-adapter protocol.md §4.1：
// 提交期参数错 → 400 BadRequest；渠道凭证失效 → 502 upstream_authentication_failed（协议自造码）；
// 限流 → 429 + Retry-After；上游 5xx → 500 InternalServiceError；超时 → 504 RequestTimeout。
type arkError struct {
	Status  int
	Code    string
	Type    string
	Message string
	Param   string
}

func (e *arkError) Error() string { return e.Code + ": " + e.Message }

type arkErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Type    string `json:"type"`
	Param   string `json:"param,omitempty"`
}

type arkErrorEnvelope struct {
	Error arkErrorBody `json:"error"`
}

func arkBadRequest(param, format string, a ...any) *arkError {
	return &arkError{Status: 400, Code: "InvalidParameter", Type: "BadRequest", Message: fmt.Sprintf(format, a...), Param: param}
}

func arkMissing(param, format string, a ...any) *arkError {
	return &arkError{Status: 400, Code: "MissingParameter", Type: "BadRequest", Message: fmt.Sprintf(format, a...), Param: param}
}

func arkUnsupported(param, format string, a ...any) *arkError {
	return &arkError{Status: 400, Code: "InvalidParameter.UnsupportedParameter", Type: "BadRequest", Message: fmt.Sprintf(format, a...), Param: param}
}

func arkTaskNotFound(id string) *arkError {
	return &arkError{Status: 404, Code: "InvalidEndpoint.NotFound", Type: "NotFound", Message: fmt.Sprintf("task not found: %s", id)}
}

func arkInternal(msg string) *arkError {
	return &arkError{Status: 500, Code: "InternalServiceError", Type: "InternalServerError", Message: msg}
}

func writeArkError(w http.ResponseWriter, e *arkError) {
	if e == nil {
		e = arkInternal("internal error")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.Status)
	_ = json.NewEncoder(w).Encode(arkErrorEnvelope{Error: arkErrorBody{Code: e.Code, Message: e.Message, Type: e.Type, Param: e.Param}})
}

// ---- 任务记录（落盘）与 canonical 任务对象（出口） ----

// arkTaskError 是任务对象里的 error（仅 failed / expired 时出现）。
type arkTaskError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type arkStatusEvent struct {
	Status string `json:"status"`
	At     int64  `json:"at"`
}

// ArkTask 是一条视频任务的持久化记录（id 即对外 cgt-…，upstream_node_id 才是上游节点 id）。
// 内部字段（prompt / 上游 id / 回调簿记 / 预估积分）不进入对外任务对象；对外只由 renderArkTask 白名单渲染。
type ArkTask struct {
	ID                    string        `json:"id"`
	UpstreamNodeID        string        `json:"upstream_node_id"`
	Account               string        `json:"account"`
	AccountUserID         string        `json:"account_user_id,omitempty"`
	KeyFingerprint        string        `json:"key_fingerprint"` // 创建时那把 API Key 的 HMAC 指纹（异步任务与凭证绑定）
	Model                 string        `json:"model"`           // 客户端请求名（原样回显）
	UpstreamModel         string        `json:"upstream_model"`
	Prompt                string        `json:"prompt"`
	Duration              int           `json:"duration"` // 请求秒数（4–15）
	Resolution            string        `json:"resolution"`
	Ratio                 string        `json:"ratio"`
	ExecutionExpiresAfter int           `json:"execution_expires_after"`
	SafetyIdentifier      string        `json:"safety_identifier,omitempty"`
	CallbackURL           string        `json:"callback_url,omitempty"`
	ServiceTier           string        `json:"service_tier"`
	Priority              int           `json:"priority"`
	OutputFormat          string        `json:"output_format"`
	Draft                 bool          `json:"draft"`
	Status                string        `json:"status"`
	Error                 *arkTaskError `json:"error,omitempty"`
	VideoURL              string        `json:"video_url,omitempty"` // 上游原始直链（兜底用；转存成功后不对外暴露）
	AudioURL              string        `json:"audio_url,omitempty"`
	DurationActual        float64       `json:"duration_actual,omitempty"`
	EstimatedPoints       int           `json:"estimated_points,omitempty"`
	ActualPoints          float64       `json:"actual_points,omitempty"` // 上游实际扣分（deductPoints 汇总；usage.points 的来源）
	// 产物转存（v0.4）：上游 mp4 抓回本地后，对外 content.video_url 用带签名的自有 URL。
	PublicBase           string           `json:"public_base,omitempty"` // 创建请求的对外基址（artifact_base_url 为空时用它）
	ArchivedURL          string           `json:"archived_url,omitempty"`
	ArtifactBytes        int64            `json:"artifact_bytes,omitempty"`
	ArtifactSHA256       string           `json:"artifact_sha256,omitempty"`
	ArtifactWidth        int              `json:"artifact_width,omitempty"`  // 实测成片显示宽（mp4 tkhd）
	ArtifactHeight       int              `json:"artifact_height,omitempty"` // 实测成片显示高
	ArtifactStoredAt     int64            `json:"artifact_stored_at,omitempty"`
	ArtifactAttempts     int              `json:"artifact_attempts,omitempty"`
	ArtifactLastError    string           `json:"artifact_last_error,omitempty"`
	CreatedAt            int64            `json:"created_at"`
	UpdatedAt            int64            `json:"updated_at"`
	ArtifactPendingSince int64            `json:"artifact_pending_since,omitempty"` // 产物闸门：首次「报成功但无产物」的时刻
	CallbackPushedStatus string           `json:"callback_pushed_status,omitempty"`
	CallbackStatus       string           `json:"callback_status,omitempty"` // delivered | failed
	CallbackAttempts     int              `json:"callback_attempts,omitempty"`
	StatusHistory        []arkStatusEvent `json:"status_history,omitempty"`
}

func cloneArkTask(t *ArkTask) *ArkTask {
	if t == nil {
		return nil
	}
	cp := *t
	if t.Error != nil {
		e := *t.Error
		cp.Error = &e
	}
	if t.StatusHistory != nil {
		cp.StatusHistory = append([]arkStatusEvent(nil), t.StatusHistory...)
	}
	return &cp
}

// ArkTaskKeys 是对外任务对象的**白名单**（官方字段集 ∩ 本渠道有真值的字段）。
// 测试里另有一份硬编码的官方字段全集，白名单必须 ⊆ 它；改这里之前先改测试。
// usage（v0.4 + v0.5）：上游 deductPoints 观测到才出现 "points"；实测像素可用时再给 "completion_tokens"/"total_tokens"
// （方舟官方估算公式，带 "estimated":true 标注）；都没有则整块不给——不编造。
var ArkTaskKeys = []string{
	"id", "model", "status", "content", "error",
	"created_at", "updated_at", "resolution", "ratio", "duration",
	"framespersecond", "service_tier", "execution_expires_after",
	"generate_audio", "draft", "priority", "output_format",
	"safety_identifier", "usage",
}

// renderArkTask 把记录渲染成 canonical 任务对象。规则（video-adapter §2.3 / 实测 2026-11-18）：
//   - 非终态不带 content（键缺失，不是 null）；成功不出现 error 键；failed / expired 才带 error{code,message}；
//   - resolution / ratio / duration / framespersecond 只在成功终态回填（实际值）；
//   - usage：观测到上游 deductPoints 才有 "points"（成功/失败都可能——上游对 TIMEOUT 也照扣）；
//     转存过且解析出实测宽高时另给 completion_tokens = total_tokens（方舟官方估算公式，estimated=true）；
//   - 无值不给键：seed / frames / last_frame_url 本渠道没有真值 ⇒ 整块不出现（不编造）；
//   - content.video_url：转存成功用带签名的自有 URL（ArchivedURL），否则兜底上游直链。
func renderArkTask(t *ArkTask) map[string]any {
	out := map[string]any{
		"id":                      t.ID,
		"model":                   t.Model,
		"status":                  t.Status,
		"created_at":              t.CreatedAt,
		"updated_at":              t.UpdatedAt,
		"service_tier":            t.ServiceTier,
		"execution_expires_after": t.ExecutionExpiresAfter,
		"generate_audio":          true, // SekoVideo 2.0 成片固定带 aac 音轨（实测 480p/720p 均 h264+aac）
		"draft":                   t.Draft,
		"priority":                t.Priority,
		"output_format":           t.OutputFormat,
	}
	if t.SafetyIdentifier != "" {
		out["safety_identifier"] = t.SafetyIdentifier
	}
	switch t.Status {
	case arkStatusSucceeded:
		videoURL := t.VideoURL
		if t.ArchivedURL != "" {
			videoURL = t.ArchivedURL
		}
		out["content"] = map[string]any{"video_url": videoURL}
		out["resolution"] = t.Resolution
		out["ratio"] = t.Ratio
		out["duration"] = t.DurationOut()
		out["framespersecond"] = arkVideoFPS // 实测 480p / 720p 成片均为 24 fps
	case arkStatusFailed, arkStatusExpired:
		if t.Error != nil {
			out["error"] = map[string]any{"code": t.Error.Code, "message": t.Error.Message}
		}
	}
	if u := t.usageOut(); u != nil {
		out["usage"] = u
	}
	return out
}

// arkVideoFPS 是本渠道实测成片的恒定帧率（480p / 720p 均为 24 fps，mp4 124 帧 / 5.167s）。
const arkVideoFPS = 24

// ArkTokenDenominator 是方舟官方 token 用量估算公式里的分母：
//
//	tokens ≈ (输入视频时长 + 输出视频时长) × 输出宽 × 输出高 × 帧率 / 1024   （纯文生视频：输入视频时长 = 0）
//
// 官方口径明确写着「该计算结果为估算值，准确 token 用量以 API 返回的 usage.completion_tokens 为准」。
const ArkTokenDenominator = 1024

// TokenEstimate 按方舟官方估算公式给出本条成片的 token 估算值：
//
//	tokens = 输出宽 × 输出高 × 24 × duration / 1024
//
// 数据来源：宽高是**实测**的（转存后解析 mp4 tkhd），帧率 24 是实测常量，duration 取对外回显的整数秒
// （floor 实际时长，5.167s → 5）。任一缺失（未转存 / 解析失败 / 非成功态）→ 返回 false，不猜数。
func (t *ArkTask) TokenEstimate() (int, bool) {
	if t.Status != arkStatusSucceeded || t.ArtifactWidth <= 0 || t.ArtifactHeight <= 0 {
		return 0, false
	}
	d := t.DurationOut()
	if d <= 0 {
		return 0, false
	}
	tokens := int(math.Round(float64(t.ArtifactWidth) * float64(t.ArtifactHeight) * arkVideoFPS * float64(d) / ArkTokenDenominator))
	if tokens <= 0 {
		return 0, false
	}
	return tokens, true
}

// usageOut 组装任务对象的 usage：
//   - points：上游 deductPoints 的**实测观测**（积分制计费，成功/失败都给）；
//   - completion_tokens / total_tokens：按方舟官方估算公式算的 token 估算值（视频不统计输入 token ⇒ 二者相等），
//     只有拿到实测像素（转存 mp4 解析出宽高）才给；
//   - estimated=true：显式标注 token 是估算值（来源是像素公式，不是上游计量）。
//
// 一个都没有（无扣分观测、也没有实测像素）→ 返回 nil，整块 usage 不出现（不编造）。
func (t *ArkTask) usageOut() map[string]any {
	u := map[string]any{}
	if t.ActualPoints > 0 {
		u["points"] = t.ActualPoints
	}
	if tok, ok := t.TokenEstimate(); ok {
		u["completion_tokens"] = tok
		u["total_tokens"] = tok
		u["estimated"] = true
	}
	if len(u) == 0 {
		return nil
	}
	return u
}

// DurationOut 是任务对象里的 duration：成功时取实际时长向下取整（实测 5.167s → 5，与方舟 floor(帧数/24) 同口径），
// 实际值缺失时退回请求秒数。
func (t *ArkTask) DurationOut() int {
	if t.Status == arkStatusSucceeded && t.DurationActual > 0 {
		if d := int(math.Floor(t.DurationActual)); d > 0 {
			return d
		}
	}
	return t.Duration
}

// ---- 创建请求：解析 → 校验 → 归一化 → 上游请求 ----

// arkCreatePlan 是校验与归一化之后的创建意图（canonical）。
type arkCreatePlan struct {
	RequestedModel        string
	Model                 *VideoModelDef
	Prompt                string
	Resolution            VideoResDef
	Ratio                 RatioDef
	Duration              int
	ExecutionExpiresAfter int
	SafetyIdentifier      string
	CallbackURL           string
	Warnings              []string
}

// Points 返回本次生成预估消耗的上游积分（480p=1/s、720p=2/s，与上游 deductPointsWithVideoDuration 一致）。
func (p *arkCreatePlan) Points() int { return p.Resolution.Points(p.Duration) }

// UpstreamRequest 把 canonical 意图映射成上游 `multi-ref-video` 请求体（Seko 实测字段名逐字一致）。
func (p *arkCreatePlan) UpstreamRequest(canvasID string) GenVideoReq {
	return GenVideoReq{
		ReferenceNodes:        []VideoRefNode{},
		ResolutionType:        p.Resolution.Type,
		SelectedVideoDuration: float64(p.Duration),
		VideoModel:            p.Model.Upstream,
		VideoPrompt:           p.Prompt,
		ProcessedPrompt:       p.Prompt, // 无文本参考节点时 processedPrompt == videoPrompt（实测）
		VisionRatioID:         p.Ratio.ID,
		CanvasID:              canvasID,
	}
}

// Canonical 是 dry-run 回显的归一化结果。
func (p *arkCreatePlan) Canonical() map[string]any {
	m := map[string]any{
		"model":                   p.RequestedModel,
		"prompt":                  p.Prompt,
		"resolution":              p.Resolution.Name,
		"ratio":                   p.Ratio.Name,
		"duration":                p.Duration,
		"generate_audio":          true,
		"execution_expires_after": p.ExecutionExpiresAfter,
	}
	if p.SafetyIdentifier != "" {
		m["safety_identifier"] = p.SafetyIdentifier
	}
	return m
}

// arkSuffixRe 匹配提示词尾部的弱校验参数对（`--rs 720p` / `--duration 5` …），只认官方那 6 组写法。
var arkSuffixRe = regexp.MustCompile(`(?:^|\s)--(rs|resolution|rt|ratio|dur|duration|seed|cf|camerafixed|wm|watermark)[ \t]+(\S+)$`)

// stripArkPromptSuffixes 从文本尾部按 `--key value` 逐组回退剥离弱校验后缀；遇到第一组不匹配就停。
// 返回剥离后的文本、找到的后缀（key 为后缀短名）与告警。
func stripArkPromptSuffixes(text string) (string, map[string]string, []string) {
	s := strings.TrimRight(text, " \t\r\n")
	found := map[string]string{}
	var warnings []string
	for {
		loc := arkSuffixRe.FindStringSubmatchIndex(s)
		if loc == nil {
			break
		}
		key := s[loc[2]:loc[3]]
		val := s[loc[4]:loc[5]]
		if _, dup := found[key]; !dup {
			found[key] = val
		}
		s = strings.TrimRight(s[:loc[0]], " \t\r\n")
	}
	if len(found) == 0 {
		if i := strings.LastIndex(s, " --"); i >= 0 {
			tail := strings.TrimSpace(s[i+1:])
			if len(tail) > 2 && tail[0] == '-' && tail[1] == '-' && !strings.ContainsAny(tail, "\n") {
				warnings = append(warnings, fmt.Sprintf("unrecognized inline suffix %q left in prompt", tail))
			}
		}
	}
	return s, found, warnings
}

// suffixValue 取若干别名中第一个存在的后缀值。
func suffixValue(found map[string]string, keys ...string) (string, string, bool) {
	for _, k := range keys {
		if v, ok := found[k]; ok {
			return k, v, true
		}
	}
	return "", "", false
}

func rawPresent(m map[string]json.RawMessage, k string) (json.RawMessage, bool) {
	v, ok := m[k]
	if !ok {
		return nil, false
	}
	if strings.TrimSpace(string(v)) == "null" {
		return nil, false
	}
	return v, true
}

func decodeJSONInt(raw json.RawMessage) (int, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return 0, false
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return 0, false
	}
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	if i, err := strconv.ParseInt(string(num), 10, 64); err == nil {
		return int(i), true
	}
	f, err := strconv.ParseFloat(string(num), 64)
	if err != nil || f != math.Trunc(f) {
		return 0, false
	}
	return int(f), true
}

func decodeJSONBool(raw json.RawMessage) (bool, bool) {
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, false
	}
	return b, true
}

func parseSuffixBool(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1":
		return true, true
	case "false", "0":
		return false, true
	}
	return false, false
}

// parseArkCreate 把创建请求体折叠成 arkCreatePlan。
//
// 判定顺序（不可颠倒——顺序决定报哪个 param）：body 对象 → content → model → 场景 → 取值域 → 双载体归一。
// 弱校验后缀（--rs/--rt/--dur/--seed/--cf/--wm）先解析后剥离：结构化字段优先，冲突/无法识别的记 warnings。
func parseArkCreate(body []byte) (*arkCreatePlan, *arkError) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, arkBadRequest("", "request body must be a JSON object")
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return nil, arkBadRequest("", "request body must be a JSON object")
	}

	// ---- 1. content ----
	rawContent, ok := rawPresent(m, "content")
	if !ok {
		return nil, arkMissing("content", "content is required")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(rawContent, &items); err != nil {
		return nil, arkBadRequest("content", "content must be an array")
	}
	var texts []string
	for i, it := range items {
		ti := bytes.TrimSpace(it)
		if string(ti) == "null" {
			continue // 归一化：删 null 元素
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(ti, &obj); err != nil {
			return nil, arkBadRequest(fmt.Sprintf("content[%d]", i), "content[%d] must be an object", i)
		}
		typ := ""
		if rawT, ok := rawPresent(obj, "type"); ok {
			_ = json.Unmarshal(rawT, &typ)
		}
		switch typ {
		case "text":
			var t string
			if rawText, ok := rawPresent(obj, "text"); ok {
				_ = json.Unmarshal(rawText, &t)
			}
			if strings.TrimSpace(t) == "" {
				continue // 归一化：删空 text 项
			}
			texts = append(texts, t)
		case "image_url", "video_url", "audio_url", "draft_task":
			// 丢掉这一项会改变「用户想要什么」⇒ 400，绝不静默降级成文生视频。
			return nil, arkUnsupported(fmt.Sprintf("content[%d]", i),
				"%s content is not supported by this channel: SekoVideo 2.0 here is text-to-video only (reference media needs canvas asset nodes, which are not wired yet)", typ)
		case "":
			return nil, arkBadRequest(fmt.Sprintf("content[%d].type", i), "content[%d].type is required", i)
		default:
			return nil, arkBadRequest(fmt.Sprintf("content[%d].type", i), "unsupported content type %q", typ)
		}
	}
	if len(texts) == 0 {
		return nil, arkBadRequest("content", "content must contain at least one non-empty text item")
	}

	// ---- 2. model ----
	rawModel, ok := rawPresent(m, "model")
	if !ok {
		return nil, arkMissing("model", "model is required")
	}
	var modelName string
	if err := json.Unmarshal(rawModel, &modelName); err != nil {
		return nil, arkBadRequest("model", "model must be a string")
	}
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		return nil, arkMissing("model", "model is required")
	}
	model := FindVideoModel(modelName)
	if model == nil {
		return nil, &arkError{Status: 404, Code: "InvalidEndpointOrModel.NotFound", Type: "NotFound",
			Message: fmt.Sprintf("model %q is not available; supported: %s", modelName, videoModelListString())}
	}

	// ---- 3. 文本拼接 + 参数双载体归一（弱校验后缀 → canonical 字段） ----
	prompt := strings.Join(texts, "\n")
	clean, suffix, warnings := stripArkPromptSuffixes(prompt)
	prompt = strings.TrimSpace(clean)

	plan := &arkCreatePlan{
		RequestedModel:        modelName,
		Model:                 model,
		Prompt:                prompt,
		ExecutionExpiresAfter: 172800, // 方舟默认 48h
		Warnings:              warnings,
	}

	// ---- 4. 参数取值域（模型 × 任务类型矩阵） ----

	// resolution
	resStr := ""
	if raw, ok := rawPresent(m, "resolution"); ok {
		if err := json.Unmarshal(raw, &resStr); err != nil {
			return nil, arkBadRequest("resolution", "resolution must be a string")
		}
		resStr = strings.TrimSpace(resStr)
		if k, v, ok := suffixValue(suffix, "rs", "resolution"); ok {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("inline suffix --%s %s ignored: body field resolution=%s takes precedence", k, v, resStr))
		}
	} else if _, v, ok := suffixValue(suffix, "rs", "resolution"); ok {
		resStr = v
	}
	if resStr == "" {
		resStr = "720p" // 与站点默认档一致
	}
	resName := strings.ToLower(resStr)
	// 方舟取值域里存在、但本渠道（FREE 账号）拿不到的档位：明确 UnsupportedParameter，不回落默认。
	if resName == "1080p" || resName == "2k" || resName == "4k" {
		return nil, arkUnsupported("resolution", "resolution %s is not available on this channel (SekoVideo 2.0 on a FREE Seko account supports: %s)",
			resStr, strings.Join(model.freeResolutionNames(), ", "))
	}
	res, ok := model.resolution(resName)
	if !ok {
		return nil, arkBadRequest("resolution", "invalid resolution %q (supported: %s)", resStr, strings.Join(model.freeResolutionNames(), ", "))
	}
	if res.Membership != "FREE" {
		return nil, arkUnsupported("resolution", "resolution %s is not available on this channel (SekoVideo 2.0 on a FREE Seko account supports: %s)",
			resStr, strings.Join(model.freeResolutionNames(), ", "))
	}
	plan.Resolution = res

	// ratio
	ratioStr := ""
	if raw, ok := rawPresent(m, "ratio"); ok {
		if err := json.Unmarshal(raw, &ratioStr); err != nil {
			return nil, arkBadRequest("ratio", "ratio must be a string")
		}
		ratioStr = strings.TrimSpace(ratioStr)
		if k, v, ok := suffixValue(suffix, "rt", "ratio"); ok {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("inline suffix --%s %s ignored: body field ratio=%s takes precedence", k, v, ratioStr))
		}
	} else if _, v, ok := suffixValue(suffix, "rt", "ratio"); ok {
		ratioStr = v
	}
	if ratioStr == "" {
		ratioStr = "16:9" // 与站点 UI 默认一致
	}
	ratioStr = strings.ToLower(ratioStr)
	if ratioStr == "adaptive" {
		return nil, arkUnsupported("ratio", "ratio \"adaptive\" is not supported by this channel; specify one of 16:9, 9:16, 4:3, 3:4, 21:9, 1:1")
	}
	ratio, ok := ratioByName(ratioStr)
	if !ok || !containsInt(model.Ratios, ratio.ID) {
		return nil, arkBadRequest("ratio", "invalid ratio %q (supported: 16:9, 9:16, 4:3, 3:4, 21:9, 1:1)", ratioStr)
	}
	plan.Ratio = ratio

	// duration
	duration := 5
	if raw, ok := rawPresent(m, "duration"); ok {
		v, ok := decodeJSONInt(raw)
		if !ok {
			return nil, arkBadRequest("duration", "duration must be an integer")
		}
		duration = v
		if k, sv, ok := suffixValue(suffix, "dur", "duration"); ok {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("inline suffix --%s %s ignored: body field duration=%d takes precedence", k, sv, duration))
		}
	} else if _, sv, ok := suffixValue(suffix, "dur", "duration"); ok {
		v, err := strconv.Atoi(sv)
		if err != nil {
			return nil, arkBadRequest("duration", "invalid --%s value %q: must be an integer", "dur", sv)
		}
		duration = v
	}
	if duration == -1 {
		return nil, arkUnsupported("duration", "duration=-1 (model picks) is not supported by this channel; specify an integer 4–15")
	}
	if duration < model.MinSeconds || duration > model.MaxSeconds {
		return nil, arkBadRequest("duration", "duration=%d is out of range for %s (allowed: %d–%d)", duration, model.Name, model.MinSeconds, model.MaxSeconds)
	}
	plan.Duration = duration

	// frames
	if _, ok := rawPresent(m, "frames"); ok {
		return nil, arkUnsupported("frames", "frames is not supported by this channel; use duration (4–15 seconds)")
	}

	// generate_audio：上游固定出带音轨成片 ⇒ 只接受 true（或省略）
	if raw, ok := rawPresent(m, "generate_audio"); ok {
		b, ok := decodeJSONBool(raw)
		if !ok {
			return nil, arkBadRequest("generate_audio", "generate_audio must be a boolean")
		}
		if !b {
			return nil, arkUnsupported("generate_audio", "generate_audio=false is not supported by this channel: SekoVideo 2.0 always produces an audio track")
		}
	}

	// watermark
	wm := false
	if raw, ok := rawPresent(m, "watermark"); ok {
		b, ok := decodeJSONBool(raw)
		if !ok {
			return nil, arkBadRequest("watermark", "watermark must be a boolean")
		}
		wm = b
		if k, v, ok := suffixValue(suffix, "wm", "watermark"); ok {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("inline suffix --%s %s ignored: body field watermark=%v takes precedence", k, v, wm))
		}
	} else if _, sv, ok := suffixValue(suffix, "wm", "watermark"); ok {
		b, ok := parseSuffixBool(sv)
		if !ok {
			return nil, arkBadRequest("watermark", "invalid --wm value %q: must be true or false", sv)
		}
		wm = b
	}
	if wm {
		return nil, arkUnsupported("watermark", "watermark=true is not supported by this channel (outputs carry no watermark)")
	}

	// camera_fixed
	cf := false
	if raw, ok := rawPresent(m, "camera_fixed"); ok {
		b, ok := decodeJSONBool(raw)
		if !ok {
			return nil, arkBadRequest("camera_fixed", "camera_fixed must be a boolean")
		}
		cf = b
		if k, v, ok := suffixValue(suffix, "cf", "camerafixed"); ok {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("inline suffix --%s %s ignored: body field camera_fixed=%v takes precedence", k, v, cf))
		}
	} else if _, sv, ok := suffixValue(suffix, "cf", "camerafixed"); ok {
		b, ok := parseSuffixBool(sv)
		if !ok {
			return nil, arkBadRequest("camera_fixed", "invalid --cf value %q: must be true or false", sv)
		}
		cf = b
	}
	if cf {
		return nil, arkUnsupported("camera_fixed", "camera_fixed=true is not supported by this channel")
	}

	// seed：只接受 -1（随机，等于缺省含义）
	seedAny := false
	seedVal := -1
	if raw, ok := rawPresent(m, "seed"); ok {
		v, ok := decodeJSONInt(raw)
		if !ok {
			return nil, arkBadRequest("seed", "seed must be an integer")
		}
		seedAny, seedVal = true, v
		if k, sv, ok := suffixValue(suffix, "seed"); ok {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("inline suffix --%s %s ignored: body field seed=%d takes precedence", k, sv, v))
		}
	} else if _, sv, ok := suffixValue(suffix, "seed"); ok {
		v, err := strconv.Atoi(sv)
		if err != nil {
			return nil, arkBadRequest("seed", "invalid --seed value %q: must be an integer", sv)
		}
		seedAny, seedVal = true, v
	}
	if seedAny && seedVal != -1 {
		return nil, arkUnsupported("seed", "seed is not supported by this channel (only -1, meaning random, is accepted)")
	}

	// service_tier
	if raw, ok := rawPresent(m, "service_tier"); ok {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, arkBadRequest("service_tier", "service_tier must be a string")
		}
		if s != "" && s != "default" {
			return nil, arkUnsupported("service_tier", "service_tier=%q is not supported by this channel (only default)", s)
		}
	}

	// output_format
	if raw, ok := rawPresent(m, "output_format"); ok {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, arkBadRequest("output_format", "output_format must be a string")
		}
		if s != "" && s != "mp4" {
			return nil, arkUnsupported("output_format", "output_format=%q is not supported by this channel (only mp4)", s)
		}
	}

	// draft
	if raw, ok := rawPresent(m, "draft"); ok {
		b, ok := decodeJSONBool(raw)
		if !ok {
			return nil, arkBadRequest("draft", "draft must be a boolean")
		}
		if b {
			return nil, arkUnsupported("draft", "draft=true is not supported by this channel")
		}
	}

	// return_last_frame
	if raw, ok := rawPresent(m, "return_last_frame"); ok {
		b, ok := decodeJSONBool(raw)
		if !ok {
			return nil, arkBadRequest("return_last_frame", "return_last_frame must be a boolean")
		}
		if b {
			return nil, arkUnsupported("return_last_frame", "return_last_frame=true is not supported by this channel")
		}
	}

	// tools
	if raw, ok := rawPresent(m, "tools"); ok {
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil || len(arr) > 0 {
			return nil, arkUnsupported("tools", "tools are not supported by this channel")
		}
	}

	// omni_reference_task_type：只接受 auto（等于缺省）
	if raw, ok := rawPresent(m, "omni_reference_task_type"); ok {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, arkBadRequest("omni_reference_task_type", "omni_reference_task_type must be a string")
		}
		if s != "" && s != "auto" {
			return nil, arkUnsupported("omni_reference_task_type", "omni_reference_task_type=%q is not supported by this channel (only auto)", s)
		}
	}

	// priority：只接受 0（默认）
	if raw, ok := rawPresent(m, "priority"); ok {
		v, ok := decodeJSONInt(raw)
		if !ok {
			return nil, arkBadRequest("priority", "priority must be an integer")
		}
		if v != 0 {
			return nil, arkUnsupported("priority", "priority is not supported by this channel (only the default 0 is accepted)")
		}
	}

	// execution_expires_after
	if raw, ok := rawPresent(m, "execution_expires_after"); ok {
		v, ok := decodeJSONInt(raw)
		if !ok {
			return nil, arkBadRequest("execution_expires_after", "execution_expires_after must be an integer")
		}
		if v < 3600 || v > 259200 {
			return nil, arkBadRequest("execution_expires_after", "execution_expires_after=%d is out of range (allowed: 3600–259200)", v)
		}
		plan.ExecutionExpiresAfter = v
	}

	// safety_identifier
	if raw, ok := rawPresent(m, "safety_identifier"); ok {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, arkBadRequest("safety_identifier", "safety_identifier must be a string")
		}
		if len(s) > 64 {
			return nil, arkBadRequest("safety_identifier", "safety_identifier is too long (max 64 characters)")
		}
		plan.SafetyIdentifier = s
	}

	// callback_url
	if raw, ok := rawPresent(m, "callback_url"); ok {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, arkBadRequest("callback_url", "callback_url must be a string")
		}
		s = strings.TrimSpace(s)
		if s != "" {
			if u, err := url.Parse(s); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return nil, arkBadRequest("callback_url", "callback_url must be an absolute http(s) URL")
			}
			plan.CallbackURL = s
		}
	}

	// ---- 5. prompt 长度（上游 minTextCount=3 / maxTextCount=7000） ----
	if n := utf8.RuneCountInString(prompt); n == 0 {
		return nil, arkBadRequest("content", "prompt is empty after removing inline parameter suffixes")
	} else if n < model.PromptMin {
		return nil, arkBadRequest("content", "prompt is too short (min %d characters)", model.PromptMin)
	} else if n > model.PromptMax {
		return nil, arkBadRequest("content", "prompt is too long (max %d characters)", model.PromptMax)
	}

	return plan, nil
}

// ---- 上游观测 → canonical 状态 ----

const arkObsArtifactPending = "artifact_pending" // 内部观测值：上游报成功但产物还没出现

type arkObservation struct {
	Status   string // running | succeeded | failed | artifact_pending
	VideoURL string
	AudioURL string
	Duration float64
	Points   float64 // 上游 deductPoints 汇总（0 = 未观测到）
	Err      *arkTaskError
}

// observeArkDetail 把上游节点 detail 归一成观测值：
//   - 有产物（genFileUrl 非空）→ succeeded —— 不管状态词写的是什么（产物是硬证据，artifact_strict=true）；
//   - 失败态（TIMEOUT / FAIL* / ERROR / CANCEL / REJECT）→ failed（error.code=InternalServiceError，message 带上游状态词）；
//   - 成功态但无产物 → artifact_pending（产物闸门：不能判 succeeded，否则客户端拿到 video_url=null）；
//   - 其它（GENERATING / 未知状态词）→ running（未知状态收敛为非终态，绝不落终态）。
func observeArkDetail(d *NodeDetail) arkObservation {
	if d == nil {
		return arkObservation{Status: arkStatusRunning}
	}
	st := d.Node.GenStatus
	url := d.Node.GenFileURL
	audio := d.Node.GenAudioFileURL
	dur := d.Node.Duration
	var points float64
	for _, g := range d.Generations {
		if g.DeductPoints > 0 {
			points += g.DeductPoints
		}
	}
	if len(d.Generations) > 0 {
		g := d.Generations[0]
		if url == "" {
			url = g.GenFileURL
		}
		if audio == "" {
			audio = g.GenAudioFileURL
		}
		if dur == 0 {
			dur = g.Duration
		}
	}
	if strings.TrimSpace(url) != "" {
		return arkObservation{Status: arkStatusSucceeded, VideoURL: url, AudioURL: audio, Duration: dur, Points: points}
	}
	if genFailed(st) {
		return arkObservation{Status: arkStatusFailed, Points: points, Err: &arkTaskError{
			Code:    "InternalServiceError",
			Message: fmt.Sprintf("upstream generation failed (status=%s)", st),
		}}
	}
	if genCompleted(st) {
		return arkObservation{Status: arkObsArtifactPending}
	}
	return arkObservation{Status: arkStatusRunning}
}

func arkExpired(t *ArkTask, now int64) bool {
	if arkIsTerminal(t.Status) {
		return false
	}
	return now-t.CreatedAt > int64(t.ExecutionExpiresAfter)
}
