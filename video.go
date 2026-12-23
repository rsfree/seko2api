package main

// video.go — 视频生成对外接口（OpenAI /v1/videos 风格的异步任务面）。
//
//	POST /v1/videos                  创建任务 → {id, object:"video", status:"queued", created_at, ...}
//	GET  /v1/videos/{id}             查询任务 → status: queued|in_progress|completed|failed
//	GET  /v1/videos/{id}/content     任务完成后下载 mp4（本服务代理上游直链）
//
// 上游链路（实测 2026-12-22，CDP 抓包 + 纯 HTTP 复现）：
//   POST /seko-api/seko-canvas/v1/canvas-node/multi-ref-video   提交（全能参考 / 参考生视频）
//   GET  /seko-api/seko-canvas/v1/canvas-node/{nodeId}/detail   轮询 → node.genFileUrl(mp4) + node.genAudioFileUrl(mp3)
//
// 视频是长任务（实测 720P·5s 约 1 分 40 秒才完成），所以对外做成「提交拿 id → 轮询查结果」，
// 而不是像 /v1/images/generations 那样同步等结果。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// VideoResDef 是视频分辨率档位（上游 visionResolutions.id 与按秒积分价）。
type VideoResDef struct {
	Name         string  // 对外名：480p / 720p / 1080p / 2k
	Type         int     // 上游 resolutionType（visionResolutions.id：6=480P 1=720P 2=1080P 3=2K 5=4K）
	PointsPerSec float64 // settings.resolutionVideoModels[].deductPointsWithVideoDuration 推导（线性）
	Membership   string  // FREE / BASIC：非 FREE 档位在免费账号上不可用（站点 UI 会弹订阅页）
}

// VideoModelDef 是一个对外视频模型。
type VideoModelDef struct {
	Name        string // 对外主名，如 seko-video-2.0
	Aliases     []string
	Upstream    string // settings.resolutionVideoModels[].code（实测多档同 code）
	DisplayName string
	Ratios      []int // 支持的 visionRatioId（与图片共用同一套比例枚举）
	Resolutions []VideoResDef
	MinSeconds  int
	MaxSeconds  int
	PromptMin   int
	PromptMax   int
}

func (m *VideoModelDef) Matches(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == strings.ToLower(m.Name) || n == strings.ToLower(m.Upstream) {
		return true
	}
	for _, a := range m.Aliases {
		if n == strings.ToLower(a) {
			return true
		}
	}
	return false
}

// Points 返回该档位 × 时长的积分消耗（线性：实测 480p=1/秒，720p=2/秒，1080p=3/秒，2k=4/秒）。
func (r VideoResDef) Points(seconds int) int {
	return int(math.Round(r.PointsPerSec * float64(seconds)))
}

func (m *VideoModelDef) resolution(name string) (VideoResDef, bool) {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, r := range m.Resolutions {
		if r.Name == n {
			return r, true
		}
	}
	return VideoResDef{}, false
}

func (m *VideoModelDef) freeResolutionNames() []string {
	out := make([]string, 0, len(m.Resolutions))
	for _, r := range m.Resolutions {
		if r.Membership == "FREE" {
			out = append(out, r.Name)
		}
	}
	return out
}

// VideoModels 是对外暴露的视频模型（顺序即 /v1/models 顺序）。
//
// 取值依据：settings.resolutionVideoModels 中 code=Seko-2-0-r2v（SekoVideo 2.0 · 全能参考）的四档
// resolutionType 及其 deductPointsWithVideoDuration；minTextCount=3 / maxTextCount=7000；时长 4–15s。
var VideoModels = []*VideoModelDef{
	{
		Name:        "seko-video-2.0",
		Aliases:     []string{"seko-video", "seko-video-2", "video-2.0", "SekoVideo 2.0", "SekoVideo2.0", "sekovideo-2.0"},
		Upstream:    "Seko-2-0-r2v",
		DisplayName: "SekoVideo 2.0（全能参考）",
		Ratios:      []int{1, 2, 3, 4, 5, 6},
		Resolutions: []VideoResDef{
			{Name: "480p", Type: 6, PointsPerSec: 1, Membership: "FREE"},
			{Name: "720p", Type: 1, PointsPerSec: 2, Membership: "FREE"},
			{Name: "1080p", Type: 2, PointsPerSec: 3, Membership: "BASIC"},
			{Name: "2k", Type: 3, PointsPerSec: 4, Membership: "BASIC"},
		},
		MinSeconds: 4,
		MaxSeconds: 15,
		PromptMin:  3,
		PromptMax:  7000,
	},
}

func FindVideoModel(name string) *VideoModelDef {
	for _, m := range VideoModels {
		if m.Matches(name) {
			return m
		}
	}
	return nil
}

func videoModelListString() string {
	names := make([]string, 0, len(VideoModels))
	for _, m := range VideoModels {
		names = append(names, m.Name)
	}
	return strings.Join(names, ", ")
}

func videoModelNames() []string {
	out := make([]string, 0, len(Models)+len(VideoModels))
	for _, m := range Models {
		out = append(out, m.Name)
	}
	for _, m := range VideoModels {
		out = append(out, m.Name)
	}
	return out
}

// videoTask 是内存里的任务记录（id 即上游节点 nodeId）。
type videoTask struct {
	ID             string
	Account        string
	AccountUserID  string
	RequestedModel string
	UpstreamModel  string
	Prompt         string
	Seconds        int
	Resolution     string
	Size           string
	CreatedAt      int64
	CompletedAt    int64
}

type videoObject struct {
	ID          string      `json:"id"`
	Object      string      `json:"object"`
	Status      string      `json:"status"`
	Progress    int         `json:"progress"`
	CreatedAt   int64       `json:"created_at"`
	CompletedAt int64       `json:"completed_at,omitempty"`
	Model       string      `json:"model,omitempty"`
	Prompt      string      `json:"prompt,omitempty"`
	Seconds     int         `json:"seconds,omitempty"`
	Resolution  string      `json:"resolution,omitempty"`
	Size        string      `json:"size,omitempty"`
	VideoURL    string      `json:"video_url,omitempty"`
	AudioURL    string      `json:"audio_url,omitempty"`
	Duration    float64     `json:"duration,omitempty"`
	Error       *videoError `json:"error,omitempty"`
}

type videoError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type videoCreateRequest struct {
	Model      string  `json:"model"`
	Prompt     string  `json:"prompt"`
	Seconds    float64 `json:"seconds"`
	Duration   float64 `json:"duration"` // seconds 的别名
	Resolution string  `json:"resolution"`
	Size       string  `json:"size"`
	AspectRate string  `json:"aspect_ratio"` // size 的别名
	// 尚未支持的能力：给了就显式 400，不静默丢。
	InputReference json.RawMessage `json:"input_reference"`
	Image          json.RawMessage `json:"image"`
	FirstFrame     json.RawMessage `json:"first_frame_image"`
	LastFrame      json.RawMessage `json:"last_frame_image"`
}

// parseVideoSize 把比例 / WxH 吸附成站点比例枚举；空值默认 16:9（上游 UI 默认）。
func parseVideoSize(raw string) (RatioDef, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return mustRatio(1), nil
	}
	s = strings.ReplaceAll(s, " ", "")
	if r, ok := ratioByName(s); ok {
		return r, nil
	}
	if w, h, ok := parsePixels(s); ok {
		return nearestRatio(w, h), nil
	}
	return RatioDef{}, fmt.Errorf("unsupported size %q (use ratio like 16:9, or WxH)", raw)
}

func (svc *Service) handleVideoCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req videoCreateRequest
	if err := decodeRequestBody(r.Body, &req); err != nil {
		writeAPIError(w, errInvalid("request body must be a JSON object"))
		return
	}

	modelName := strings.TrimSpace(req.Model)
	if modelName == "" {
		modelName = VideoModels[0].Name
	}
	modelName = svc.redirectModel(modelName)
	model := FindVideoModel(modelName)
	if model == nil {
		writeAPIError(w, &apiError{Status: http.StatusNotFound, Code: codeNotFound,
			Message: fmt.Sprintf("model %q is not available; supported video models: %s", modelName, videoModelListString())})
		return
	}

	if !rawEmpty(req.InputReference) || !rawEmpty(req.Image) || !rawEmpty(req.FirstFrame) || !rawEmpty(req.LastFrame) {
		writeAPIError(w, errInvalid("reference images (image / input_reference / first_frame_image / last_frame_image) are not supported yet: this video channel is text-to-video only"))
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

	// 时长
	secF := req.Seconds
	if secF == 0 {
		secF = req.Duration
	}
	if secF == 0 {
		secF = 5
	}
	if secF != math.Trunc(secF) {
		writeAPIError(w, errInvalid("seconds must be an integer (supported: %d–%d)", model.MinSeconds, model.MaxSeconds))
		return
	}
	seconds := int(secF)
	if seconds < model.MinSeconds || seconds > model.MaxSeconds {
		writeAPIError(w, errInvalid("seconds=%d is not supported by %s (allowed: %d–%d)", seconds, model.Name, model.MinSeconds, model.MaxSeconds))
		return
	}

	// 分辨率（默认 720p，与站点默认一致）
	resName := strings.TrimSpace(req.Resolution)
	if resName == "" {
		resName = "720p"
	}
	res, ok := model.resolution(resName)
	if !ok {
		names := make([]string, 0, len(model.Resolutions))
		for _, x := range model.Resolutions {
			names = append(names, x.Name)
		}
		writeAPIError(w, errInvalid("unsupported resolution %q for %s (available: %s)", req.Resolution, model.Name, strings.Join(names, ", ")))
		return
	}
	if res.Membership != "FREE" {
		writeAPIError(w, errInvalid("resolution %s requires a paid Seko membership; resolutions available on this account: %s", res.Name, strings.Join(model.freeResolutionNames(), ", ")))
		return
	}

	// 比例
	sizeRaw := req.Size
	if strings.TrimSpace(sizeRaw) == "" {
		sizeRaw = req.AspectRate
	}
	ratio, err := parseVideoSize(sizeRaw)
	if err != nil {
		writeAPIError(w, errInvalid("%s", err.Error()))
		return
	}
	if !containsInt(model.Ratios, ratio.ID) {
		writeAPIError(w, errInvalid("ratio %s not supported by %s", ratio.Name, model.Name))
		return
	}

	// 积分闸 + 并发闸（排队超过 max_waiting_requests 直接 429）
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
	release := func() { <-sem }

	canvasID, err := svc.canvasFor(ctx, acc)
	if err != nil {
		release()
		log.Printf("video canvas lookup failed account=%s err=%v", acc.Name, err)
		writeAPIError(w, &apiError{Status: http.StatusBadGateway, Code: codeInternal, Message: "upstream account has no usable canvas"})
		return
	}

	cost := res.Points(seconds)
	if ok, err := svc.sk.CheckPoints(ctx, acc, cost); err == nil && !ok {
		release()
		w.Header().Set("Retry-After", "60")
		writeAPIError(w, &apiError{Status: http.StatusTooManyRequests, Code: codeRateLimit, Message: "upstream account has insufficient points"})
		return
	} else if err != nil {
		log.Printf("video points check failed account=%s err=%v (continuing)", acc.Name, err)
	}

	genReq := GenVideoReq{
		ReferenceNodes:        []VideoRefNode{},
		ResolutionType:        res.Type,
		SelectedVideoDuration: float64(seconds),
		VideoModel:            model.Upstream,
		VideoPrompt:           prompt,
		ProcessedPrompt:       prompt, // 实测：无文本参考节点时 processedPrompt == videoPrompt
		VisionRatioID:         ratio.ID,
		CanvasID:              canvasID,
	}
	sub, err := svc.sk.GenVideo(ctx, acc, genReq)
	release()
	if err != nil {
		writeAPIError(w, svc.mapUpstreamErr(err, "submit video generation"))
		return
	}

	now := time.Now().Unix()
	task := &videoTask{
		ID:             sub.NodeID,
		Account:        acc.Name,
		AccountUserID:  acc.UserID,
		RequestedModel: modelName,
		UpstreamModel:  model.Upstream,
		Prompt:         prompt,
		Seconds:        seconds,
		Resolution:     res.Name,
		Size:           ratio.Name,
		CreatedAt:      now,
	}
	svc.videoMu.Lock()
	if svc.videos == nil {
		svc.videos = map[string]*videoTask{}
	}
	svc.videos[task.ID] = task
	svc.videoMu.Unlock()

	log.Printf("video submitted model=%s res=%s sec=%d ratio=%s pts=%d account=%s node=%s elapsed=%s",
		model.Name, res.Name, seconds, ratio.Name, cost, acc.Name, sub.NodeID, time.Since(start).Round(time.Millisecond))

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(videoObject{
		ID:         task.ID,
		Object:     "video",
		Status:     "queued",
		Progress:   0,
		CreatedAt:  task.CreatedAt,
		Model:      modelName,
		Prompt:     prompt,
		Seconds:    seconds,
		Resolution: res.Name,
		Size:       ratio.Name,
	})
}

func (svc *Service) videoTaskByID(id string) *videoTask {
	svc.videoMu.Lock()
	defer svc.videoMu.Unlock()
	if svc.videos == nil {
		return nil
	}
	return svc.videos[id]
}

func (svc *Service) taskAccount(name, userID string) *Account {
	entries := svc.accts.list()
	for _, e := range entries {
		if e.Acc.Name == name && (userID == "" || e.Acc.UserID == userID) {
			acc := e.Acc
			return &acc
		}
	}
	// 仅未记录任何账号信息的历史任务保留默认账号回退。
	if name == "" && userID == "" && len(entries) > 0 {
		acc := entries[0].Acc
		return &acc
	}
	return nil
}

// videoStatus 把上游节点状态翻译成 OpenAI 风格状态对象。
func (svc *Service) videoStatus(ctx context.Context, task *videoTask) (*videoObject, error) {
	acc := svc.taskAccount(task.Account, task.AccountUserID)
	if acc == nil {
		return nil, errors.New("no account configured")
	}
	d, err := svc.sk.NodeDetail(ctx, acc, task.ID)
	if err != nil {
		return nil, err
	}
	svc.videoMu.Lock()
	completedAt := task.CompletedAt
	svc.videoMu.Unlock()
	obj := &videoObject{
		ID:          task.ID,
		Object:      "video",
		CreatedAt:   task.CreatedAt,
		CompletedAt: completedAt,
		Model:       task.RequestedModel,
		Prompt:      task.Prompt,
		Seconds:     task.Seconds,
		Resolution:  task.Resolution,
		Size:        task.Size,
	}
	if genFailed(d.Node.GenStatus) {
		obj.Status = "failed"
		obj.Progress = 100
		obj.Error = &videoError{Code: codeInternal, Message: fmt.Sprintf("upstream generation failed (status=%s)", d.Node.GenStatus)}
		return obj, nil
	}
	if genCompleted(d.Node.GenStatus) {
		url, audio, dur := d.Node.GenFileURL, d.Node.GenAudioFileURL, d.Node.Duration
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
			if g.GenStatus != "" && !genCompleted(g.GenStatus) && !genFailed(g.GenStatus) {
				// 节点已完成但子生成仍在收尾：继续按进行中处理
				obj.Status = "in_progress"
				obj.Progress = 50
				return obj, nil
			}
		}
		if url == "" {
			obj.Status = "failed"
			obj.Progress = 100
			obj.Error = &videoError{Code: codeInternal, Message: "upstream returned no video url"}
			return obj, nil
		}
		obj.Status = "completed"
		obj.Progress = 100
		obj.VideoURL = url
		obj.AudioURL = audio
		obj.Duration = dur
		svc.videoMu.Lock()
		if task.CompletedAt == 0 {
			task.CompletedAt = time.Now().Unix()
		}
		obj.CompletedAt = task.CompletedAt
		svc.videoMu.Unlock()
		return obj, nil
	}
	obj.Status = "in_progress"
	obj.Progress = 0
	return obj, nil
}

func (svc *Service) handleVideoGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	task := svc.videoTaskByID(id)
	if task == nil {
		writeAPIError(w, &apiError{Status: http.StatusNotFound, Code: codeNotFound, Message: fmt.Sprintf("video %q not found", id)})
		return
	}
	obj, err := svc.videoStatus(r.Context(), task)
	if err != nil {
		writeAPIError(w, svc.mapUpstreamErr(err, "poll video task"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(obj)
}

func (svc *Service) handleVideoContent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	task := svc.videoTaskByID(id)
	if task == nil {
		writeAPIError(w, &apiError{Status: http.StatusNotFound, Code: codeNotFound, Message: fmt.Sprintf("video %q not found", id)})
		return
	}
	obj, err := svc.videoStatus(r.Context(), task)
	if err != nil {
		writeAPIError(w, svc.mapUpstreamErr(err, "poll video task"))
		return
	}
	if obj.Status != "completed" {
		writeAPIError(w, &apiError{Status: http.StatusConflict, Code: codeInvalidParameter, Message: fmt.Sprintf("video is not ready yet (status=%s)", obj.Status)})
		return
	}
	b, err := svc.downloadLimit(r.Context(), obj.VideoURL, 256<<20)
	if err != nil {
		log.Printf("video content fetch failed id=%s err=%T", id, err)
		writeAPIError(w, &apiError{Status: http.StatusBadGateway, Code: codeInternal, Message: "failed to fetch generated video bytes"})
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(b)))
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", id+".mp4"))
	_, _ = w.Write(b)
}

// downloadLimit 与 download 相同，但可指定字节上限（视频成片比图片大）。
func (svc *Service) downloadLimit(ctx context.Context, u string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("user-agent", browserUA)
	resp, err := svc.dl.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return nil, errors.New("download exceeds size limit")
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("download exceeds size limit")
	}
	return b, nil
}
