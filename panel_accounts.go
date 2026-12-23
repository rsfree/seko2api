package main

// panel_accounts.go — 账号池运维 + 积分流水 + 模型重定向（对齐 miora2api 面板的 /admin/* 能力）。
//
//	POST   /admin/accounts                     添加账号（手动导入：token / user_id / clientid / canvas_id?）
//	DELETE /admin/accounts/{name}              删除面板添加的账号（config 账号不可删，只能禁用）
//	POST   /admin/accounts/{name}/disable      禁用账号（不参与轮询选号、不自动领登录积分）
//	POST   /admin/accounts/{name}/enable       启用账号
//	POST   /admin/accounts/reconcile           对账：领今日积分 + 刷新全部余额
//	GET    /admin/points/history               余额流水（本服务观测留痕，内存环 300 条）
//	GET    /admin/points/logs?account=&limit=  积分明细（上游官方流水 /points/view/logs）
//	GET    /admin/model-redirect               模型重定向规则
//	PUT    /admin/model-redirect               整表替换模型重定向规则（归一化 + 校验后生效）
//
// 所有端点都走 panelAuth（与 /panel、/v1/stats 同一套 Basic Auth）；错误信封 {"ok":false,"error":{code,message}}。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// panelErr 写面板统一错误信封。
func panelErr(w http.ResponseWriter, status int, code, msg string) {
	writePanelJSON(w, status, map[string]any{
		"ok":    false,
		"error": map[string]string{"code": code, "message": msg},
	})
}

// jwtUserID 从 JWT payload 里取 userId（数字或字符串均可，不验签，仅用于一致性校验）。
func jwtUserID(tok string) string {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		UserID json.RawMessage `json:"userId"`
	}
	if json.Unmarshal(raw, &claims) != nil || len(claims.UserID) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(claims.UserID, &s); err == nil {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(string(claims.UserID))
}

func hasSpaceOrCtrl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// ---- 添加账号 ----

type addAccountRequest struct {
	Name     string `json:"name"`
	Token    string `json:"token"`
	UserID   string `json:"user_id"`
	ClientID string `json:"clientid"`
	CanvasID string `json:"canvas_id"`
}

func (svc *Service) handleAdminAddAccount(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	var req addAccountRequest
	if err := decodeRequestBody(r.Body, &req); err != nil {
		panelErr(w, http.StatusBadRequest, codeInvalidParameter, "request body must be a JSON object")
		return
	}
	req.Token = strings.TrimSpace(req.Token)
	req.UserID = strings.TrimSpace(req.UserID)
	req.ClientID = strings.TrimSpace(req.ClientID)
	req.CanvasID = strings.TrimSpace(req.CanvasID)
	name := normalizeAccountName(req.Name, req.UserID)

	switch {
	case !acctNameRe.MatchString(name):
		panelErr(w, http.StatusBadRequest, codeInvalidParameter, "name must be 1-32 chars of [A-Za-z0-9_.-] starting with a letter or digit (empty = use user_id)")
		return
	case req.Token == "" || req.UserID == "" || req.ClientID == "":
		panelErr(w, http.StatusBadRequest, codeInvalidParameter, "token / user_id / clientid are all required")
		return
	case len(req.Token) > 4096 || len(req.UserID) > 128 || len(req.ClientID) > 128 || len(req.CanvasID) > 64:
		panelErr(w, http.StatusBadRequest, codeInvalidParameter, "field too long")
		return
	case hasSpaceOrCtrl(req.Token) || hasSpaceOrCtrl(req.UserID) || hasSpaceOrCtrl(req.ClientID) || hasSpaceOrCtrl(req.CanvasID):
		panelErr(w, http.StatusBadRequest, codeInvalidParameter, "token / user_id / clientid / canvas_id must not contain whitespace")
		return
	}
	// token 若带 userId 声明，必须与填写的 user_id 一致（防手误把两个账号的字段拼在一起）。
	if uid := jwtUserID(req.Token); uid != "" && uid != req.UserID {
		panelErr(w, http.StatusBadRequest, codeInvalidParameter, "token userId does not match user_id")
		return
	}
	if svc.accts.count() >= maxAccounts {
		panelErr(w, http.StatusBadRequest, codeInvalidParameter, fmt.Sprintf("account pool is full (limit %d)", maxAccounts))
		return
	}
	if svc.accts.byName(name) != nil {
		panelErr(w, http.StatusConflict, codeInvalidParameter, fmt.Sprintf("account %q already exists", name))
		return
	}
	if svc.sk == nil || svc.sk.WC == nil {
		panelErr(w, http.StatusServiceUnavailable, codeInternal, "upstream client is not configured")
		return
	}

	cand := Account{Name: name, Token: req.Token, UserID: req.UserID, ClientID: req.ClientID, CanvasID: req.CanvasID}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	// 上游探活：读一次余额（只读）。失败 = 凭据无效或上游不可达，不落盘。
	info, err := svc.sk.Points(ctx, &cand)
	if err != nil {
		panelErr(w, http.StatusBadRequest, codeInvalidParameter, "credential check failed: "+upstreamErrText(err))
		return
	}
	// 没填画布 id 时顺手发现一次（失败不致命：首次请求还会再自动发现）。
	if cand.CanvasID == "" {
		if ids, lerr := svc.sk.ListCanvases(ctx, &cand); lerr == nil && len(ids) > 0 {
			cand.CanvasID = ids[0]
		}
	}

	if err := svc.accts.add(newAcctEntry(cand, false, acctSourcePanel, svc.cfg.MaxConcurrentPerAccount)); err != nil {
		panelErr(w, http.StatusConflict, codeInvalidParameter, err.Error())
		return
	}
	if _, perr := svc.pstore.update(func(st *PanelState) error {
		for _, a := range st.Accounts {
			if a.Name == cand.Name {
				return fmt.Errorf("account %q already exists", cand.Name)
			}
		}
		st.Accounts = append(st.Accounts, cand)
		// 同名曾出现在禁用名单里的，添加后视为启用。
		kept := st.Disabled[:0]
		for _, n := range st.Disabled {
			if n != cand.Name {
				kept = append(kept, n)
			}
		}
		st.Disabled = kept
		return nil
	}); perr != nil {
		svc.accts.remove(cand.Name)
		panelErr(w, http.StatusInternalServerError, codeInternal, "persist panel state failed")
		return
	}

	// 用探活结果初始化余额缓存与流水（首次观测）。
	p := svc.panel
	p.pointsMu.Lock()
	st := p.points[cand.Name]
	if st == nil {
		st = &pointsState{}
		p.points[cand.Name] = st
	}
	svc.applyPointsLocked(cand.Name, st, info, nil, "init")
	p.pointsMu.Unlock()

	log.Printf("panel: account %s added (source=panel, canvas=%v)", cand.Name, cand.CanvasID != "")
	writePanelJSON(w, http.StatusOK, map[string]any{"ok": true, "account": svc.accountViewByName(cand.Name)})
}

// ---- 删除 / 禁用 / 启用 ----

func (svc *Service) handleAdminDeleteAccount(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	e := svc.accts.byName(name)
	if e == nil {
		panelErr(w, http.StatusNotFound, codeNotFound, "account not found")
		return
	}
	if e.Source != acctSourcePanel {
		panelErr(w, http.StatusBadRequest, codeInvalidParameter, "config accounts cannot be deleted from the panel; disable them instead")
		return
	}
	if _, err := svc.pstore.update(func(st *PanelState) error {
		kept := make([]Account, 0, len(st.Accounts))
		for _, a := range st.Accounts {
			if a.Name != name {
				kept = append(kept, a)
			}
		}
		st.Accounts = kept
		dis := st.Disabled[:0]
		for _, n := range st.Disabled {
			if n != name {
				dis = append(dis, n)
			}
		}
		st.Disabled = dis
		return nil
	}); err != nil {
		panelErr(w, http.StatusInternalServerError, codeInternal, "persist panel state failed")
		return
	}
	svc.accts.remove(name)
	svc.clearAccountPoints(name)
	svc.canvasMu.Lock()
	delete(svc.canvasID, name)
	svc.canvasMu.Unlock()
	svc.dailyMu.Lock()
	delete(svc.daily, name)
	svc.dailyMu.Unlock()
	log.Printf("panel: account %s deleted (source=panel)", name)
	writePanelJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": svc.accountViews()})
}

func (svc *Service) handleAdminDisableAccount(w http.ResponseWriter, r *http.Request) {
	svc.handleAdminSetAccountDisabled(w, r, true)
}

func (svc *Service) handleAdminEnableAccount(w http.ResponseWriter, r *http.Request) {
	svc.handleAdminSetAccountDisabled(w, r, false)
}

func (svc *Service) handleAdminSetAccountDisabled(w http.ResponseWriter, r *http.Request, disabled bool) {
	name := r.PathValue("name")
	if svc.accts.byName(name) == nil {
		panelErr(w, http.StatusNotFound, codeNotFound, "account not found")
		return
	}
	if _, err := svc.pstore.update(func(st *PanelState) error {
		out := make([]string, 0, len(st.Disabled)+1)
		found := false
		for _, n := range st.Disabled {
			if n == name {
				found = true
				if disabled {
					out = append(out, n)
				}
				continue
			}
			out = append(out, n)
		}
		if disabled && !found {
			out = append(out, name)
		}
		st.Disabled = out
		return nil
	}); err != nil {
		panelErr(w, http.StatusInternalServerError, codeInternal, "persist panel state failed")
		return
	}
	svc.accts.setDisabled(name, disabled)
	writePanelJSON(w, http.StatusOK, map[string]any{"ok": true, "account": svc.accountViewByName(name)})
}

// ---- 对账（领今日积分 + 刷新全部余额） ----

func (svc *Service) handleAdminReconcile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var (
		mu                     sync.Mutex
		claimed, already, badN int
		wg                     sync.WaitGroup
	)
	for _, e := range svc.accts.list() {
		if e.Disabled {
			continue
		}
		acc := e.Acc
		wg.Go(func() {
			before := svc.dailyLoginSnapshot(acc.Name)
			st := svc.claimDailyLogin(ctx, &acc, true)
			svc.refreshAccountPoints(ctx, &acc, 0) // 强制刷新余额（跳过 3s 节流，仍受单飞保护）
			today := cstDate(svc.now())
			mu.Lock()
			defer mu.Unlock()
			switch {
			case st.Date == today && st.Result == "claimed" && before.Date != today:
				claimed++ // 本次对账新领到
			case st.Date == today:
				already++ // 今天早已领过（本次只做余额确认）
			default:
				badN++ // 领取失败（错误见账号视图 daily_login_error）
			}
		})
	}
	wg.Wait()
	writePanelJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"accounts": svc.accountViews(),
		"summary":  map[string]any{"claimed": claimed, "already": already, "failed": badN},
	})
}

// ---- 余额流水（本地观测） ----

func (svc *Service) handleAdminPointsHistory(w http.ResponseWriter, r *http.Request) {
	events, summary := svc.pointsHistory()
	writePanelJSON(w, http.StatusOK, map[string]any{"ok": true, "events": events, "summary": summary})
}

// ---- 积分明细（上游官方流水） ----

func (svc *Service) handleAdminPointsLogs(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("account"))
	var acc *Account
	if name == "" {
		if entries := svc.accts.list(); len(entries) > 0 {
			a := entries[0].Acc
			acc, name = &a, a.Name
		}
	} else {
		acc = svc.accountByName(name)
	}
	if acc == nil {
		panelErr(w, http.StatusNotFound, codeNotFound, "account not found")
		return
	}
	limit := 50
	if v := strings.TrimSpace(r.URL.Query().Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	if svc.sk == nil || svc.sk.WC == nil {
		panelErr(w, http.StatusServiceUnavailable, codeInternal, "upstream client is not configured")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	page, err := svc.sk.PointsLogs(ctx, acc, 1, limit)
	if err != nil {
		panelErr(w, http.StatusBadGateway, codeInternal, "points logs query failed: "+upstreamErrText(err))
		return
	}
	writePanelJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"account": name,
		"total":   page.Total,
		"rows":    page.Rows,
	})
}

// ---- 模型重定向 ----

func (svc *Service) handleAdminModelRedirectGet(w http.ResponseWriter, r *http.Request) {
	rules := svc.pstore.modelRedirectRules()
	if rules == nil {
		rules = []ModelRedirectRule{}
	}
	targets := make([]string, 0, len(Models)+len(VideoModels))
	for _, m := range Models {
		targets = append(targets, m.Name)
	}
	for _, m := range VideoModels {
		targets = append(targets, m.Name)
	}
	writePanelJSON(w, http.StatusOK, map[string]any{"ok": true, "redirect": rules, "targets": targets})
}

func (svc *Service) handleAdminModelRedirectPut(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req struct {
		Redirect []ModelRedirectRule `json:"redirect"`
	}
	if err := decodeRequestBody(r.Body, &req); err != nil {
		panelErr(w, http.StatusBadRequest, codeInvalidParameter, "request body must be a JSON object")
		return
	}
	rules := normalizeModelRedirect(req.Redirect)
	if len(req.Redirect) > maxModelRedirectRules {
		panelErr(w, http.StatusBadRequest, codeInvalidParameter, fmt.Sprintf("too many rules (limit %d)", maxModelRedirectRules))
		return
	}
	if err := validateModelRedirect(rules); err != nil {
		panelErr(w, http.StatusBadRequest, codeInvalidParameter, err.Error())
		return
	}
	saved, err := svc.pstore.update(func(st *PanelState) error {
		st.ModelRedirect = rules
		return nil
	})
	if err != nil {
		panelErr(w, http.StatusInternalServerError, codeInternal, "persist panel state failed")
		return
	}
	out := saved.ModelRedirect
	if out == nil {
		out = []ModelRedirectRule{}
	}
	writePanelJSON(w, http.StatusOK, map[string]any{"ok": true, "redirect": out})
}

// errNoEnabledAccount 在无可用账号时给面板/接口的提示复用。
var errNoEnabledAccount = errors.New("no enabled account available")
