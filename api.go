package main

// api.go — 对外 HTTP 接口。
//
//	POST /v1/images/generations   OpenAI Images 风格（JSON；文生图；n=1/2/4；size 见 models.go ParseSize）
//	POST /v1/videos               视频生成任务（JSON；见 video.go）
//	GET  /v1/videos/{id}          视频任务状态 / 结果
//	GET  /v1/videos/{id}/content  视频成片下载
//	GET  /v1/models               OpenAI 风格模型列表（图片 + 视频）
//	GET  /healthz                 轻量健康检查（不碰上游）
//	GET  /panel                   管理面板（单文件控制台；/ 与 /panel/ 307 到此）
//	GET  /v1/stats、/admin/*      面板只读数据端点（凭据脱敏，见 panel.go）
//
// 错误一律 {"error":{"code":"<方舟码>","message":"..."}}；不回显上游地址/上游原始报文。

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const serviceVersion = "v0.5.12"

type Service struct {
	cfg           *Config
	sk            *Seko
	dl            *http.Client
	canvasMu      sync.Mutex
	canvasID      map[string]string
	canvasPending map[string]chan struct{}
	// 账号池（accounts.go）：config 账号 + 面板添加账号 + 禁用名单；轮询选号见 acctRegistry.pick。
	accts *acctRegistry
	// 面板可写状态（panel_state.go）：data/panel_state.json（面板账号 / 禁用名单 / 模型重定向）。
	pstore *panelStore
	// 视频任务（/v1/videos 自定义面的内存态任务表）：id → task；重启后丢失。
	videoMu sync.Mutex
	videos  map[string]*videoTask
	// 方舟协议面（/api/v3/contents/generations/tasks）：任务持久化在文件存储里（重启不丢）。
	ark              *arkStore
	arkHTTP          *http.Client // 回调出站客户端（SSRF 守卫）
	callbackSlots    chan struct{}
	callbackOverflow atomic.Bool
	callbackCtx      context.Context
	background       context.Context
	jobs             sync.WaitGroup

	// 产物转存（v0.4）：同一任务单飞下载 + 抓上游 mp4 的客户端。
	artifactHTTP  *http.Client
	artifactMu    sync.Mutex
	artifactBusy  map[string]chan struct{}
	artifactSlots chan struct{}

	// 管理面板（v0.5.3）：请求日志环 / 生图记录 / 积分缓存（见 panel.go）。
	panel *panelState

	// 每日登录积分自动领取（daily.go）：按账号名记录当日状态；dailyInflight 单飞；nowFn 可注入时钟（测试）。
	dailyMu       sync.Mutex
	daily         map[string]*dailyClaimState
	dailyInflight map[string]chan struct{}
	nowFn         func() time.Time

	// 参考图外链下载：SSRF 守卫客户端（只允许公网地址，见 ref.go）。
	refHTTP *http.Client

	// 限流（P1）：每把 API Key 一个令牌桶（与 api_keys 下标对齐；nil = 未开启）；
	// acctWaiting 是当前正在等待账号槽位的请求数（上限 max_waiting_requests）。
	apiLimiters []*tokenBucket
	acctWaiting atomic.Int64
}

func NewService(cfg *Config, sk *Seko) (*Service, error) {
	store, err := OpenArkStore(cfg.TaskStorePath)
	if err != nil {
		return nil, fmt.Errorf("open ark task store: %w", err)
	}
	pstore, err := openPanelStore(panelStatePath(cfg.TaskStorePath))
	if err != nil {
		return nil, fmt.Errorf("open panel state: %w", err)
	}
	svc := &Service{
		cfg:           cfg,
		sk:            sk,
		dl:            &http.Client{Timeout: 60 * time.Second},
		accts:         initAccounts(cfg.Accounts, pstore.snapshot(), cfg.MaxConcurrentPerAccount, log.Printf),
		pstore:        pstore,
		canvasID:      map[string]string{},
		canvasPending: make(map[string]chan struct{}),
		videos:        map[string]*videoTask{},
		ark:           store,
		arkHTTP:       newArkCallbackClient(),
		callbackSlots: make(chan struct{}, 4),
		callbackCtx:   context.Background(),
		background:    context.Background(),

		artifactBusy:  make(map[string]chan struct{}),
		artifactSlots: make(chan struct{}, 4),
		panel:         newPanelState(),
		daily:         map[string]*dailyClaimState{},
		dailyInflight: map[string]chan struct{}{},
		refHTTP: &http.Client{
			Timeout: 45 * time.Second,
			Transport: &http.Transport{
				Proxy:                 nil, // 直连，避免代理绕过 SSRF 守卫
				DialContext:           arkGuardedDialContext,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 15 * time.Second,
				IdleConnTimeout:       90 * time.Second,
			},
		},
		artifactHTTP: &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		}},
	}
	if cfg.APIKeyRateLimitRPM > 0 {
		svc.apiLimiters = make([]*tokenBucket, len(cfg.APIKeys))
		for i := range svc.apiLimiters {
			svc.apiLimiters[i] = newTokenBucket(cfg.APIKeyRateLimitRPM)
		}
	}
	return svc, nil
}

func (svc *Service) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/images/generations", svc.auth(svc.handleImagesGenerations))
	mux.HandleFunc("POST /v1/videos", svc.auth(svc.handleVideoCreate))
	mux.HandleFunc("GET /v1/videos/{id}", svc.auth(svc.handleVideoGet))
	mux.HandleFunc("GET /v1/videos/{id}/content", svc.auth(svc.handleVideoContent))
	mux.HandleFunc("GET /v1/models", svc.auth(svc.handleModels))
	mux.HandleFunc("GET /healthz", svc.handleHealthz)

	// 方舟（Seedance 原生）视频生成协议面：路径逐字等于原生，不加前缀、不加路径段。
	mux.HandleFunc("POST /api/v3/contents/generations/tasks", svc.arkAuth(svc.handleArkCreate))
	mux.HandleFunc("GET /api/v3/contents/generations/tasks", svc.arkAuth(svc.handleArkList))
	mux.HandleFunc("GET /api/v3/contents/generations/tasks/{id}", svc.arkAuth(svc.handleArkGet))
	mux.HandleFunc("DELETE /api/v3/contents/generations/tasks/{id}", svc.arkAuth(svc.handleArkDelete))

	// 产物转存下载（capability URL：路径里的签名即凭证，不查 API Key）。
	mux.HandleFunc("GET /files/{id}/{sig}/{name}", svc.handleArkFile)

	// 管理面板 + 只读数据端点：配置了 panel_auth 时统一走 Basic Auth（P1）；凭据脱敏；详见 panel.go。
	mux.HandleFunc("GET /panel", svc.panelAuth(svc.handlePanel))
	mux.HandleFunc("GET /panel/{$}", svc.panelAuth(svc.handlePanelSlash))
	mux.HandleFunc("GET /{$}", svc.panelAuth(svc.handleRootRedirect))
	mux.HandleFunc("GET /v1/stats", svc.panelAuth(svc.handlePanelStats))
	mux.HandleFunc("GET /admin/config", svc.panelAuth(svc.handleAdminConfig))
	mux.HandleFunc("GET /admin/logs", svc.panelAuth(svc.handleAdminLogs))
	mux.HandleFunc("GET /admin/errors", svc.panelAuth(svc.handleAdminErrors))
	mux.HandleFunc("POST /admin/accounts/refresh", svc.panelAuth(svc.handleAdminRefreshAccounts))
	mux.HandleFunc("POST /admin/accounts/{name}/refresh", svc.panelAuth(svc.handleAdminRefreshAccount))
	mux.HandleFunc("POST /admin/accounts/claim-daily", svc.panelAuth(svc.handleAdminClaimDaily))
	mux.HandleFunc("POST /admin/accounts/{name}/claim-daily", svc.panelAuth(svc.handleAdminClaimDailyAccount))
	// 账号池运维（对齐 miora2api 面板）：添加 / 删除 / 禁用 / 启用 / 对账（见 panel_accounts.go）
	mux.HandleFunc("POST /admin/accounts", svc.panelAuth(svc.handleAdminAddAccount))
	mux.HandleFunc("DELETE /admin/accounts/{name}", svc.panelAuth(svc.handleAdminDeleteAccount))
	mux.HandleFunc("POST /admin/accounts/{name}/disable", svc.panelAuth(svc.handleAdminDisableAccount))
	mux.HandleFunc("POST /admin/accounts/{name}/enable", svc.panelAuth(svc.handleAdminEnableAccount))
	mux.HandleFunc("POST /admin/accounts/reconcile", svc.panelAuth(svc.handleAdminReconcile))
	// 积分流水：本地余额流水（观测留痕）+ 上游积分明细（官方流水）
	mux.HandleFunc("GET /admin/points/history", svc.panelAuth(svc.handleAdminPointsHistory))
	mux.HandleFunc("GET /admin/points/logs", svc.panelAuth(svc.handleAdminPointsLogs))
	// 模型重定向
	mux.HandleFunc("GET /admin/model-redirect", svc.panelAuth(svc.handleAdminModelRedirectGet))
	mux.HandleFunc("PUT /admin/model-redirect", svc.panelAuth(svc.handleAdminModelRedirectPut))

	return svc.withRequestLog(mux)
}

// ---- 鉴权 ----

// bearerKey 取 Authorization: Bearer <key> 里的 key（大小写不敏感地认 scheme）。
func bearerKey(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const p = "bearer "
	if len(h) <= len(p) || !strings.EqualFold(h[:len(p)], p) {
		return ""
	}
	return strings.TrimSpace(h[len(p):])
}

// apiKeyIndex 返回 key 在 api_keys 白名单里的下标（常数时间比较）；未授权 -1。
func (svc *Service) apiKeyIndex(key string) int {
	if key == "" {
		return -1
	}
	for i, k := range svc.cfg.APIKeys {
		if subtle.ConstantTimeCompare([]byte(k), []byte(key)) == 1 {
			return i
		}
	}
	return -1
}

// authorizedKey 校验 key 是否在 api_keys 白名单里（常数时间比较）。
func (svc *Service) authorizedKey(key string) bool { return svc.apiKeyIndex(key) >= 0 }

func (svc *Service) authorized(r *http.Request) bool { return svc.authorizedKey(bearerKey(r)) }

// allowKeyRequest 消耗下标 idx 对应 API Key 的一个限流令牌；未开启限流时恒允许。
func (svc *Service) allowKeyRequest(idx int) (bool, int) {
	if idx < 0 || idx >= len(svc.apiLimiters) || svc.apiLimiters[idx] == nil {
		return true, 0
	}
	return svc.apiLimiters[idx].allow(time.Now())
}

func (svc *Service) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		idx := svc.apiKeyIndex(bearerKey(r))
		if idx < 0 {
			writeAPIError(w, &apiError{Status: http.StatusUnauthorized, Code: codeAuth, Message: "invalid or missing API key"})
			return
		}
		if ok, retry := svc.allowKeyRequest(idx); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			writeAPIError(w, &apiError{Status: http.StatusTooManyRequests, Code: codeRateLimit, Message: "api key rate limit exceeded, retry later"})
			return
		}
		next(w, r)
	}
}

// ---- /v1/models & /healthz ----

func (svc *Service) handleModels(w http.ResponseWriter, r *http.Request) {
	type modelObj struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	data := make([]modelObj, 0, len(Models)+len(VideoModels))
	for _, m := range Models {
		data = append(data, modelObj{ID: m.Name, Object: "model", Created: 1797879191, OwnedBy: "seko"})
	}
	for _, m := range VideoModels {
		data = append(data, modelObj{ID: m.Name, Object: "model", Created: 1797880800, OwnedBy: "seko"})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

func (svc *Service) handleHealthz(w http.ResponseWriter, r *http.Request) {
	accts := make([]map[string]any, 0, svc.accts.count())
	for _, e := range svc.accts.list() {
		accts = append(accts, map[string]any{"name": e.Acc.Name, "canvas_configured": e.Acc.CanvasID != "", "disabled": e.Disabled})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":   "ok",
		"version":  serviceVersion,
		"models":   videoModelNames(),
		"accounts": accts,
	})
}

// ---- /v1/images/generations ----

type imageGenRequest struct {
	Model          string          `json:"model"`
	Prompt         string          `json:"prompt"`
	N              int             `json:"n"`
	Size           string          `json:"size"`
	ResponseFormat string          `json:"response_format"`
	Image          json.RawMessage `json:"image"`
	Mask           json.RawMessage `json:"mask"`
	Watermark      *bool           `json:"watermark"`
	// vendor extras（非 OpenAI 字段，显式给了才生效）
	AspectRatio string `json:"aspect_ratio"`
	Ratio       string `json:"ratio"`
	Resolution  string `json:"resolution"`
	Background  string `json:"background"`
	Quality     string `json:"quality"` // 画质档 low|medium|high|xhigh|max 或 1-5（仅支持 supportImageQuality 的模型；缺省 = 模型默认画质）
	// 本服务不支持、给了就 400 的字段
	SequentialImageGeneration json.RawMessage `json:"sequential_image_generation"`
}

type imageDatum struct {
	URL     string `json:"url,omitempty"`
	B64JSON string `json:"b64_json,omitempty"`
}

type imageUsage struct {
	GeneratedImages int     `json:"generated_images"`
	Points          float64 `json:"points"`
}

type imageGenResponse struct {
	Created       int64        `json:"created"`
	Data          []imageDatum `json:"data"`
	Model         string       `json:"model"`
	Usage         imageUsage   `json:"usage"`
	Size          string       `json:"size,omitempty"`
	SizeRequested string       `json:"size_requested,omitempty"`
	SizeApplied   string       `json:"size_applied,omitempty"`
}

func rawEmpty(raw json.RawMessage) bool {
	switch string(bytes.TrimSpace(raw)) {
	case "", "null", "[]", `""`:
		return true
	}
	return false
}

// 读完尾部，防止有效对象之后追加第二个 JSON 值或超限空白。
func decodeRequestBody(body io.Reader, dst any) error {
	dec := json.NewDecoder(body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// Token 在尾部全是空白时会反复扫描旧缓冲，改为逐块消费。
	tail := io.MultiReader(dec.Buffered(), body)
	var buf [4096]byte
	for {
		n, err := tail.Read(buf[:])
		if err != nil && err != io.EOF {
			return err
		}
		for _, b := range buf[:n] {
			switch b {
			case ' ', '\t', '\n', '\r':
			default:
				return errors.New("unexpected trailing JSON")
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

// maxImageGenBodyBytes 生图请求体上限（参考图以 data URL 内联时最大 14 × 7 MiB base64；nginx 侧 client_max_body_size 32m 兜底）。
const maxImageGenBodyBytes = 24 << 20

func (svc *Service) handleImagesGenerations(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	r.Body = http.MaxBytesReader(w, r.Body, maxImageGenBodyBytes)
	var req imageGenRequest
	if err := decodeRequestBody(r.Body, &req); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeAPIError(w, &apiError{Status: http.StatusRequestEntityTooLarge, Code: codeInvalidParameter,
				Message: fmt.Sprintf("request body too large (limit %d MiB)", maxImageGenBodyBytes>>20)})
			return
		}
		writeAPIError(w, errInvalid("request body must be a JSON object"))
		return
	}

	modelName := strings.TrimSpace(req.Model)
	if modelName == "" {
		modelName = svc.cfg.DefaultModel
	}
	modelName = svc.redirectModel(modelName)
	model := FindModel(modelName)
	if model == nil {
		writeAPIError(w, &apiError{Status: http.StatusNotFound, Code: codeNotFound,
			Message: fmt.Sprintf("model %q is not available; supported: %s", modelName, modelListString())})
		return
	}

	// 参考图（图生图 / 多图生图）：image 字段解析为 data URL / http(s) URL / 裸 base64 列表（见 ref.go）。
	refInputs, err := parseRefImages(req.Image, model)
	if err != nil {
		writeAPIError(w, errInvalid("%s", err.Error()))
		return
	}
	// mask 仍不支持：NB3 的 gen-image 没有 mask 参数（重绘走的是另一个 edit-tool 模型），显式 400 不静默丢。
	if !rawEmpty(req.Mask) {
		writeAPIError(w, errInvalid("mask is not supported by %s: reference images are passed via the image field instead", model.Name))
		return
	}
	if !rawEmpty(req.SequentialImageGeneration) {
		writeAPIError(w, errInvalid("sequential_image_generation is not supported by %s", model.Name))
		return
	}
	if req.Watermark != nil && *req.Watermark {
		writeAPIError(w, errInvalid("watermark=true is not supported by %s (outputs carry no watermark)", model.Name))
		return
	}

	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		writeAPIError(w, errInvalid("prompt is required"))
		return
	}
	if n := utf8.RuneCountInString(prompt); n < model.PromptMin {
		writeAPIError(w, errInvalid("prompt is too short (min %d characters)", model.PromptMin))
		return
	} else if model.PromptMax > 0 && n > model.PromptMax {
		writeAPIError(w, errInvalid("prompt is too long (max %d characters)", model.PromptMax))
		return
	}

	// size：size 主体 + 显式 ratio/resolution 覆盖（后者优先，解析器按 token 顺序覆盖）。
	merged := req.Size
	for _, extra := range []string{req.AspectRatio, req.Ratio, req.Resolution} {
		if e := strings.TrimSpace(extra); e != "" {
			if merged != "" {
				merged += "|"
			}
			merged += e
		}
	}
	plan, err := ParseSize(merged, model)
	if err != nil {
		writeAPIError(w, errInvalid("%s", err.Error()))
		return
	}

	count, err := CheckCount(req.N, model)
	if err != nil {
		writeAPIError(w, errInvalid("%s", err.Error()))
		return
	}

	bgType, err := ParseBackground(req.Background)
	if err != nil {
		writeAPIError(w, errInvalid("%s", err.Error()))
		return
	}
	if bgType != 0 {
		// 只有 supportImageBackgroundType 非空的模型（NB3 / 即梦5.5 / G2.5·G2.6 系列）接受 backgroundType；
		// 其余模型显式 400，不静默丢弃（画布前端同样只在模型支持时才下发）。
		if !model.SupportsBackground() {
			writeAPIError(w, errInvalid("background is not supported by %s", model.Name))
			return
		}
		if !containsInt(model.Backgrounds, bgType) {
			writeAPIError(w, errInvalid("background %q is not supported by %s", req.Background, model.Name))
			return
		}
	}

	// 画质档：仅 supportImageQuality 非空的模型接受 quality；支持画质的模型缺省用其默认画质（medium）。
	quality, err := ParseQuality(req.Quality)
	if err != nil {
		writeAPIError(w, errInvalid("%s", err.Error()))
		return
	}
	if !model.SupportsQuality() {
		if quality != 0 {
			writeAPIError(w, errInvalid("quality is not supported by %s (fixed quality)", model.Name))
			return
		}
		quality = 0
	} else {
		quality = model.EffectiveQuality(quality)
		if !containsInt(model.Qualities, quality) {
			writeAPIError(w, errInvalid("quality %q is not supported by %s (supported: %s)",
				req.Quality, model.Name, strings.Join(qualityListNames(model.Qualities), ", ")))
			return
		}
	}

	respFormat := strings.ToLower(strings.TrimSpace(req.ResponseFormat))
	if respFormat != "b64_json" {
		respFormat = "url" // 缺省/非法值统一按 url
	}

	// 账号与并发闸（排队超过 max_waiting_requests 直接 429）
	acc, sem := svc.pickAccount()
	if acc == nil {
		writeAPIError(w, &apiError{Status: http.StatusServiceUnavailable, Code: codeInternal, Message: "no enabled account available"})
		return
	}
	setReqAccount(r, acc.Name)
	ctx := r.Context()
	if acquired, limited := svc.acquireAccountSlot(ctx, sem); limited {
		w.Header().Set("Retry-After", "5")
		writeAPIError(w, &apiError{Status: http.StatusTooManyRequests, Code: codeRateLimit, Message: "too many requests waiting for an account slot, retry later"})
		return
	} else if !acquired {
		writeAPIError(w, &apiError{Status: http.StatusRequestTimeout, Code: codeTimeout, Message: "request canceled while waiting for a free account slot"})
		return
	}
	defer func() { <-sem }()

	canvasID, err := svc.canvasFor(ctx, acc)
	if err != nil {
		log.Printf("canvas lookup failed account=%s err=%v", acc.Name, err)
		writeAPIError(w, &apiError{Status: http.StatusBadGateway, Code: codeInternal, Message: "upstream account has no usable canvas"})
		return
	}

	cost := model.PointsFor(plan.Res.Type, quality) * count
	if ok, err := svc.sk.CheckPoints(ctx, acc, cost); err == nil && !ok {
		w.Header().Set("Retry-After", "60")
		writeAPIError(w, &apiError{Status: http.StatusTooManyRequests, Code: codeRateLimit, Message: "upstream account has insufficient points"})
		return
	} else if err != nil {
		log.Printf("points check failed account=%s err=%v (continuing)", acc.Name, err)
	}

	// 参考图物化：上传 OSS → 建画布节点 → 得到 refNodeIds（单张=图生图，多张=多图参考）。
	refNodeIDs, err := svc.materializeRefNodes(ctx, acc, canvasID, refInputs)
	if err != nil {
		var re *refImageError
		if errors.As(err, &re) {
			writeAPIError(w, errInvalid("%s", re.msg))
			return
		}
		var ue *refUpstreamError
		if errors.As(err, &ue) {
			log.Printf("ref materialize failed stage=%q account=%s err=%v", ue.stage, acc.Name, ue.err)
			writeAPIError(w, svc.mapUpstreamErr(ue.err, ue.stage))
			return
		}
		writeAPIError(w, svc.mapUpstreamErr(err, "prepare reference images"))
		return
	}
	if refNodeIDs == nil {
		refNodeIDs = []string{}
	}

	genReq := GenImageReq{
		Prompt:         prompt,
		CanvasID:       canvasID,
		VisionRatioID:  plan.Ratio.ID,
		ImageModel:     model.Upstream,
		RefNodeIDs:     refNodeIDs,
		ResolutionType: plan.Res.Type,
		Count:          count,
	}
	if bgType != 0 {
		genReq.BackgroundType = &bgType
	}
	if quality != 0 {
		genReq.ImageQuality = &quality
	}

	sub, err := svc.sk.GenImage(ctx, acc, genReq)
	if err != nil {
		writeAPIError(w, svc.mapUpstreamErr(err, "submit generation"))
		return
	}
	nodeID := sub.NodeID
	log.Printf("gen submitted model=%s size=%s ratio=%s/%s n=%d bg=%d quality=%d refs=%d account=%s node=%s",
		model.Name, req.Size, plan.Ratio.Name, plan.Res.Name, count, bgType, quality, len(refNodeIDs), acc.Name, nodeID)

	detail, err := svc.pollNode(ctx, acc, nodeID, count)
	if err != nil {
		writeAPIError(w, svc.mapUpstreamErr(err, "poll generation"))
		return
	}
	if genFailed(detail.Node.GenStatus) {
		writeAPIError(w, &apiError{Status: http.StatusBadGateway, Code: codeInternal,
			Message: fmt.Sprintf("upstream generation failed (status=%s)", detail.Node.GenStatus)})
		return
	}

	var gens []GenItem
	for _, g := range detail.Generations {
		if g.GenFileURL != "" && (g.GenStatus == "" || genCompleted(g.GenStatus)) {
			gens = append(gens, g)
		}
	}
	if len(gens) == 0 && detail.Node.GenFileURL != "" {
		gens = append(gens, GenItem{GenFileURL: detail.Node.GenFileURL, DeductPoints: float64(cost)})
	}
	if len(gens) == 0 {
		writeAPIError(w, &apiError{Status: http.StatusBadGateway, Code: codeInternal, Message: "upstream returned no image (empty result)"})
		return
	}

	// 组装产物
	data := make([]imageDatum, 0, len(gens))
	var dimsW, dimsH int
	var points float64
	for i, g := range gens {
		points += g.DeductPoints
		if respFormat == "b64_json" {
			b, err := svc.download(ctx, g.GenFileURL)
			if err != nil {
				log.Printf("download failed node=%s idx=%d err=%T", nodeID, i, err)
				writeAPIError(w, &apiError{Status: http.StatusBadGateway, Code: codeInternal, Message: "failed to fetch generated image bytes"})
				return
			}
			if i == 0 {
				dimsW, dimsH, _ = imageDims(b)
			}
			data = append(data, imageDatum{B64JSON: base64.StdEncoding.EncodeToString(b)})
		} else {
			data = append(data, imageDatum{URL: g.GenFileURL})
		}
	}

	// 产物事实：实际像素（决定 size / size_applied）
	if points == 0 {
		points = float64(cost)
	}
	resp := imageGenResponse{
		Created: time.Now().Unix(),
		Data:    data,
		Model:   modelName, // 回显客户端原名（含别名）
		Usage:   imageUsage{GeneratedImages: len(data), Points: points},
	}
	if respFormat != "b64_json" {
		if w, h, ok := svc.probeDims(ctx, gens[0].GenFileURL); ok {
			dimsW, dimsH = w, h
		}
	}
	if dimsW > 0 && dimsH > 0 {
		resp.Size = fmt.Sprintf("%dx%d", dimsW, dimsH)
		resp.SizeRequested = strings.TrimSpace(req.Size)
		applied := plan.Applied
		if plan.Pixels && plan.WantW == dimsW && plan.WantH == dimsH {
			applied = "exact"
		}
		if applied == "" {
			applied = "ratio_only"
		}
		resp.SizeApplied = applied
	}

	log.Printf("gen done model=%s requested=%q n=%d node=%s elapsed=%s points=%.0f size=%s",
		model.Name, req.Size, len(data), nodeID, time.Since(start).Round(time.Millisecond), points, resp.Size)
	if svc.panel != nil {
		firstURL := ""
		if len(data) > 0 {
			firstURL = data[0].URL
		}
		svc.panel.recordImage(imageGenRecord{
			TS:            time.Now().Unix(),
			Model:         model.Name,
			Account:       acc.Name,
			Refs:          len(refInputs),
			Count:         len(data),
			Size:          resp.Size,
			SizeRequested: resp.SizeRequested,
			SizeApplied:   resp.SizeApplied,
			Points:        points,
			ElapsedMS:     time.Since(start).Milliseconds(),
			Prompt:        truncateRunes(prompt, 300),
			URL:           firstURL,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func modelListString() string {
	names := make([]string, 0, len(Models))
	for _, m := range Models {
		names = append(names, m.Name)
	}
	if len(names) > 8 {
		return strings.Join(names[:8], ", ") + fmt.Sprintf(", … (%d image models; GET /v1/models for the full list)", len(names))
	}
	return strings.Join(names, ", ")
}

// qualityListNames 把画质 id 列表翻成英文档位名（错误信息用）。
func qualityListNames(ids []int) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if n := QualityName(id); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// pickAccount 轮询选号（跳过禁用账号），返回账号拷贝与其并发闸；无可选账号 → (nil, nil)。
func (svc *Service) pickAccount() (*Account, chan struct{}) {
	return svc.accts.pick()
}

// redirectModel 按面板「模型重定向」规则改写请求里的模型名（无规则/无命中 → 原名，热生效）。
func (svc *Service) redirectModel(name string) string {
	if svc.pstore == nil || name == "" {
		return name
	}
	return applyModelRedirect(name, svc.pstore.modelRedirectRules())
}

func acquireSlot(ctx context.Context, sem chan struct{}) bool {
	select {
	case sem <- struct{}{}:
		// 槽位与取消同时就绪时，select 可能选中发送。
		if ctx.Err() != nil {
			<-sem
			return false
		}
		return true
	case <-ctx.Done():
		return false
	}
}

// acquireAccountSlot 取账号并发槽：有界等待。
//   - 槽位空闲：立即拿到（不进等待计数）；
//   - 需要排队：先占一个等待名额（上限 max_waiting_requests，<0/0 = 不限）；占不到 → (false, limited=true)；
//   - ctx 取消 → (false, false)，与旧语义一致。
//
// 返回 acquired / limited（limited=true 表示排队已满，应由调用方回 429 + Retry-After）。
func (svc *Service) acquireAccountSlot(ctx context.Context, sem chan struct{}) (acquired, limited bool) {
	if ctx.Err() != nil {
		return false, false
	}
	// 快路径：不排队就不占等待名额。
	select {
	case sem <- struct{}{}:
		if ctx.Err() != nil {
			<-sem
			return false, false
		}
		return true, false
	default:
	}
	if !svc.enterAcctWait() {
		return false, true
	}
	defer svc.acctWaiting.Add(-1)
	return acquireSlot(ctx, sem), false
}

func (svc *Service) enterAcctWait() bool {
	maxWait := int64(svc.cfg.MaxWaitingRequests)
	for {
		n := svc.acctWaiting.Load()
		if maxWait > 0 && n >= maxWait {
			return false
		}
		if svc.acctWaiting.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// canvasFor 取账号的画布 id：优先配置；否则拉一次画布列表取第一条并缓存。
func (svc *Service) canvasFor(ctx context.Context, acc *Account) (string, error) {
	if acc.CanvasID != "" {
		return acc.CanvasID, nil
	}
	for {
		svc.canvasMu.Lock()
		if id, ok := svc.canvasID[acc.Name]; ok {
			svc.canvasMu.Unlock()
			return id, nil
		}
		if done := svc.canvasPending[acc.Name]; done != nil {
			svc.canvasMu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		done := make(chan struct{})
		svc.canvasPending[acc.Name] = done
		svc.canvasMu.Unlock()

		ids, err := svc.sk.ListCanvases(ctx, acc)
		var id string
		if err == nil {
			if len(ids) == 0 {
				err = errors.New("no canvas found")
			} else {
				id = ids[0]
			}
		}
		svc.canvasMu.Lock()
		if err == nil {
			svc.canvasID[acc.Name] = id
		}
		delete(svc.canvasPending, acc.Name)
		close(done)
		svc.canvasMu.Unlock()
		return id, err
	}
}

// detailTerminal 判定一次生成是否到达终态。
//
// 实测（2026-12-22）：count=2/4 时节点级 genStatus 会先翻成 GENERATING_COMPLETED，
// 但 detail.generations[] 里其余图片仍在生成（completedGenCount 只到 1）——
// 只盯 node.genStatus 会提前返回 1 张。因此必须等 generations 全部终态、且张数达到请求的 count。
func detailTerminal(d *NodeDetail, want int) bool {
	if genFailed(d.Node.GenStatus) {
		return true
	}
	if want < 1 {
		want = 1
	}
	gens := d.Generations
	if len(gens) == 0 {
		return genCompleted(d.Node.GenStatus) && d.Node.GenFileURL != ""
	}
	terminal := 0
	for _, g := range gens {
		if genCompleted(g.GenStatus) && g.GenFileURL != "" {
			terminal++
		} else if genFailed(g.GenStatus) {
			terminal++
		}
	}
	if terminal < len(gens) {
		return false
	}
	if len(gens) >= want {
		return true
	}
	return genCompleted(d.Node.GenStatus)
}

// pollNode 让在途请求也受生成期限约束，保留持续上游错误与等待超时的区别。
func (svc *Service) pollNode(parent context.Context, acc *Account, nodeID string, want int) (*NodeDetail, error) {
	ctx, cancel := context.WithTimeout(parent, svc.cfg.GenerationTimeout())
	defer cancel()
	var lastErr error
	for ctx.Err() == nil {
		d, err := svc.sk.NodeDetail(ctx, acc, nodeID)
		if err != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil && detailTerminal(d, want) {
			return d, nil
		}
		lastErr = err
		t := time.NewTimer(svc.cfg.PollInterval())
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
	if parent.Err() == nil && lastErr != nil {
		return nil, errors.New("poll timeout after upstream error")
	}
	return nil, ctx.Err()
}

// mapUpstreamErr 按「谁的错」翻译上游错误；message 不回显上游原文。
func (svc *Service) mapUpstreamErr(err error, stage string) *apiError {
	var ue *UpstreamError
	if errors.As(err, &ue) {
		log.Printf("upstream error stage=%s http=%d biz=%d", stage, ue.HTTPStatus, ue.BizCode)
		switch {
		case ue.BizCode == 401 || ue.HTTPStatus == 401:
			return &apiError{Status: http.StatusBadGateway, Code: codeInternal, Message: "upstream account credentials are no longer valid"}
		case ue.BizCode == 403 || ue.HTTPStatus == 403:
			return &apiError{Status: http.StatusBadGateway, Code: codeInternal, Message: "upstream account is not permitted for this operation"}
		case ue.BizCode == 429 || ue.HTTPStatus == 429:
			return &apiError{Status: http.StatusTooManyRequests, Code: codeRateLimit, Message: "upstream is rate limiting, retry later"}
		case ue.BizCode == 400 || ue.HTTPStatus == 400 || ue.BizCode == 422:
			return &apiError{Status: http.StatusBadRequest, Code: codeInvalidParameter, Message: "upstream rejected the request parameters"}
		case ue.HTTPStatus >= 500:
			return &apiError{Status: http.StatusBadGateway, Code: codeInternal, Message: "upstream service error"}
		default:
			return &apiError{Status: http.StatusBadGateway, Code: codeInternal, Message: "upstream generation failed"}
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &apiError{Status: http.StatusGatewayTimeout, Code: codeTimeout, Message: "generation timed out waiting for upstream"}
	}
	if errors.Is(err, context.Canceled) {
		return &apiError{Status: http.StatusRequestTimeout, Code: codeTimeout, Message: "request canceled"}
	}
	log.Printf("upstream internal error stage=%s err=%v", stage, err)
	return &apiError{Status: http.StatusBadGateway, Code: codeInternal, Message: "upstream generation failed"}
}

// ---- 图片字节读取 ----

// download 拉取上游成片（直链，不带鉴权），上限 32MB。
func (svc *Service) download(ctx context.Context, u string) ([]byte, error) {
	return svc.downloadLimit(ctx, u, 32<<20)
}

// dimsProbeBytes 是 probeDims 读取的文件头窗口。
//
// 不能只取 64KiB：上游产物 JPEG 带 C2PA 清单（APP11/JUMBF 段），清单随参考图数量增长——
// 实测无参考 ~16KB、单图参考 ~44KB、双图参考 65KB+37KB≈102KB ⇒ SOF 帧头落在 64KiB 之后，
// 只读 64KiB 会解析不到宽高（响应里 size/size_applied 缺失）。2MiB 足以覆盖 14 张参考图的清单。
const dimsProbeBytes = 2 << 20

// probeDims 只读文件头拿宽高（Range 取前 dimsProbeBytes；服务端忽略 Range 时也只读这么多就断开）。
func (svc *Service) probeDims(ctx context.Context, u string) (int, int, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, 0, false
	}
	req.Header.Set("user-agent", browserUA)
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", dimsProbeBytes-1))
	resp, err := svc.dl.Do(req)
	if err != nil {
		return 0, 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, 0, false
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, dimsProbeBytes))
	return imageDims(b)
}

// imageDims 从文件头解析宽高（JPEG / PNG / WebP）。
func imageDims(b []byte) (int, int, bool) {
	if len(b) < 12 {
		return 0, 0, false
	}
	switch {
	case b[0] == 0xFF && b[1] == 0xD8:
		i := 2
		for i+9 < len(b) {
			if b[i] != 0xFF {
				i++
				continue
			}
			m := b[i+1]
			if m == 0xD8 || m == 0x01 || (m >= 0xD0 && m <= 0xD7) {
				i += 2
				continue
			}
			if m == 0xD9 || m == 0xDA {
				break
			}
			segLen := int(binary.BigEndian.Uint16(b[i+2 : i+4]))
			if segLen < 2 {
				break
			}
			if m >= 0xC0 && m <= 0xCF && m != 0xC4 && m != 0xC8 && m != 0xCC {
				h := int(binary.BigEndian.Uint16(b[i+5 : i+7]))
				w := int(binary.BigEndian.Uint16(b[i+7 : i+9]))
				if w > 0 && h > 0 {
					return w, h, true
				}
				return 0, 0, false
			}
			i += 2 + segLen
		}
	case b[0] == 0x89 && b[1] == 'P' && b[2] == 'N' && b[3] == 'G' && len(b) >= 24:
		w := int(binary.BigEndian.Uint32(b[16:20]))
		h := int(binary.BigEndian.Uint32(b[20:24]))
		if w > 0 && h > 0 {
			return w, h, true
		}
	case len(b) >= 30 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		if string(b[12:16]) == "VP8X" {
			w := 1 + (int(b[24]) | int(b[25])<<8 | int(b[26])<<16)
			h := 1 + (int(b[27]) | int(b[28])<<8 | int(b[29])<<16)
			if w > 0 && h > 0 {
				return w, h, true
			}
		}
	}
	return 0, 0, false
}
