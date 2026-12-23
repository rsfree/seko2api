package main

// seko.go — Seko 上游客户端：加密请求、解密响应、NB3 生图（提交 → 轮询 → 结果）。
//
// 实测链路（2026-12-22，猎取 + 纯 HTTP 复现）：
//   GET  /guodong-api/guodong-point-fusion/v1/points/view/current   → data.total 积分余额
//   GET  /guodong-api/guodong-point-fusion/v1/points/view/check?amount=N → data=true/false
//   POST /guodong-api/guodong-point-fusion/v1/points/tasks/complete  → {"taskType":"login"} 每日登录积分（daily.go）
//   GET  /seko-api/seko-canvas/v1/canvas?pageNum=1&pageSize=20        → data.rows[].id（画布列表）
//   POST /seko-api/seko-canvas/v1/canvas-node/gen-image               → data.nodeId / nodeGenId
//   GET  /seko-api/seko-canvas/v1/canvas-node/{nodeId}/detail         → data.node.genStatus + data.generations[]
//
// 鉴权头：authorization: Bearer <localStorage $_Seko_AI_Token>
//         x-user-id: <$_Seko_AI_User_Id>；clientid: <登录会话的 clientid>；timestamp: <毫秒>
// 带 body 的请求一律走 WasmCrypto.Encrypt；所有响应都带 encrypt-key 响应头，走 WasmCrypto.Decrypt。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"
)

const sekoBase = "https://seko.sensetime.com"

const browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36"

// Account 是一个 Seko 网页登录态。
type Account struct {
	Name     string `json:"name"`
	Token    string `json:"token"`     // Bearer token（localStorage: $_Seko_AI_Token）
	UserID   string `json:"user_id"`   // localStorage: $_Seko_AI_User_Id
	ClientID string `json:"clientid"`  // 登录会话的 clientid 头
	CanvasID string `json:"canvas_id"` // 留空则自动选择一个已有画布（不会新建）
}

// UpstreamError 是上游业务错误（{code,msg} 非 200）或 HTTP 错误。
type UpstreamError struct {
	HTTPStatus int
	BizCode    int
	Msg        string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("upstream(status=%d code=%d): %s", e.HTTPStatus, e.BizCode, e.Msg)
}

type envelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

// Seko 是无状态的 HTTP 客户端；wasm 实例由全局共享（内部已加锁）。
type Seko struct {
	Base string
	HTTP *http.Client
	WC   *WasmCrypto
}

func NewSeko(wc *WasmCrypto) *Seko {
	return &Seko{
		Base: sekoBase,
		HTTP: &http.Client{Timeout: 30 * time.Second},
		WC:   wc,
	}
}

func (s *Seko) headers(acc *Account, encryptKey string) http.Header {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+acc.Token)
	h.Set("x-user-id", acc.UserID)
	h.Set("clientid", acc.ClientID)
	h.Set("timestamp", fmt.Sprintf("%d", time.Now().UnixMilli()))
	h.Set("accept", "application/json")
	h.Set("accept-language", "zh")
	h.Set("user-agent", browserUA)
	h.Set("referer", "https://seko.sensetime.com/infinite-canvas")
	if encryptKey != "" {
		h.Set("encrypt-key", encryptKey)
		h.Set("content-type", "application/json")
	}
	return h
}

// doRaw 发一次请求并返回解密后的响应字节。payload 非 nil 时加密为请求体。
func (s *Seko) doRaw(ctx context.Context, acc *Account, method, path string, payload any) ([]byte, error) {
	var body io.Reader
	encKey := ""
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		eb, ek, err := s.WC.Encrypt(string(b))
		if err != nil {
			return nil, fmt.Errorf("encrypt request: %w", err)
		}
		encKey = ek
		body = strings.NewReader(eb)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header = s.headers(acc, encKey)

	resp, err := s.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upstream request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read upstream response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &UpstreamError{HTTPStatus: resp.StatusCode, Msg: "http status " + http.StatusText(resp.StatusCode)}
	}
	if ek := resp.Header.Get("encrypt-key"); ek != "" && len(raw) > 0 {
		pt, err := s.WC.Decrypt(string(raw), ek)
		if err != nil {
			return nil, fmt.Errorf("decrypt upstream response: %w", err)
		}
		return []byte(pt), nil
	}
	return raw, nil
}

// do 调用一个返回 {code,msg,data} 信封的接口，code!=200 时返回 UpstreamError。
func (s *Seko) do(ctx context.Context, acc *Account, method, path string, payload any) (json.RawMessage, error) {
	raw, err := s.doRaw(ctx, acc, method, path, payload)
	if err != nil {
		return nil, err
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, &UpstreamError{HTTPStatus: 200, Msg: "unexpected upstream payload"}
	}
	if env.Code != 200 {
		return nil, &UpstreamError{HTTPStatus: 200, BizCode: env.Code, Msg: env.Msg}
	}
	return env.Data, nil
}

// ---- 积分 ----

type PointsInfo struct {
	Total     float64 `json:"total"`
	UsedTotal float64 `json:"usedTotal"`
}

func (s *Seko) Points(ctx context.Context, acc *Account) (*PointsInfo, error) {
	return s.pointsView(ctx, acc, "")
}

// PointsForceRefresh 同 Points，但带 forceRefresh=true 绕过上游缓存。
// 领取积分后前端 updatePointsStore(true) 就是这么回查的（2026-12-23 实测）。
func (s *Seko) PointsForceRefresh(ctx context.Context, acc *Account) (*PointsInfo, error) {
	return s.pointsView(ctx, acc, "?forceRefresh=true")
}

func (s *Seko) pointsView(ctx context.Context, acc *Account, query string) (*PointsInfo, error) {
	data, err := s.do(ctx, acc, http.MethodGet, "/guodong-api/guodong-point-fusion/v1/points/view/current"+query, nil)
	if err != nil {
		return nil, err
	}
	var p struct {
		Total     *float64 `json:"total"`
		UsedTotal float64  `json:"usedTotal"`
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	if p.Total == nil {
		return nil, &UpstreamError{HTTPStatus: 200, Msg: "missing points balance"}
	}
	return &PointsInfo{Total: *p.Total, UsedTotal: p.UsedTotal}, nil
}

// ---- 每日登录积分（积分任务 taskType=login） ----
//
// 上游事实（2026-12-23 实测，见 docs/upstream/seko-daily-login.md）：
//   POST /guodong-api/guodong-point-fusion/v1/points/tasks/complete  {"taskType":"login"}
//        → {"code":200,"msg":"领取成功","data":null}           本次领取成功
//        → {"code":1008000001,"msg":"任务已完成，无法重复领取"}  今天已经领过（幂等）
//   GET  /guodong-api/guodong-point-fusion/v1/points/tasks/check?taskType=login → data:true(已领)/false(未领)
//   奖励 10 分（免费会员 dailyGiftPoints=10），expireTime=当日 23:59:59（北京时间），当日 24:00 清零。

const (
	// DailyLoginTaskType 是「每日登录积分」在积分任务接口里的 taskType 值（前端 app-shell PointsGift 同款）。
	DailyLoginTaskType = "login"
	// bizTaskAlreadyCompleted 是上游「任务今天已完成、无法重复领取」业务码（前端枚举 TASK_ALREADY_COMPLETED）。
	bizTaskAlreadyCompleted = 1008000001
)

// CompleteLoginTask 领取当日登录积分。
//
// 返回 claimed=true 表示本次领取成功（code=200「领取成功」）；
// claimed=false 且 err=nil 表示今天已经领过（业务码 1008000001，幂等，不算失败）；
// 其余错误（传输错误 / 其他业务码）原样返回。
func (s *Seko) CompleteLoginTask(ctx context.Context, acc *Account) (claimed bool, err error) {
	_, err = s.do(ctx, acc, http.MethodPost, "/guodong-api/guodong-point-fusion/v1/points/tasks/complete", map[string]string{"taskType": DailyLoginTaskType})
	if err != nil {
		var ue *UpstreamError
		if errors.As(err, &ue) && ue.BizCode == bizTaskAlreadyCompleted {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// ---- 积分明细（上游「积分明细」弹窗同款接口） ----
//
// 实测（2026-12-23）：
//   GET /guodong-api/guodong-point-fusion/v1/points/view/logs?pageNum=1&pageSize=20
//   → {"total":54,"rows":[{"changeType":"add","points":10,"sourceType":"login","reversed":0,
//       "createTime":1797955202000,"discountDesc":"","id":"…","userId":"…"}],"code":200,"msg":"查询成功"}
// 响应形状与 /points/view/current 不同：total/rows 平铺在顶层（不是 data 信封），code/msg 也在顶层。

// PointsLogRow 是积分明细的一条记录。
type PointsLogRow struct {
	ID           string  `json:"id"`
	ChangeType   string  `json:"changeType"` // add（入账）| deduct（消耗）| purchase（购买）
	Points       float64 `json:"points"`
	SourceType   string  `json:"sourceType"` // login / register / node2image / node2video / refund_points …
	Reversed     int     `json:"reversed"`   // 1 = 失败退回后冲正
	CreateTime   int64   `json:"createTime"` // 毫秒时间戳
	DiscountDesc string  `json:"discountDesc"`
}

// PointsLogPage 是一页积分明细。
type PointsLogPage struct {
	Total int
	Rows  []PointsLogRow
}

// PointsLogs 查询账号的积分明细（按时间倒序）。pageSize 夹在 1..100。
func (s *Seko) PointsLogs(ctx context.Context, acc *Account, pageNum, pageSize int) (*PointsLogPage, error) {
	if pageNum <= 0 {
		pageNum = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	path := fmt.Sprintf("/guodong-api/guodong-point-fusion/v1/points/view/logs?pageNum=%d&pageSize=%d", pageNum, pageSize)
	raw, err := s.doRaw(ctx, acc, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Total int            `json:"total"`
		Rows  []PointsLogRow `json:"rows"`
		Code  int            `json:"code"`
		Msg   string         `json:"msg"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &UpstreamError{HTTPStatus: 200, Msg: "unexpected points logs payload"}
	}
	// 正常响应 code=200；业务错误信封（无 rows）在这里被识别。
	if out.Code != 0 && out.Code != 200 {
		return nil, &UpstreamError{HTTPStatus: 200, BizCode: out.Code, Msg: out.Msg}
	}
	if out.Rows == nil {
		out.Rows = []PointsLogRow{}
	}
	return &PointsLogPage{Total: out.Total, Rows: out.Rows}, nil
}

// CheckPoints 询问上游「积分是否够扣 amount」。不回显余额数字之外的任何信息。
func (s *Seko) CheckPoints(ctx context.Context, acc *Account, amount int) (bool, error) {
	data, err := s.do(ctx, acc, http.MethodGet, fmt.Sprintf("/guodong-api/guodong-point-fusion/v1/points/view/check?amount=%d", amount), nil)
	if err != nil {
		return false, err
	}
	var ok bool
	if err := json.Unmarshal(data, &ok); err != nil {
		return false, err
	}
	return ok, nil
}

// ---- 画布 ----

type canvasRow struct {
	ID          string `json:"id"`
	CanvasTitle string `json:"canvasTitle"`
}

// ListCanvases 返回该账号的画布 id 列表（按站点默认排序，最新在前）。
//
// 注意：这个接口不走 {code,msg,data} 信封，而是直接回 {"total":N,"rows":[...]}（实测 2026-12-22）。
// 为兼容两种形状，这里先按分页对象解析，失败再退回信封解析。
func (s *Seko) ListCanvases(ctx context.Context, acc *Account) ([]string, error) {
	raw, err := s.doRaw(ctx, acc, http.MethodGet, "/seko-api/seko-canvas/v1/canvas?pageNum=1&pageSize=20", nil)
	if err != nil {
		return nil, err
	}
	type page struct {
		Rows []canvasRow `json:"rows"`
	}
	var p page
	if err := json.Unmarshal(raw, &p); err != nil || len(p.Rows) == 0 {
		var env envelope
		if err2 := json.Unmarshal(raw, &env); err2 == nil && env.Code == 200 && len(env.Data) > 0 {
			var p2 page
			if err3 := json.Unmarshal(env.Data, &p2); err3 == nil {
				p = p2
			}
		}
		if len(p.Rows) == 0 {
			return nil, fmt.Errorf("canvas list: unexpected payload")
		}
	}
	out := make([]string, 0, len(p.Rows))
	for _, r := range p.Rows {
		if r.ID != "" {
			out = append(out, r.ID)
		}
	}
	return out, nil
}

// ---- 参考图：上传 OSS + 建画布节点 ----

// UploadImage 把参考图字节上传到 Seko OSS（multipart/form-data，字段 file），返回可用于建节点的 filePath。
//
// 实测（2026-12-22）：POST /guodong-api/resource/oss/upload → {"code":200,"data":{"path":"STS/seko/prod/...","url":"..."}}；
// 该路径不走信封加密（请求/响应都没有 encrypt-key），但响应仍是 {code,msg,data} 信封。
func (s *Seko) UploadImage(ctx context.Context, acc *Account, filename, contentType string, data []byte) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, strings.ReplaceAll(filename, `"`, "")))
	h.Set("Content-Type", contentType)
	part, err := mw.CreatePart(h)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(data); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Base+"/guodong-api/resource/oss/upload", &buf)
	if err != nil {
		return "", err
	}
	req.Header = s.headers(acc, "")
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("accept", "application/json, text/plain, */*")
	hc := *s.HTTP
	hc.Timeout = 90 * time.Second // 参考图最大 7 MiB，给上传留余量
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("upstream request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read upstream response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &UpstreamError{HTTPStatus: resp.StatusCode, Msg: "http status " + http.StatusText(resp.StatusCode)}
	}
	if ek := resp.Header.Get("encrypt-key"); ek != "" && len(raw) > 0 {
		pt, derr := s.WC.Decrypt(string(raw), ek)
		if derr != nil {
			return "", fmt.Errorf("decrypt upstream response: %w", derr)
		}
		raw = []byte(pt)
	}
	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Path string `json:"path"`
			URL  string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", &UpstreamError{HTTPStatus: 200, Msg: "unexpected upload payload"}
	}
	if env.Code != 200 {
		return "", &UpstreamError{HTTPStatus: 200, BizCode: env.Code, Msg: env.Msg}
	}
	if env.Data.Path == "" {
		return "", &UpstreamError{HTTPStatus: 200, Msg: "upload returned no path"}
	}
	return env.Data.Path, nil
}

// CreateRefNode 在画布上建一个 IMAGE 节点（内容为已上传的 OSS 文件），返回 nodeId。
//
// 与前端「上传图片到画布」同一条链路（POST /seko-api/seko-canvas/v1/canvas-node，
// fileSource=USER_UPLOAD、nodeType=IMAGE）；节点 genType=IMAGE_UPLOAD，不扣积分。
// 拿到的 nodeId 就是 gen-image 的 refNodeIds 元素。
func (s *Seko) CreateRefNode(ctx context.Context, acc *Account, canvasID, filePath string) (string, error) {
	payload := map[string]any{
		"bizId":         "",
		"canvasId":      canvasID,
		"filePath":      filePath,
		"fileSource":    "USER_UPLOAD",
		"nodeType":      "IMAGE",
		"storyId":       "",
		"refNodeIds":    []string{},
		"prompt":        "",
		"visionRatioId": 1,
	}
	data, err := s.do(ctx, acc, http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node", payload)
	if err != nil {
		return "", err
	}
	var out struct {
		NodeID string `json:"nodeId"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", err
	}
	if out.NodeID == "" {
		return "", &UpstreamError{HTTPStatus: 200, Msg: "canvas-node returned no nodeId"}
	}
	return out.NodeID, nil
}

// ---- 生图 ----

// GenImageReq 是 POST /seko-api/seko-canvas/v1/canvas-node/gen-image 的请求体。
// 字段名与前端逐字一致（已用纯 HTTP 复现验证）。
type GenImageReq struct {
	Prompt         string   `json:"prompt"`
	CanvasID       string   `json:"canvasId"`
	VisionRatioID  int      `json:"visionRatioId"`
	ImageModel     string   `json:"imageModel"`
	RefNodeIDs     []string `json:"refNodeIds"`
	ResolutionType int      `json:"resolutionType"`
	Count          int      `json:"count"`
	BackgroundType *int     `json:"backgroundType,omitempty"`
	// ImageQuality 画质档（1 low … 5 max）：仅 supportImageQuality 非空的模型才下发（2026-12-23 实测于画布前端
	// InfiniteCanvas chunk：`...Gt&&R?{imageQuality:R}:{}`，Gt = 模型 supportImageQuality.length>0）。
	ImageQuality *int `json:"imageQuality,omitempty"`
}

type GenImageResp struct {
	NodeID     string   `json:"nodeId"`
	NodeGenID  string   `json:"nodeGenId"`
	NodeGenIDs []string `json:"nodeGenIds"`
}

// GenImage 提交一次生图，返回节点 id（服务端异步生成，需轮询 detail）。
func (s *Seko) GenImage(ctx context.Context, acc *Account, req GenImageReq) (*GenImageResp, error) {
	data, err := s.do(ctx, acc, http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node/gen-image", req)
	if err != nil {
		return nil, err
	}
	var out GenImageResp
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if out.NodeID == "" {
		return nil, &UpstreamError{HTTPStatus: 200, Msg: "gen-image returned no nodeId"}
	}
	return &out, nil
}

// GenItem 是 detail.generations[] 的一条（一次生成里的一张图 / 一条视频）。
type GenItem struct {
	ID                    string  `json:"id"`
	NodeID                string  `json:"nodeId"`
	GenType               string  `json:"genType"`
	GenStatus             string  `json:"genStatus"`
	GenFileURL            string  `json:"genFileUrl"`
	GenAudioFileURL       string  `json:"genAudioFileUrl"`
	ResolutionType        int     `json:"resolutionType"`
	VisionRatioID         int     `json:"visionRatioId"`
	DeductPoints          float64 `json:"deductPoints"`
	GenModel              string  `json:"genModel"`
	Prompt                string  `json:"prompt"`
	Duration              float64 `json:"duration"`
	SelectedVideoDuration float64 `json:"selectedVideoDuration"`
}

type NodeDetail struct {
	Node struct {
		ID                string  `json:"id"`
		NodeType          string  `json:"nodeType"`
		GenType           string  `json:"genType"`
		GenStatus         string  `json:"genStatus"`
		GenID             string  `json:"genId"`
		GenFileURL        string  `json:"genFileUrl"`
		GenAudioFileURL   string  `json:"genAudioFileUrl"`
		GenFileURLThumb   string  `json:"genFileUrlThumbnail"`
		Duration          float64 `json:"duration"`
		CompletedGenCount int     `json:"completedGenCount"`
	} `json:"node"`
	Generations []GenItem `json:"generations"`
}

// NodeDetail 读取节点状态与该节点名下的全部生成结果。
func (s *Seko) NodeDetail(ctx context.Context, acc *Account, nodeID string) (*NodeDetail, error) {
	data, err := s.do(ctx, acc, http.MethodGet, "/seko-api/seko-canvas/v1/canvas-node/"+url.PathEscape(nodeID)+"/detail", nil)
	if err != nil {
		return nil, err
	}
	var d NodeDetail
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, err
	}
	if strings.TrimSpace(d.Node.GenStatus) != "" || strings.TrimSpace(d.Node.GenFileURL) != "" {
		return &d, nil
	}
	for _, g := range d.Generations {
		if strings.TrimSpace(g.GenStatus) != "" || strings.TrimSpace(g.GenFileURL) != "" ||
			strings.TrimSpace(g.GenType) != "" || strings.TrimSpace(g.GenModel) != "" {
			return &d, nil
		}
	}
	return nil, &UpstreamError{HTTPStatus: 200, Msg: "empty node detail"}
}

// GenStatus 判定辅助。

func genCompleted(st string) bool { return st == "GENERATING_COMPLETED" }

// genFailed 判定上游节点/子生成是否已进入**失败终态**。
//
// 上游 genStatus 枚举（前端 useCharacterStore 解出）：
//
//	瞬态：GENERATING · INITIALIZATION · ALGO_GENERATION
//	成功：GENERATING_COMPLETED（另有 SUCCESS）
//	失败：GENERATING_CANCEL · GENERATING_FAILED · HUMAN_RISK · INSUFFICIENT_POINTS ·
//	      LIP_SYNC_REJECTED · RISK_DERIVATIVE · RISK_REJECTED · TIMEOUT
//
// 实测（2026-12-22）：NB3 透明背景任务在约 5 分钟后被上游标为 TIMEOUT（积分照扣），
// 必须当终态处理；HUMAN_RISK / INSUFFICIENT_POINTS / RISK_DERIVATIVE 不在
// FAIL/ERROR/CANCEL/REJECT/TIMEOUT 关键字里，若不显式列出会一直轮询到
// generation_timeout_s 才 504。
func genFailed(st string) bool {
	u := strings.ToUpper(strings.TrimSpace(st))
	switch u {
	case "TIMEOUT", "HUMAN_RISK", "INSUFFICIENT_POINTS", "RISK_DERIVATIVE":
		return true
	}
	return strings.Contains(u, "FAIL") || strings.Contains(u, "ERROR") || strings.Contains(u, "CANCEL") || strings.Contains(u, "REJECT")
}

// ---- 视频生成（全能参考 / multi-ref-video） ----
//
// 实测链路（2026-12-22，CDP 抓包 + 还原）：
//   POST /seko-api/seko-canvas/v1/canvas-node/multi-ref-video
//        body(加密): {referenceNodes:[{name,nodeId,audioEnabled}], resolutionType, selectedVideoDuration,
//                     videoModel, videoPrompt, processedPrompt, visionRatioId, canvasId}
//        resp: {nodeId, nodeGenId, nodeGenIds}
//   GET  /seko-api/seko-canvas/v1/canvas-node/{nodeId}/detail
//        node.genStatus: GENERATING → GENERATING_COMPLETED | TIMEOUT
//        node.genFileUrl（mp4）+ node.genAudioFileUrl（mp3）+ node.duration
//
// videoModel 取 settings.resolutionVideoModels 的 code（例：Seko-2-0-r2v = SekoVideo 2.0 全能参考）。

type VideoRefNode struct {
	Name         string `json:"name"`
	NodeID       string `json:"nodeId"`
	AudioEnabled bool   `json:"audioEnabled"`
}

type GenVideoReq struct {
	ReferenceNodes        []VideoRefNode `json:"referenceNodes"`
	ResolutionType        int            `json:"resolutionType"`
	SelectedVideoDuration float64        `json:"selectedVideoDuration"`
	VideoModel            string         `json:"videoModel"`
	VideoPrompt           string         `json:"videoPrompt"`
	ProcessedPrompt       string         `json:"processedPrompt"`
	VisionRatioID         int            `json:"visionRatioId"`
	CanvasID              string         `json:"canvasId"`
}

type GenVideoResp struct {
	NodeID    string `json:"nodeId"`
	NodeGenID string `json:"nodeGenId"`
}

// GenVideo 提交一次视频生成（异步），返回节点 id；结果需轮询 NodeDetail。
func (s *Seko) GenVideo(ctx context.Context, acc *Account, req GenVideoReq) (*GenVideoResp, error) {
	if req.ReferenceNodes == nil {
		req.ReferenceNodes = []VideoRefNode{}
	}
	data, err := s.do(ctx, acc, http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node/multi-ref-video", req)
	if err != nil {
		return nil, err
	}
	var out GenVideoResp
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if out.NodeID == "" {
		return nil, &UpstreamError{HTTPStatus: 200, Msg: "multi-ref-video returned no nodeId"}
	}
	return &out, nil
}
