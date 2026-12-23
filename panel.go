package main

// panel.go — 管理面板：内嵌单页控制台 + 只读数据端点 + 请求日志中间件。
//
// 页面：GET /panel（单文件 HTML，零外部依赖；/ 与 /panel/ 307 到 /panel）
//
// 公开数据端点（只读，不回传账号 token / API Key 原文，凭据只给掩码或长度）：
//
//	GET  /v1/stats                      账号池（含 source/disabled/usable/daily_login_*） / 任务 / 产物 / 模型 / 用量 主数据源
//	GET  /admin/config                  运行配置快照（凭据只给数量）
//	GET  /admin/logs?limit=200          请求日志（内存环形缓冲，最近 500 条）
//	GET  /admin/errors?days=7           错误聚合（按业务码 / HTTP 状态 / 端点）
//	POST /admin/accounts/refresh        刷新所有账号积分余额（上游只读查询，节流）
//	POST /admin/accounts/{name}/refresh 刷新单个账号积分余额
//	POST /admin/accounts/claim-daily    立即领取所有账号的当日登录积分（daily.go；已领跳过、幂等）
//	POST /admin/accounts/{name}/claim-daily 立即领取单个账号的当日登录积分
//	POST /admin/accounts                添加账号 / DELETE 删除面板账号 / disable · enable 启停 / reconcile 对账（panel_accounts.go）
//	GET  /admin/points/history          余额流水（本服务观测留痕）；GET /admin/points/logs 上游积分明细
//	GET  /admin/model-redirect          模型重定向规则（PUT 整表替换，即时生效）
//
// 面板里的「生成调试」由浏览器直接带 API Key 调 /v1/* 接口完成，
// 服务端不提供任何会消耗积分的写端点，匿名访问者无法借面板扣积分。

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed panel.html
var panelHTML []byte

const (
	panelLogCap        = 500
	panelImageCap      = 100
	panelTaskCap       = 100
	panelArtifactCap   = 100
	panelAutoStale     = 60 * time.Second
	panelAutoGap       = 15 * time.Second
	panelManualGap     = 3 * time.Second
	panelRefreshTimout = 10 * time.Second
)

// ---- 面板运行态（挂在 Service.panel 上） ----

type reqLogEntry struct {
	Seq      int64  `json:"seq"`
	TS       int64  `json:"ts"`
	Method   string `json:"method"`
	Endpoint string `json:"endpoint"`
	Status   int    `json:"status"`
	Code     string `json:"code,omitempty"`
	Ms       int64  `json:"ms"`
	Account  string `json:"account,omitempty"`
	Note     string `json:"note,omitempty"`
}

type imageGenRecord struct {
	ID            int64   `json:"id"`
	TS            int64   `json:"ts"`
	Model         string  `json:"model"`
	Account       string  `json:"account"`
	Refs          int     `json:"refs,omitempty"` // 参考图张数（0 = 纯文生图）
	Count         int     `json:"count"`
	Size          string  `json:"size,omitempty"`
	SizeRequested string  `json:"size_requested,omitempty"`
	SizeApplied   string  `json:"size_applied,omitempty"`
	Points        float64 `json:"points"`
	ElapsedMS     int64   `json:"elapsed_ms"`
	Prompt        string  `json:"prompt,omitempty"`
	URL           string  `json:"url,omitempty"`
}

type pointsState struct {
	HasValue    bool
	Total       float64
	Used        float64
	FetchedAt   time.Time
	Err         string
	LastAttempt time.Time
	Inflight    bool
}

// pointsEvent 是一次观测到的余额变化（余额流水，对齐 miora2api 面板「余额流水」）。
// Before=nil 表示该账号首次观测（初始余额）；Delta=nil 同理。
type pointsEvent struct {
	TS      int64    `json:"ts"`
	Account string   `json:"account"`
	Before  *float64 `json:"before"`
	After   float64  `json:"after"`
	Delta   *float64 `json:"delta"`
	Source  string   `json:"source"` // init | refresh | claim
	Note    string   `json:"note,omitempty"`
}

const panelPointsHistCap = 300

type panelState struct {
	start time.Time

	mu     sync.Mutex
	logs   []reqLogEntry
	logSeq int64
	images []imageGenRecord
	imgSeq int64

	pointsMu   sync.Mutex
	points     map[string]*pointsState
	pointsHist []pointsEvent // 余额流水（观测留痕，环 300 条，旧→新）
}

func newPanelState() *panelState {
	return &panelState{start: time.Now(), points: map[string]*pointsState{}}
}

func (p *panelState) recordRequest(e reqLogEntry) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.logSeq++
	e.Seq = p.logSeq
	if e.TS == 0 {
		e.TS = time.Now().Unix()
	}
	if len(p.logs) < panelLogCap {
		p.logs = append(p.logs, e)
	} else {
		p.logs[(e.Seq-1)%panelLogCap] = e
	}
}

func (p *panelState) logsCopy() []reqLogEntry {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	start := p.logSeq % panelLogCap
	if len(p.logs) < panelLogCap {
		start = 0
	}
	out := make([]reqLogEntry, 0, len(p.logs))
	out = append(out, p.logs[start:]...)
	return append(out, p.logs[:start]...)
}

// recordImage 记一次成功的同步生图（内存环，最近 100 次；重启清空）。
func (p *panelState) recordImage(rec imageGenRecord) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.imgSeq++
	rec.ID = p.imgSeq
	if rec.TS == 0 {
		rec.TS = time.Now().Unix()
	}
	if len(p.images) < panelImageCap {
		p.images = append(p.images, rec)
	} else {
		p.images[(rec.ID-1)%panelImageCap] = rec
	}
}

func (p *panelState) imagesCopy() []imageGenRecord {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []imageGenRecord
	if len(p.images) > 0 {
		out = make([]imageGenRecord, len(p.images))
		for i := range out {
			out[i] = p.images[(p.imgSeq-1-int64(i))%panelImageCap]
		}
	}
	return out
}

func (p *panelState) imageSnapshot() []imageGenRecord {
	if p == nil {
		return []imageGenRecord{}
	}
	out := p.imagesCopy()
	if out == nil {
		return []imageGenRecord{}
	}
	return out
}

// ---- 积分余额缓存（上游只读查询，带节流与单飞） ----

func upstreamErrText(err error) string {
	if err == nil {
		return ""
	}
	var ue *UpstreamError
	if errors.As(err, &ue) {
		if ue.BizCode != 0 {
			return fmt.Sprintf("上游拒绝（code=%d）", ue.BizCode)
		}
		if ue.HTTPStatus != 0 {
			return fmt.Sprintf("上游 HTTP %d", ue.HTTPStatus)
		}
		return "上游返回异常"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "上游超时"
	}
	if errors.Is(err, context.Canceled) {
		return "请求取消"
	}
	return "上游不可达"
}

// refreshAccountPoints 查询某账号积分余额并更新缓存。
// minGap 内的重复调用直接返回缓存（节流）；同一账号同一时刻最多一个上游请求（单飞）。
func (svc *Service) refreshAccountPoints(ctx context.Context, acc *Account, minGap time.Duration) pointsState {
	st, claimed := svc.claimPointsRefresh(acc, minGap, false)
	if !claimed {
		return st
	}
	return svc.fetchAccountPoints(ctx, acc)
}

// 在启动 goroutine 前占位，自动和手动刷新共用同一节流窗口。
func (svc *Service) claimPointsRefresh(acc *Account, minGap time.Duration, auto bool) (pointsState, bool) {
	p := svc.panel
	if p == nil || acc == nil {
		return pointsState{}, false
	}
	p.pointsMu.Lock()
	defer p.pointsMu.Unlock()
	now := time.Now()
	st := p.points[acc.Name]
	if st == nil {
		st = &pointsState{}
		p.points[acc.Name] = st
	}
	if st.Inflight || now.Sub(st.LastAttempt) < minGap ||
		(auto && st.HasValue && now.Sub(st.FetchedAt) <= panelAutoStale) {
		return *st, false
	}
	st.Inflight = true
	st.LastAttempt = now
	return *st, true
}

func (svc *Service) fetchAccountPoints(ctx context.Context, acc *Account) pointsState {
	cctx, cancel := context.WithTimeout(ctx, panelRefreshTimout)
	info, err := svc.sk.Points(cctx, acc)
	cancel()

	p := svc.panel
	p.pointsMu.Lock()
	defer p.pointsMu.Unlock()
	st := p.points[acc.Name]
	st.Inflight = false
	svc.applyPointsLocked(acc.Name, st, info, err, "refresh")
	return *st
}

// refreshPointsAfterClaim 在每日登录积分领取成功后立刻回查余额（forceRefresh=true 绕过上游缓存），
// 更新面板缓存条目；不改 Inflight / LastAttempt（这两项归 claimPointsRefresh 管）。
func (svc *Service) refreshPointsAfterClaim(ctx context.Context, acc *Account) {
	if svc.panel == nil || svc.sk == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, panelRefreshTimout)
	info, err := svc.sk.PointsForceRefresh(cctx, acc)
	cancel()

	p := svc.panel
	p.pointsMu.Lock()
	defer p.pointsMu.Unlock()
	st := p.points[acc.Name]
	if st == nil {
		st = &pointsState{}
		p.points[acc.Name] = st
	}
	svc.applyPointsLocked(acc.Name, st, info, err, "claim")
}

// applyPointsLocked 把一次余额查询结果写进缓存条目并留痕（调用方持 pointsMu）。
// 失败只记错误文本并保留旧余额；成功刷新余额并清空错误。
// 余额流水：首次观测记 init；以后只在 total 变化时记一条（delta = after - before）。
func (svc *Service) applyPointsLocked(name string, st *pointsState, info *PointsInfo, err error, source string) {
	if err != nil {
		st.Err = upstreamErrText(err)
		return
	}
	if info == nil {
		return
	}
	before := 0.0
	had := st.HasValue
	if had {
		before = st.Total
	}
	st.HasValue = true
	st.Total = info.Total
	st.Used = info.UsedTotal
	st.FetchedAt = time.Now()
	st.Err = ""
	if had && before == info.Total {
		return
	}
	if svc.panel == nil {
		return
	}
	ev := pointsEvent{TS: time.Now().Unix(), Account: name, After: info.Total, Source: source}
	if had {
		b := before
		d := info.Total - before
		ev.Before = &b
		ev.Delta = &d
	} else {
		ev.Source = "init"
		ev.Note = "首次观测"
	}
	p := svc.panel
	if len(p.pointsHist) < panelPointsHistCap {
		p.pointsHist = append(p.pointsHist, ev)
	} else {
		copy(p.pointsHist, p.pointsHist[1:])
		p.pointsHist[len(p.pointsHist)-1] = ev
	}
}

// clearAccountPoints 在删除面板账号时清掉它的积分缓存与流水。
func (svc *Service) clearAccountPoints(name string) {
	p := svc.panel
	if p == nil {
		return
	}
	p.pointsMu.Lock()
	defer p.pointsMu.Unlock()
	delete(p.points, name)
	kept := p.pointsHist[:0]
	for _, ev := range p.pointsHist {
		if ev.Account != name {
			kept = append(kept, ev)
		}
	}
	p.pointsHist = kept
}

// pointsHistory 返回余额流水（新→旧）与汇总（入账 / 消耗 / 条数）。
func (svc *Service) pointsHistory() ([]pointsEvent, map[string]any) {
	p := svc.panel
	if p == nil {
		return []pointsEvent{}, map[string]any{"gained": 0.0, "spent": 0.0, "events": 0, "changes": 0}
	}
	p.pointsMu.Lock()
	defer p.pointsMu.Unlock()
	out := make([]pointsEvent, 0, len(p.pointsHist))
	var gained, spent float64
	changes := 0
	for i := len(p.pointsHist) - 1; i >= 0; i-- {
		ev := p.pointsHist[i]
		out = append(out, ev)
		if ev.Delta != nil {
			changes++
			if *ev.Delta > 0 {
				gained += *ev.Delta
			} else {
				spent += -*ev.Delta
			}
		}
	}
	return out, map[string]any{"gained": gained, "spent": spent, "events": len(out), "changes": changes}
}

// kickAccountPointsRefresh 在数据快照过期时起一个后台刷新（不阻塞页面响应）。
func (svc *Service) kickAccountPointsRefresh(acc *Account) {
	if _, claimed := svc.claimPointsRefresh(acc, panelAutoGap, true); !claimed {
		return
	}
	accCopy := *acc
	svc.jobs.Go(func() { svc.fetchAccountPoints(svc.background, &accCopy) })
}

func (svc *Service) pointsSnapshotFor(name string) pointsState {
	p := svc.panel
	if p == nil {
		return pointsState{}
	}
	p.pointsMu.Lock()
	defer p.pointsMu.Unlock()
	if st := p.points[name]; st != nil {
		return *st
	}
	return pointsState{}
}

// ---- 面板鉴权（P1：Basic Auth；仅当 config.panel_auth 非空时生效） ----

const panelAuthRealm = "seko2api panel"

// panelAuthOK：未配置 panel_auth → 放行（本地开发）；配置了 → 校验 Basic Auth（用户名/密码常数时间比较）。
func (svc *Service) panelAuthOK(r *http.Request) bool {
	want := svc.cfg.PanelAuth
	if want == "" {
		return true
	}
	user, pass, ok := r.BasicAuth()
	if !ok {
		return false
	}
	wantUser, wantPass, _ := strings.Cut(want, ":")
	uOK := subtle.ConstantTimeCompare([]byte(user), []byte(wantUser)) == 1
	pOK := subtle.ConstantTimeCompare([]byte(pass), []byte(wantPass)) == 1
	return uOK && pOK
}

// panelAuth 保护 /panel、/、/v1/stats、/admin/*；未认证回 401 + WWW-Authenticate（浏览器弹登录框）。
func (svc *Service) panelAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !svc.panelAuthOK(r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="`+panelAuthRealm+`", charset="UTF-8"`)
			writePanelJSON(w, http.StatusUnauthorized, map[string]any{
				"error": map[string]string{"code": codeAuth, "message": "panel authentication required"},
			})
			return
		}
		next(w, r)
	}
}

// ---- 路由处理 ----

func (svc *Service) handlePanel(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; "+
			"img-src 'self' https: data:; media-src 'self' https:; connect-src 'self'; "+
			"base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	_, _ = w.Write(panelHTML)
}

func (svc *Service) handlePanelSlash(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/panel", http.StatusTemporaryRedirect)
}

func (svc *Service) handleRootRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/panel", http.StatusTemporaryRedirect)
}

func writePanelJSON(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ---- 脱敏工具 ----

// maskMiddle 保留首尾若干字符，中间用 … 代替；太短的串不泄露任何字符。
func maskMiddle(s string, head, tail int) string {
	r := []rune(s)
	if len(r) == 0 {
		return ""
	}
	if len(r) <= head+tail+4 {
		return "…"
	}
	return string(r[:head]) + "…" + string(r[len(r)-tail:])
}

// jwtSubject 从 JWT 的 payload 解出展示用昵称（userName / loginId）。不验签，只用于展示。
func jwtSubject(tok string) string {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		UserName string `json:"userName"`
		LoginID  string `json:"loginId"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return ""
	}
	if claims.UserName != "" {
		return truncateRunes(claims.UserName, 40)
	}
	return truncateRunes(claims.LoginID, 40)
}

// ---- 视图构造 ----

type accountView struct {
	Name             string   `json:"name"`
	UserID           string   `json:"user_id"`
	ClientIDHint     string   `json:"client_id_hint"`
	TokenHint        string   `json:"token_hint"`
	TokenSubject     string   `json:"token_subject,omitempty"`
	CanvasID         string   `json:"canvas_id"`
	CanvasConfigured bool     `json:"canvas_configured"`
	CanvasDiscovered bool     `json:"canvas_discovered,omitempty"`
	PointsTotal      *float64 `json:"points_total"`
	PointsUsed       *float64 `json:"points_used"`
	PointsFetchedAt  int64    `json:"points_fetched_at,omitempty"`
	PointsError      string   `json:"points_error,omitempty"`
	// 每日登录积分（daily.go）：daily_login_today=今天（北京时间）是否已确认领取。
	DailyLoginToday  bool   `json:"daily_login_today"`
	DailyLoginDate   string `json:"daily_login_date,omitempty"`
	DailyLoginAt     int64  `json:"daily_login_at,omitempty"`
	DailyLoginResult string `json:"daily_login_result,omitempty"` // claimed | already
	DailyLoginError  string `json:"daily_login_error,omitempty"`
	// 账号池运维（对齐 miora2api 面板）：source=config|panel（panel 账号可删除）；disabled=已禁用。
	Source   string `json:"source"`
	Disabled bool   `json:"disabled"`
	// Usable=启用 且 无余额查询错误 且 无签到失败（面板「可用」统计口径）。
	Usable   bool   `json:"usable"`
	Active   int    `json:"active"`
	Capacity int    `json:"capacity"`
	Status   string `json:"status"` // ok | warn | disabled
}

func (svc *Service) accountViews() []accountView {
	entries := svc.accts.list()
	out := make([]accountView, 0, len(entries))
	for _, e := range entries {
		acc := e.Acc
		v := accountView{
			Name:             acc.Name,
			UserID:           maskMiddle(acc.UserID, 4, 4),
			ClientIDHint:     maskMiddle(acc.ClientID, 4, 4),
			TokenHint:        fmt.Sprintf("JWT · %d 字符", len(acc.Token)),
			TokenSubject:     jwtSubject(acc.Token),
			CanvasID:         acc.CanvasID,
			CanvasConfigured: acc.CanvasID != "",
			Capacity:         cap(e.Sem),
			Source:           e.Source,
			Disabled:         e.Disabled,
			Status:           "ok",
		}
		v.Active = len(e.Sem)
		if !v.CanvasConfigured {
			svc.canvasMu.Lock()
			if id, ok := svc.canvasID[acc.Name]; ok && id != "" {
				v.CanvasID = id
				v.CanvasDiscovered = true
			}
			svc.canvasMu.Unlock()
			if v.CanvasID == "" {
				v.Status = "warn"
			}
		}
		ps := svc.pointsSnapshotFor(acc.Name)
		if ps.HasValue {
			total, used := ps.Total, ps.Used
			v.PointsTotal = &total
			v.PointsUsed = &used
			v.PointsFetchedAt = ps.FetchedAt.Unix()
		}
		if ps.Err != "" {
			v.PointsError = ps.Err
			v.Status = "warn"
		}
		v.DailyLoginToday, v.DailyLoginDate, v.DailyLoginAt, v.DailyLoginResult, v.DailyLoginError =
			dailyLoginView(svc.dailyLoginSnapshot(acc.Name), svc.now())
		if e.Disabled {
			v.Status = "disabled"
			v.Usable = false
		} else {
			v.Usable = v.PointsError == "" && (v.DailyLoginToday || v.DailyLoginError == "")
		}
		out = append(out, v)
	}
	return out
}

// accountViewByName 返回单个账号的视图（找不到返回 nil）。
func (svc *Service) accountViewByName(name string) *accountView {
	views := svc.accountViews()
	for i := range views {
		if views[i].Name == name {
			return &views[i]
		}
	}
	return nil
}

type taskView struct {
	ID              string  `json:"id"`
	Source          string  `json:"source"` // ark | videos
	Model           string  `json:"model"`
	UpstreamModel   string  `json:"upstream_model,omitempty"`
	Account         string  `json:"account,omitempty"`
	Prompt          string  `json:"prompt,omitempty"`
	Status          string  `json:"status"`
	Error           string  `json:"error,omitempty"`
	ErrorCode       string  `json:"error_code,omitempty"`
	Duration        int     `json:"duration,omitempty"`
	DurationActual  float64 `json:"duration_actual,omitempty"`
	Resolution      string  `json:"resolution,omitempty"`
	Ratio           string  `json:"ratio,omitempty"`
	EstimatedPoints int     `json:"estimated_points,omitempty"`
	ActualPoints    float64 `json:"actual_points,omitempty"`
	TokenEstimate   int     `json:"token_estimate,omitempty"`
	CreatedAt       int64   `json:"created_at"`
	UpdatedAt       int64   `json:"updated_at,omitempty"`
	Archived        bool    `json:"archived,omitempty"`
	ArtifactBytes   int64   `json:"artifact_bytes,omitempty"`
	ArtifactWidth   int     `json:"artifact_width,omitempty"`
	ArtifactHeight  int     `json:"artifact_height,omitempty"`
	VideoURL        string  `json:"video_url,omitempty"`
	ArtifactError   string  `json:"artifact_error,omitempty"`
}

func (svc *Service) videoTasksCopy() []*videoTask {
	svc.videoMu.Lock()
	defer svc.videoMu.Unlock()
	out := make([]*videoTask, 0, len(svc.videos))
	for _, t := range svc.videos {
		if t == nil {
			continue
		}
		cp := *t
		out = append(out, &cp)
	}
	return out
}

// taskViews 返回最近 panelTaskCap 条任务（新→旧）与任务总数。
func taskViews(arkTasks []*ArkTask, videos []*videoTask) ([]taskView, int) {
	total := len(arkTasks) + len(videos)
	// 两路各取最近的至多 100 条再合并，历史任务无需构造视图。
	arkTasks = arkTasks[:min(len(arkTasks), panelTaskCap)]
	if len(videos) > panelTaskCap {
		sort.Slice(videos, func(i, j int) bool {
			if videos[i].CreatedAt != videos[j].CreatedAt {
				return videos[i].CreatedAt > videos[j].CreatedAt
			}
			return videos[i].ID > videos[j].ID
		})
		videos = videos[:panelTaskCap]
	}
	out := make([]taskView, 0, len(arkTasks)+len(videos))
	for _, t := range arkTasks {
		v := taskView{
			ID:              t.ID,
			Source:          "ark",
			Model:           t.Model,
			UpstreamModel:   t.UpstreamModel,
			Account:         t.Account,
			Prompt:          truncateRunes(t.Prompt, 1200),
			Status:          t.Status,
			Duration:        t.Duration,
			DurationActual:  t.DurationActual,
			Resolution:      t.Resolution,
			Ratio:           t.Ratio,
			EstimatedPoints: t.EstimatedPoints,
			ActualPoints:    t.ActualPoints,
			CreatedAt:       t.CreatedAt,
			UpdatedAt:       t.UpdatedAt,
			Archived:        t.ArchivedURL != "",
			ArtifactBytes:   t.ArtifactBytes,
			ArtifactWidth:   t.ArtifactWidth,
			ArtifactHeight:  t.ArtifactHeight,
			ArtifactError:   artifactErrorText(t.ArtifactLastError),
		}
		if t.Error != nil {
			v.Error = truncateRunes(t.Error.Message, 300)
			v.ErrorCode = t.Error.Code
		}
		if tok, ok := t.TokenEstimate(); ok {
			v.TokenEstimate = tok
		}
		if t.ArchivedURL != "" {
			v.VideoURL = t.ArchivedURL
		} else if t.Status == arkStatusSucceeded {
			v.VideoURL = t.VideoURL
		}
		out = append(out, v)
	}
	for _, vt := range videos {
		st := "running"
		var updated int64
		if vt.CompletedAt > 0 {
			st = "completed"
			updated = vt.CompletedAt
		}
		out = append(out, taskView{
			ID:            vt.ID,
			Source:        "videos",
			Model:         vt.RequestedModel,
			UpstreamModel: vt.UpstreamModel,
			Account:       vt.Account,
			Prompt:        truncateRunes(vt.Prompt, 1200),
			Status:        st,
			Duration:      vt.Seconds,
			Resolution:    vt.Resolution,
			Ratio:         vt.Size,
			CreatedAt:     vt.CreatedAt,
			UpdatedAt:     updated,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > panelTaskCap {
		out = out[:panelTaskCap]
	}
	return out, total
}

type artifactView struct {
	ID        string  `json:"id"`
	Kind      string  `json:"kind"` // video | image
	URL       string  `json:"url"`
	CreatedAt int64   `json:"created_at"`
	Model     string  `json:"model"`
	Prompt    string  `json:"prompt,omitempty"`
	Width     int     `json:"width,omitempty"`
	Height    int     `json:"height,omitempty"`
	Bytes     int64   `json:"bytes,omitempty"`
	Points    float64 `json:"points,omitempty"`
	Duration  int     `json:"duration,omitempty"`
	Source    string  `json:"source,omitempty"`
}

func artifactViews(arkTasks []*ArkTask, images []imageGenRecord) ([]artifactView, int) {
	out := make([]artifactView, 0, min(len(arkTasks), panelArtifactCap)+len(images))
	total := 0
	for _, t := range arkTasks {
		if t.Status != arkStatusSucceeded {
			continue
		}
		url := t.ArchivedURL
		if url == "" {
			url = t.VideoURL
		}
		if url == "" {
			continue
		}
		total++
		if total > panelArtifactCap {
			continue
		}
		out = append(out, artifactView{
			ID:        t.ID,
			Kind:      "video",
			URL:       url,
			CreatedAt: t.CreatedAt,
			Model:     t.Model,
			Prompt:    truncateRunes(t.Prompt, 200),
			Width:     t.ArtifactWidth,
			Height:    t.ArtifactHeight,
			Bytes:     t.ArtifactBytes,
			Points:    t.ActualPoints,
			Duration:  t.DurationOut(),
			Source:    "ark",
		})
	}
	for _, rec := range images {
		if rec.URL == "" {
			continue
		}
		total++
		out = append(out, artifactView{
			ID:        fmt.Sprintf("img-%d", rec.ID),
			Kind:      "image",
			URL:       rec.URL,
			CreatedAt: rec.TS,
			Model:     rec.Model,
			Prompt:    rec.Prompt,
			Points:    rec.Points,
			Source:    "image",
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > panelArtifactCap {
		out = out[:panelArtifactCap]
	}
	return out, total
}

type panelImagePrice struct {
	Res           string `json:"res"`
	Type          int    `json:"type"`
	Quality       string `json:"quality,omitempty"` // 画质档名（仅支持画质的模型有值；空 = 该模型不分画质档）
	QualityID     int    `json:"quality_id,omitempty"`
	PromoPoints   int    `json:"promo_points"`   // 历史促销价（NB3 限时25折，已过期）
	ListPoints    int    `json:"list_points"`    // 目录原价
	CurrentPoints int    `json:"current_points"` // 当前生效价
}

type panelImageModel struct {
	Name              string            `json:"name"`
	DisplayName       string            `json:"display_name"`
	Desc              string            `json:"desc,omitempty"`
	Aliases           []string          `json:"aliases"`
	Upstream          string            `json:"upstream"`
	Family            string            `json:"family"`
	Standard          bool              `json:"standard"` // false = 不进站点标准生图下拉（短剧 / 多格专用）
	PromptMin         int               `json:"prompt_min"`
	PromptMax         int               `json:"prompt_max"`
	MaxRefs           int               `json:"max_refs"`
	Counts            []int             `json:"counts"`
	Ratios            []string          `json:"ratios"`
	Resolutions       []string          `json:"resolutions"`        // 支持的档位名（升序）
	DefaultResolution string            `json:"default_resolution"` // 默认档位名
	Backgrounds       []string          `json:"backgrounds"`        // 支持的背景档（["auto","opaque","transparent"]；不支持 = []）
	Qualities         []string          `json:"qualities"`          // 支持的画质档（["low","medium",…]；不支持 = []）
	DefaultQuality    string            `json:"default_quality,omitempty"`
	Prices            []panelImagePrice `json:"prices"` // 非质量模型：每档位一行；质量模型：档位 × 画质
}

type panelVideoRes struct {
	Name         string  `json:"name"`
	Type         int     `json:"type"`
	PointsPerSec float64 `json:"points_per_sec"`
	Membership   string  `json:"membership"`
	Available    bool    `json:"available"`
	PointsMin    int     `json:"points_min"`
	PointsMax    int     `json:"points_max"`
}

type panelVideoModel struct {
	Name        string          `json:"name"`
	DisplayName string          `json:"display_name"`
	Aliases     []string        `json:"aliases"`
	Upstream    string          `json:"upstream"`
	PromptMin   int             `json:"prompt_min"`
	PromptMax   int             `json:"prompt_max"`
	MinSeconds  int             `json:"min_seconds"`
	MaxSeconds  int             `json:"max_seconds"`
	Ratios      []string        `json:"ratios"`
	Resolutions []panelVideoRes `json:"resolutions"`
}

type panelModels struct {
	Image []panelImageModel `json:"image"`
	Video []panelVideoModel `json:"video"`
}

func ratioNames(ids []int) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if r, ok := ratioByID(id); ok {
			out = append(out, r.Name)
		}
	}
	return out
}

func buildPanelModels() panelModels {
	pm := panelModels{Image: make([]panelImageModel, 0, len(Models)), Video: []panelVideoModel{}}
	for _, m := range Models {
		im := panelImageModel{
			Name:        m.Name,
			DisplayName: m.DisplayName,
			Desc:        m.Desc,
			Aliases:     append([]string(nil), m.Aliases...),
			Upstream:    m.Upstream,
			Family:      m.Family,
			Standard:    m.Standard,
			PromptMin:   m.PromptMin,
			PromptMax:   m.PromptMax,
			MaxRefs:     m.MaxRefs,
			Counts:      append([]int(nil), m.Counts...),
			Ratios:      m.RatioNames(),
			Resolutions: m.ResNames(),
			Backgrounds: []string{},
			Qualities:   []string{},
		}
		if im.Aliases == nil {
			im.Aliases = []string{}
		}
		if def, ok := resByType(m.defaultResType()); ok {
			im.DefaultResolution = def.Name
		}
		for _, bg := range m.Backgrounds {
			im.Backgrounds = append(im.Backgrounds, bgName(bg))
		}
		for _, q := range m.Qualities {
			im.Qualities = append(im.Qualities, QualityName(q))
		}
		if m.SupportsQuality() {
			im.DefaultQuality = QualityName(m.DefaultQuality)
		}
		for _, rt := range m.ResTypes {
			pr, ok := resByType(rt)
			if !ok {
				continue
			}
			if !m.SupportsQuality() {
				im.Prices = append(im.Prices, panelImagePrice{
					Res:           pr.Name,
					Type:          rt,
					PromoPoints:   m.PromoPoints[rt],
					ListPoints:    m.Points[rt],
					CurrentPoints: m.PointsFor(rt, 0),
				})
				continue
			}
			for _, q := range m.Qualities {
				im.Prices = append(im.Prices, panelImagePrice{
					Res:           pr.Name,
					Type:          rt,
					Quality:       QualityName(q),
					QualityID:     q,
					ListPoints:    m.PointsFor(rt, q),
					CurrentPoints: m.PointsFor(rt, q),
				})
			}
		}
		pm.Image = append(pm.Image, im)
	}
	for _, m := range VideoModels {
		vm := panelVideoModel{
			Name:        m.Name,
			DisplayName: m.DisplayName,
			Aliases:     append([]string(nil), m.Aliases...),
			Upstream:    m.Upstream,
			PromptMin:   m.PromptMin,
			PromptMax:   m.PromptMax,
			MinSeconds:  m.MinSeconds,
			MaxSeconds:  m.MaxSeconds,
			Ratios:      ratioNames(m.Ratios),
		}
		if vm.Aliases == nil {
			vm.Aliases = []string{}
		}
		for _, r := range m.Resolutions {
			vm.Resolutions = append(vm.Resolutions, panelVideoRes{
				Name:         r.Name,
				Type:         r.Type,
				PointsPerSec: r.PointsPerSec,
				Membership:   r.Membership,
				Available:    r.Membership == "FREE",
				PointsMin:    r.Points(m.MinSeconds),
				PointsMax:    r.Points(m.MaxSeconds),
			})
		}
		pm.Video = append(pm.Video, vm)
	}
	return pm
}

// bgName 返回 backgroundType id 的名称（1 auto / 2 opaque / 3 transparent）。
func bgName(id int) string {
	switch id {
	case bgAuto:
		return "auto"
	case bgOpaque:
		return "opaque"
	case bgTransparent:
		return "transparent"
	}
	return fmt.Sprintf("%d", id)
}

type panelPromo struct {
	Active      bool   `json:"active"`
	EndsAt      int64  `json:"ends_at"`
	EndsAtText  string `json:"ends_at_text"`
	RemainingS  int64  `json:"remaining_s"`
	WindowLabel string `json:"window_label"`
}

func buildPanelPromo(now time.Time) panelPromo {
	cst := time.FixedZone("UTC+8", 8*3600)
	active := now.Before(promoEndAt)
	var rem int64
	if active {
		rem = int64(promoEndAt.Sub(now).Seconds())
	}
	return panelPromo{
		Active:      active,
		EndsAt:      promoEndAt.Unix(),
		EndsAtText:  promoEndAt.In(cst).Format("2006-01-02 15:04:05") + " (UTC+8)",
		RemainingS:  rem,
		WindowLabel: "2026-12-14 20:00:00 ~ 2026-12-22 23:59:59 (UTC+8)",
	}
}

type panelCostRow struct {
	Source          string  `json:"source"` // ark | videos | image
	Model           string  `json:"model"`
	Resolution      string  `json:"resolution,omitempty"`
	Count           int     `json:"count"`
	Succeeded       int     `json:"succeeded"`
	Failed          int     `json:"failed"`
	Items           int     `json:"items"`
	PointsActual    float64 `json:"points_actual"`
	PointsEstimated float64 `json:"points_estimated"`
	AvgPoints       float64 `json:"avg_points"`
	AvgSeconds      float64 `json:"avg_seconds"`
}

type panelStatusCount struct {
	Status string `json:"status"`
	Count  int    `json:"count"`
}

type panelUsage struct {
	PointsActualVideo    float64            `json:"points_actual_video"`
	PointsActualImages   float64            `json:"points_actual_images"`
	PointsEstimatedTotal float64            `json:"points_estimated_total"`
	TaskTotal            int                `json:"task_total"`
	TaskSucceeded        int                `json:"task_succeeded"`
	TaskActive           int                `json:"task_active"`
	TaskFailed           int                `json:"task_failed"`
	ImagesTotal          int                `json:"images_total"`
	ImagesCalls          int                `json:"images_calls"`
	TokensEstimated      int                `json:"tokens_estimated"`
	ArtifactBytes        int64              `json:"artifact_bytes"`
	Artifacts            int                `json:"artifacts"`
	CostMatrix           []panelCostRow     `json:"cost_matrix"`
	TaskStatus           []panelStatusCount `json:"task_status"`
	ByModel              []panelCostRow     `json:"by_model"`
}

// buildUsage 聚合方舟任务 + /v1/videos 内存任务 + 同步生图记录（全部来自进程内现存记录）。
func (svc *Service) buildUsage(arkTasks []*ArkTask, videoTasks []*videoTask, images []imageGenRecord) panelUsage {
	u := panelUsage{CostMatrix: []panelCostRow{}, TaskStatus: []panelStatusCount{}, ByModel: []panelCostRow{}}
	type key struct{ src, model, res string }
	rows := map[key]*panelCostRow{}
	rowFor := func(src, model, res string) *panelCostRow {
		k := key{src, model, res}
		r := rows[k]
		if r == nil {
			r = &panelCostRow{Source: src, Model: model, Resolution: res}
			rows[k] = r
		}
		return r
	}
	arkDurSum := map[key]int64{}
	arkDurN := map[key]int64{}
	statusCount := map[string]int{}

	for _, t := range arkTasks {
		u.TaskTotal++
		statusCount[t.Status]++
		switch t.Status {
		case arkStatusSucceeded:
			u.TaskSucceeded++
		case arkStatusFailed, arkStatusExpired, arkStatusCancelled:
			u.TaskFailed++
		default:
			u.TaskActive++
		}
		r := rowFor("ark", t.Model, t.Resolution)
		r.Count++
		r.Items++
		r.PointsActual += t.ActualPoints
		r.PointsEstimated += float64(t.EstimatedPoints)
		u.PointsActualVideo += t.ActualPoints
		u.PointsEstimatedTotal += float64(t.EstimatedPoints)
		if tok, ok := t.TokenEstimate(); ok {
			u.TokensEstimated += tok
		}
		switch t.Status {
		case arkStatusSucceeded:
			r.Succeeded++
		case arkStatusFailed, arkStatusExpired, arkStatusCancelled:
			r.Failed++
		}
		if arkIsTerminal(t.Status) && t.UpdatedAt > t.CreatedAt {
			k := key{"ark", t.Model, t.Resolution}
			arkDurSum[k] += t.UpdatedAt - t.CreatedAt
			arkDurN[k]++
		}
		if t.ArchivedURL != "" {
			u.Artifacts++
			u.ArtifactBytes += t.ArtifactBytes
		}
	}

	for _, vt := range videoTasks {
		u.TaskTotal++
		st := "running"
		if vt.CompletedAt > 0 {
			st = "completed"
			u.TaskSucceeded++
		} else {
			u.TaskActive++
		}
		statusCount[st]++
		r := rowFor("videos", vt.RequestedModel, vt.Resolution)
		r.Count++
		r.Items++
		if st == "completed" {
			r.Succeeded++
			if vt.CompletedAt > vt.CreatedAt {
				r.AvgSeconds += float64(vt.CompletedAt - vt.CreatedAt)
			}
		}
		if m := FindVideoModel(vt.RequestedModel); m != nil {
			if res, ok := m.resolution(vt.Resolution); ok {
				est := res.Points(vt.Seconds)
				r.PointsEstimated += float64(est)
				u.PointsEstimatedTotal += float64(est)
			}
		}
	}

	for _, rec := range images {
		u.ImagesCalls++
		u.ImagesTotal += rec.Count
		u.PointsActualImages += rec.Points
		u.PointsEstimatedTotal += rec.Points
		res := rec.Size
		if res == "" {
			res = rec.SizeRequested
		}
		if res == "" {
			res = "native"
		}
		r := rowFor("image", rec.Model, res)
		r.Count++
		r.Succeeded++
		r.Items += rec.Count
		r.PointsActual += rec.Points
		r.PointsEstimated += rec.Points
		if rec.ElapsedMS > 0 {
			r.AvgSeconds += float64(rec.ElapsedMS) / 1000.0
		}
	}

	for k, r := range rows {
		if r.Count > 0 {
			r.AvgPoints = r.PointsActual / float64(r.Count)
		}
		switch k.src {
		case "image":
			r.AvgSeconds = r.AvgSeconds / float64(r.Count)
		case "ark":
			if n := arkDurN[k]; n > 0 {
				r.AvgSeconds = float64(arkDurSum[k]) / float64(n)
			} else {
				r.AvgSeconds = 0
			}
		case "videos":
			if r.Succeeded > 0 {
				r.AvgSeconds = r.AvgSeconds / float64(r.Succeeded)
			} else {
				r.AvgSeconds = 0
			}
		}
		u.CostMatrix = append(u.CostMatrix, *r)
	}
	sort.Slice(u.CostMatrix, func(i, j int) bool {
		if u.CostMatrix[i].Source != u.CostMatrix[j].Source {
			return u.CostMatrix[i].Source < u.CostMatrix[j].Source
		}
		if u.CostMatrix[i].Model != u.CostMatrix[j].Model {
			return u.CostMatrix[i].Model < u.CostMatrix[j].Model
		}
		return u.CostMatrix[i].Resolution < u.CostMatrix[j].Resolution
	})

	// 按模型汇总（总览页用）
	byModel := map[key]*panelCostRow{}
	for _, r := range u.CostMatrix {
		k := key{src: r.Source, model: r.Model}
		m := byModel[k]
		if m == nil {
			m = &panelCostRow{Source: r.Source, Model: r.Model}
			byModel[k] = m
		}
		m.Count += r.Count
		m.Succeeded += r.Succeeded
		m.Failed += r.Failed
		m.Items += r.Items
		m.PointsActual += r.PointsActual
		m.PointsEstimated += r.PointsEstimated
	}
	for _, m := range byModel {
		if m.Count > 0 {
			m.AvgPoints = m.PointsActual / float64(m.Count)
		}
		u.ByModel = append(u.ByModel, *m)
	}
	sort.Slice(u.ByModel, func(i, j int) bool {
		if u.ByModel[i].PointsActual != u.ByModel[j].PointsActual {
			return u.ByModel[i].PointsActual > u.ByModel[j].PointsActual
		}
		return u.ByModel[i].Model < u.ByModel[j].Model
	})

	order := []string{"running", "queued", "completed", "succeeded", "failed", "expired", "cancelled"}
	seen := map[string]bool{}
	for _, st := range order {
		if n := statusCount[st]; n > 0 {
			u.TaskStatus = append(u.TaskStatus, panelStatusCount{Status: st, Count: n})
			seen[st] = true
		}
	}
	for st, n := range statusCount {
		if !seen[st] && n > 0 {
			u.TaskStatus = append(u.TaskStatus, panelStatusCount{Status: st, Count: n})
		}
	}
	return u
}

type panelStats struct {
	Version             string           `json:"version"`
	Now                 int64            `json:"now"`
	StartedAt           int64            `json:"started_at"`
	UptimeS             int64            `json:"uptime_s"`
	Accounts            []accountView    `json:"accounts"`
	PointsTotal         float64          `json:"points_total"`
	PointsUsed          float64          `json:"points_used"`
	PointsKnown         int              `json:"points_known"`
	PointsErrorAccounts int              `json:"points_error_accounts"`
	Tasks               []taskView       `json:"tasks"`
	TasksTotal          int              `json:"tasks_total"`
	Artifacts           []artifactView   `json:"artifacts"`
	ArtifactsTotal      int              `json:"artifacts_total"`
	Images              []imageGenRecord `json:"images"`
	Models              panelModels      `json:"models"`
	Promo               panelPromo       `json:"promo"`
	Usage               panelUsage       `json:"usage"`
	LogCapacity         int              `json:"log_capacity"`
	LogRetained         int              `json:"log_retained"`
}

func (svc *Service) handlePanelStats(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	for _, e := range svc.accts.list() {
		acc := e.Acc
		svc.kickAccountPointsRefresh(&acc)
	}
	accounts := svc.accountViews()

	var ptsTotal, ptsUsed float64
	known, errN := 0, 0
	for _, a := range accounts {
		if a.PointsTotal != nil {
			ptsTotal += *a.PointsTotal
			known++
		}
		if a.PointsUsed != nil {
			ptsUsed += *a.PointsUsed
		}
		if a.PointsError != "" {
			errN++
		}
	}

	arkTasks := svc.ark.orderedTasks()
	vTasks := svc.videoTasksCopy()
	images := svc.panel.imagesCopy()

	tasks, tasksTotal := taskViews(arkTasks, vTasks)
	arts, artsTotal := artifactViews(arkTasks, images)

	start := now
	logN := 0
	if svc.panel != nil {
		start = svc.panel.start
		svc.panel.mu.Lock()
		logN = len(svc.panel.logs)
		svc.panel.mu.Unlock()
	}
	stats := panelStats{
		Version:             serviceVersion,
		Now:                 now.Unix(),
		StartedAt:           start.Unix(),
		UptimeS:             int64(now.Sub(start).Seconds()),
		Accounts:            accounts,
		PointsTotal:         ptsTotal,
		PointsUsed:          ptsUsed,
		PointsKnown:         known,
		PointsErrorAccounts: errN,
		Tasks:               tasks,
		TasksTotal:          tasksTotal,
		Artifacts:           arts,
		ArtifactsTotal:      artsTotal,
		Images:              images,
		Models:              buildPanelModels(),
		Promo:               buildPanelPromo(now),
		Usage:               svc.buildUsage(arkTasks, vTasks, images),
		LogCapacity:         panelLogCap,
		LogRetained:         logN,
	}
	writePanelJSON(w, http.StatusOK, stats)
}

type panelConfigView struct {
	Version                 string      `json:"version"`
	Listen                  string      `json:"listen"`
	DefaultModel            string      `json:"default_model"`
	AccountsCount           int         `json:"accounts_count"`
	APIKeysCount            int         `json:"api_keys_count"`
	PollIntervalMS          int         `json:"poll_interval_ms"`
	GenerationTimeoutS      int         `json:"generation_timeout_s"`
	MaxConcurrentPerAccount int         `json:"max_concurrent_per_account"`
	TaskStorePath           string      `json:"task_store_path"`
	ArkWorkerIntervalS      int         `json:"ark_worker_interval_s"`
	ArtifactWaitS           int         `json:"artifact_wait_s"`
	ArtifactEnabled         bool        `json:"artifact_enabled"`
	ArtifactDir             string      `json:"artifact_dir"`
	ArtifactBaseURL         string      `json:"artifact_base_url"`
	ArtifactFetchTimeoutS   int         `json:"artifact_fetch_timeout_s"`
	ArtifactMaxMB           int         `json:"artifact_max_mb"`
	TaskRetentionDays       int         `json:"task_retention_days"`
	TaskMaxCount            int         `json:"task_max_count"`
	PanelAuthEnabled        bool        `json:"panel_auth_enabled"`
	APIKeyRateLimitRPM      int         `json:"api_key_rate_limit_rpm"`
	MaxWaitingRequests      int         `json:"max_waiting_requests"`
	DailyLoginAuto          bool        `json:"daily_login_auto"`
	Env                     [][2]string `json:"env"`
	UptimeS                 int64       `json:"uptime_s"`
	StartedAt               int64       `json:"started_at"`
}

// envView 列出运行环境里的 SEKO2API_* 变量（名称 + 值；疑似凭据的值只显示「已设置（隐藏）」）。
func envView() [][2]string {
	out := [][2]string{}
	for _, kv := range os.Environ() {
		name, val, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(name, "SEKO2API_") {
			continue
		}
		un := strings.ToUpper(name)
		// 疑似凭据：token / bearer / API Key / 账号标识类变量一律隐藏（别把 *_RATE_LIMIT_RPM 这类数值配置误伤）。
		for _, kw := range []string{"TOKEN", "SECRET", "AUTH", "API_KEYS", "CLIENTID", "USER_ID"} {
			if strings.Contains(un, kw) {
				val = "已设置（隐藏）"
				break
			}
		}
		out = append(out, [2]string{name, val})
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

func (svc *Service) configView() panelConfigView {
	start := time.Now()
	if svc.panel != nil {
		start = svc.panel.start
	}
	cfg := svc.cfg
	return panelConfigView{
		Version:                 serviceVersion,
		Listen:                  cfg.Listen,
		DefaultModel:            cfg.DefaultModel,
		AccountsCount:           svc.accts.count(),
		APIKeysCount:            len(cfg.APIKeys),
		PollIntervalMS:          cfg.PollIntervalMS,
		GenerationTimeoutS:      cfg.GenerationTimeoutS,
		MaxConcurrentPerAccount: cfg.MaxConcurrentPerAccount,
		TaskStorePath:           cfg.TaskStorePath,
		ArkWorkerIntervalS:      cfg.ArkWorkerIntervalS,
		ArtifactWaitS:           cfg.ArtifactWaitS,
		ArtifactEnabled:         cfg.ArtifactEnabled(),
		ArtifactDir:             cfg.ArtifactDir,
		ArtifactBaseURL:         cfg.ArtifactBaseURL,
		ArtifactFetchTimeoutS:   cfg.ArtifactFetchTimeoutS,
		ArtifactMaxMB:           cfg.ArtifactMaxMB,
		TaskRetentionDays:       cfg.TaskRetentionDays,
		TaskMaxCount:            cfg.TaskMaxCount,
		PanelAuthEnabled:        cfg.PanelAuth != "",
		APIKeyRateLimitRPM:      cfg.APIKeyRateLimitRPM,
		MaxWaitingRequests:      cfg.MaxWaitingRequests,
		DailyLoginAuto:          cfg.DailyLoginAutoEnabled(),
		Env:                     envView(),
		UptimeS:                 int64(time.Since(start).Seconds()),
		StartedAt:               start.Unix(),
	}
}

func (svc *Service) handleAdminConfig(w http.ResponseWriter, r *http.Request) {
	writePanelJSON(w, http.StatusOK, svc.configView())
}

func (svc *Service) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if v := strings.TrimSpace(r.URL.Query().Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > panelLogCap {
		limit = panelLogCap
	}
	logs := svc.panel.logsCopy()
	total := len(logs)
	out := make([]reqLogEntry, 0, limit)
	for i := total - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, logs[i])
	}
	writePanelJSON(w, http.StatusOK, map[string]any{
		"logs":     out,
		"total":    total,
		"capacity": panelLogCap,
	})
}

type panelCount struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

type panelEndpointAgg struct {
	Endpoint string `json:"endpoint"`
	Total    int    `json:"total"`
	Failed   int    `json:"failed"`
}

type panelErrors struct {
	Total       int                `json:"total"`
	Failed      int                `json:"failed"`
	SuccessRate float64            `json:"success_rate"`
	AvgMS       float64            `json:"avg_ms"`
	ByCode      []panelCount       `json:"by_code"`
	ByStatus    []panelCount       `json:"by_status"`
	ByEndpoint  []panelEndpointAgg `json:"by_endpoint"`
	Retained    int                `json:"retained"`
	Capacity    int                `json:"capacity"`
}

func (svc *Service) handleAdminErrors(w http.ResponseWriter, r *http.Request) {
	logs := svc.panel.logsCopy()
	out := panelErrors{
		Total:      len(logs),
		ByCode:     []panelCount{},
		ByStatus:   []panelCount{},
		ByEndpoint: []panelEndpointAgg{},
		Retained:   len(logs),
		Capacity:   panelLogCap,
	}
	if len(logs) == 0 {
		writePanelJSON(w, http.StatusOK, out)
		return
	}
	codeN := map[string]int{}
	statusN := map[string]int{}
	epN := map[string]*panelEndpointAgg{}
	var sumMS int64
	for _, e := range logs {
		sumMS += e.Ms
		if e.Status >= 400 || e.Code != "" {
			out.Failed++
		}
		if e.Code != "" {
			codeN[e.Code]++
		}
		statusN[strconv.Itoa(e.Status)]++
		ep := epN[e.Endpoint]
		if ep == nil {
			ep = &panelEndpointAgg{Endpoint: e.Endpoint}
			epN[e.Endpoint] = ep
		}
		ep.Total++
		if e.Status >= 400 || e.Code != "" {
			ep.Failed++
		}
	}
	out.SuccessRate = float64(out.Total-out.Failed) / float64(out.Total)
	out.AvgMS = float64(sumMS) / float64(out.Total)
	for k, n := range codeN {
		out.ByCode = append(out.ByCode, panelCount{Key: k, Count: n})
	}
	for k, n := range statusN {
		out.ByStatus = append(out.ByStatus, panelCount{Key: k, Count: n})
	}
	for _, ep := range epN {
		out.ByEndpoint = append(out.ByEndpoint, *ep)
	}
	sortCounts := func(xs []panelCount) {
		sort.Slice(xs, func(i, j int) bool {
			if xs[i].Count != xs[j].Count {
				return xs[i].Count > xs[j].Count
			}
			return xs[i].Key < xs[j].Key
		})
	}
	sortCounts(out.ByCode)
	sortCounts(out.ByStatus)
	sort.Slice(out.ByEndpoint, func(i, j int) bool {
		if out.ByEndpoint[i].Total != out.ByEndpoint[j].Total {
			return out.ByEndpoint[i].Total > out.ByEndpoint[j].Total
		}
		return out.ByEndpoint[i].Endpoint < out.ByEndpoint[j].Endpoint
	})
	writePanelJSON(w, http.StatusOK, out)
}

func (svc *Service) handleAdminRefreshAccounts(w http.ResponseWriter, r *http.Request) {
	var wg sync.WaitGroup
	for _, e := range svc.accts.list() {
		acc := e.Acc
		if _, claimed := svc.claimPointsRefresh(&acc, panelManualGap, false); claimed {
			wg.Go(func() { svc.fetchAccountPoints(r.Context(), &acc) })
		}
	}
	wg.Wait()
	writePanelJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": svc.accountViews()})
}

func (svc *Service) handleAdminRefreshAccount(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	target := svc.accountByName(name)
	if target == nil {
		writePanelJSON(w, http.StatusNotFound, map[string]any{
			"ok":    false,
			"error": map[string]string{"code": codeNotFound, "message": "account not found"},
		})
		return
	}
	svc.refreshAccountPoints(r.Context(), target, panelManualGap)
	writePanelJSON(w, http.StatusOK, map[string]any{"ok": true, "account": svc.accountViewByName(name)})
}

// ---- 请求日志中间件 ----

type reqInfoCtxKey int

const reqInfoKey reqInfoCtxKey = 0

type reqInfo struct {
	account string
}

// setReqAccount 由 handler 在选中上游账号后调用，供请求日志归属账号（对日志中间件无副作用）。
func setReqAccount(r *http.Request, name string) {
	if r == nil {
		return
	}
	if ri, ok := r.Context().Value(reqInfoKey).(*reqInfo); ok && ri != nil {
		ri.account = name
	}
}

type logResponseWriter struct {
	http.ResponseWriter
	status int
	buf    []byte
}

const logBodyCaptureCap = 4096

func (w *logResponseWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *logResponseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status >= 400 && len(w.buf) < logBodyCaptureCap {
		n := logBodyCaptureCap - len(w.buf)
		if n > len(b) {
			n = len(b)
		}
		w.buf = append(w.buf, b[:n]...)
	}
	return w.ResponseWriter.Write(b)
}

func extractAPIError(buf []byte) (code, note string) {
	if len(buf) == 0 {
		return "", ""
	}
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(buf, &env); err != nil {
		return "", ""
	}
	return env.Error.Code, env.Error.Message
}

// withRequestLog 记录 API 请求（方法 / 路由模式 / 状态 / 业务码 / 耗时 / 账号）。
// /files 只记路由模式，路径含签名，不能落日志。
func (svc *Service) withRequestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path == "/" || path == "/healthz" || path == "/favicon.ico" ||
			strings.HasPrefix(path, "/panel") || strings.HasPrefix(path, "/admin/") || path == "/v1/stats" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		ri := &reqInfo{}
		r2 := r.WithContext(context.WithValue(r.Context(), reqInfoKey, ri))
		lw := &logResponseWriter{ResponseWriter: w}
		next.ServeHTTP(lw, r2)
		status := lw.status
		if status == 0 {
			status = http.StatusOK
		}
		var code, note string
		if status >= 400 {
			code, note = extractAPIError(lw.buf)
		}
		endpoint := r2.Pattern
		if endpoint == "" && strings.HasPrefix(path, "/files/") {
			endpoint = r.Method + " /files/{id}/{sig}/{name}"
		} else if endpoint == "" {
			endpoint = r.Method + " " + truncateRunes(path, 120)
		}
		svc.panel.recordRequest(reqLogEntry{
			TS:       time.Now().Unix(),
			Method:   r.Method,
			Endpoint: endpoint,
			Status:   status,
			Code:     code,
			Ms:       time.Since(start).Milliseconds(),
			Account:  ri.account,
			Note:     truncateRunes(note, 200),
		})
	})
}
