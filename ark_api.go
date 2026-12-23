package main

// ark_api.go — 方舟视频生成协议（Seedance 原生）出口的 HTTP 层。
//
//	POST   /api/v3/contents/generations/tasks            创建任务 → 200 {"id":"cgt-…"}（只有 id）
//	GET    /api/v3/contents/generations/tasks/{id}       查询 → canonical 任务对象
//	GET    /api/v3/contents/generations/tasks            列表（可选端点；filter.model/status/task_ids、page_num/page_size）
//	DELETE /api/v3/contents/generations/tasks/{id}       终态记录删除；running 不支持（上游无取消端点）
//
// 相位纪律（video-adapter §1 / §4）：
//   - POST 200 只等于「受理」；唯一成功判据是 GET 到 status=succeeded 且 content.video_url 非空；
//   - 提交期失败（参数 / 上游拒收）走 HTTP 4xx/5xx 的错误信封，不创建任务；
//   - 运行期失败落在任务对象里（status=failed + error{code,message}），查询请求本身仍 200；
//   - 观测期（查上游 detail 的网络/5xx 失败）回 5xx 可重试，绝不改 POST、不改任务状态。
//
// dry-run：请求头 `X-Avm-Dry-Run: 1`（或 `X-Dry-Run: 1`）→ 完整校验 + 翻译后直接回显将要发给上游的
// payload，**不调用上游、不落任务、不扣积分**（把「验证」和「花钱」解耦，计费红线见 skill 说明）。

import (
	"bytes"
	"context"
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
	"time"
)

// ---- 路由 / 鉴权 ----

// arkAuth 是方舟面的鉴权中间件：失败也用方舟错误信封（401 AuthenticationError / Unauthorized）；
// 与 /v1/* 共用同一组按 API Key 的令牌桶（超限 429 RateLimitExceeded.EndpointRPMExceeded + Retry-After）。
func (svc *Service) arkAuth(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := bearerKey(r)
		idx := svc.apiKeyIndex(key)
		if idx < 0 {
			writeArkError(w, &arkError{Status: http.StatusUnauthorized, Code: "AuthenticationError", Type: "Unauthorized", Message: "invalid or missing API key"})
			return
		}
		if ok, retry := svc.allowKeyRequest(idx); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			writeArkError(w, &arkError{Status: http.StatusTooManyRequests, Code: "RateLimitExceeded.EndpointRPMExceeded", Type: "TooManyRequests", Message: "api key rate limit exceeded; retry later"})
			return
		}
		next(w, r, svc.ark.Fingerprint(key))
	}
}

func writeArkJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func arkDryRun(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("X-Avm-Dry-Run")) == "1" || strings.TrimSpace(r.Header.Get("X-Dry-Run")) == "1"
}

// ---- 上游错误 → 方舟错误信封（按「谁的错」翻，不照抄上游码） ----

func arkErrFromUpstream(err error, stage string) *arkError {
	var ue *UpstreamError
	if errors.As(err, &ue) {
		log.Printf("ark upstream error stage=%s http=%d biz=%d", stage, ue.HTTPStatus, ue.BizCode)
		switch {
		case ue.HTTPStatus == 401 || ue.BizCode == 401 || ue.HTTPStatus == 403 || ue.BizCode == 403:
			// 渠道凭证失效是服务方的问题：502，不是 401（别让客户端去改请求体）。
			return &arkError{Status: 502, Code: "upstream_authentication_failed", Type: "InternalServerError", Message: "upstream account credentials are no longer valid or not permitted"}
		case ue.HTTPStatus == 429 || ue.BizCode == 429:
			return &arkError{Status: 429, Code: "RateLimitExceeded.EndpointRPMExceeded", Type: "TooManyRequests", Message: "upstream is rate limiting; retry later"}
		case ue.HTTPStatus == 400 || ue.BizCode == 400 || ue.BizCode == 422:
			return &arkError{Status: 400, Code: "InvalidParameter", Type: "BadRequest", Message: "upstream rejected the request parameters"}
		case ue.HTTPStatus >= 500:
			return &arkError{Status: 500, Code: "InternalServiceError", Type: "InternalServerError", Message: "upstream service error"}
		default:
			return &arkError{Status: 500, Code: "InternalServiceError", Type: "InternalServerError", Message: "upstream request failed"}
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &arkError{Status: 504, Code: "RequestTimeout", Type: "RequestTimeout", Message: "upstream request timed out"}
	}
	if errors.Is(err, context.Canceled) {
		return &arkError{Status: 504, Code: "RequestTimeout", Type: "RequestTimeout", Message: "request canceled"}
	}
	log.Printf("ark upstream internal error stage=%s err=%v", stage, err)
	return &arkError{Status: 502, Code: "InternalServiceError", Type: "InternalServerError", Message: "upstream request failed"}
}

// ---- POST /api/v3/contents/generations/tasks ----

func (svc *Service) handleArkCreate(w http.ResponseWriter, r *http.Request, keyFP string) {
	start := time.Now()
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeArkError(w, arkBadRequest("", "failed to read request body"))
		return
	}
	// 模型重定向（面板「模型重定向」规则，热生效）：先改写请求体里的 model，再走完整校验。
	plan, aerr := parseArkCreate(svc.rewriteArkModelBody(body))
	if aerr != nil {
		writeArkError(w, aerr)
		return
	}

	// dry-run：完整翻译后直接回显计划，不碰上游、不落任务、不扣积分。
	if arkDryRun(r) {
		warnings := plan.Warnings
		if warnings == nil {
			warnings = []string{}
		}
		writeArkJSON(w, http.StatusOK, map[string]any{
			"dry_run":   true,
			"billed":    false,
			"model":     plan.RequestedModel,
			"canonical": plan.Canonical(),
			"upstream": map[string]any{
				"method":  http.MethodPost,
				"path":    "/seko-api/seko-canvas/v1/canvas-node/multi-ref-video",
				"payload": plan.UpstreamRequest("<canvas-id-resolved-at-submit>"),
			},
			"estimated_points": plan.Points(),
			"warnings":         warnings,
		})
		return
	}

	acc, sem := svc.pickAccount()
	if acc == nil {
		writeArkError(w, &arkError{Status: http.StatusServiceUnavailable, Code: "InternalServiceError", Type: "InternalServerError", Message: "no enabled account available"})
		return
	}
	setReqAccount(r, acc.Name)
	ctx := r.Context()
	if acquired, limited := svc.acquireAccountSlot(ctx, sem); limited {
		w.Header().Set("Retry-After", "5")
		writeArkError(w, &arkError{Status: http.StatusTooManyRequests, Code: "RateLimitExceeded.EndpointRPMExceeded", Type: "TooManyRequests", Message: "too many requests waiting for an account slot; retry later"})
		return
	} else if !acquired {
		writeArkError(w, &arkError{Status: 504, Code: "RequestTimeout", Type: "RequestTimeout", Message: "request canceled while waiting for a free account slot"})
		return
	}
	release := func() { <-sem }

	canvasID, cerr := svc.canvasFor(ctx, acc)
	if cerr != nil {
		release()
		log.Printf("ark create: canvas lookup failed account=%s err=%v", acc.Name, cerr)
		writeArkError(w, &arkError{Status: 502, Code: "InternalServiceError", Type: "InternalServerError", Message: "upstream account has no usable canvas"})
		return
	}
	if ok, err := svc.sk.CheckPoints(ctx, acc, plan.Points()); err == nil && !ok {
		release()
		w.Header().Set("Retry-After", "60")
		writeArkError(w, &arkError{Status: 429, Code: "QuotaExceeded", Type: "TooManyRequests", Message: "upstream account has insufficient points"})
		return
	} else if err != nil {
		log.Printf("ark create: points check failed account=%s err=%v (continuing)", acc.Name, err)
	}

	sub, gerr := svc.sk.GenVideo(ctx, acc, plan.UpstreamRequest(canvasID))
	release()
	if gerr != nil {
		writeArkError(w, arkErrFromUpstream(gerr, "submit"))
		return
	}

	now := time.Now().Unix()
	task := &ArkTask{
		ID:                    svc.ark.NewID(time.Now()),
		UpstreamNodeID:        sub.NodeID,
		Account:               acc.Name,
		AccountUserID:         acc.UserID,
		KeyFingerprint:        keyFP,
		Model:                 plan.RequestedModel,
		UpstreamModel:         plan.Model.Upstream,
		Prompt:                plan.Prompt,
		Duration:              plan.Duration,
		Resolution:            plan.Resolution.Name,
		Ratio:                 plan.Ratio.Name,
		ExecutionExpiresAfter: plan.ExecutionExpiresAfter,
		SafetyIdentifier:      plan.SafetyIdentifier,
		CallbackURL:           plan.CallbackURL,
		ServiceTier:           "default",
		Priority:              0,
		OutputFormat:          "mp4",
		Draft:                 false,
		Status:                arkStatusRunning, // 上游提交即 GENERATING：本层没有独立排队，不产生 queued
		EstimatedPoints:       plan.Points(),
		PublicBase:            svc.publicBaseAtCreate(r),
		CreatedAt:             now,
		UpdatedAt:             now,
		StatusHistory:         []arkStatusEvent{{Status: arkStatusRunning, At: now}},
	}
	if perr := svc.ark.createWithRetry(task); perr != nil {
		// 上游已受理（已扣分）但本地记录失败：不能假装没发生，也不能让调用方盲目重试。
		log.Printf("ark create: persist failed id=%s node=%s err=%v", task.ID, sub.NodeID, perr)
		writeArkError(w, &arkError{Status: 500, Code: "InternalServiceError", Type: "InternalServerError",
			Message: "task was accepted upstream but could not be recorded; do not retry blindly (a retry would create a second billed task)"})
		return
	}

	log.Printf("ark create model=%s res=%s ratio=%s dur=%d pts=%d account=%s id=%s node=%s elapsed=%s",
		plan.RequestedModel, plan.Resolution.Name, plan.Ratio.Name, plan.Duration, plan.Points(), acc.Name, task.ID, sub.NodeID, time.Since(start).Round(time.Millisecond))
	writeArkJSON(w, http.StatusOK, map[string]string{"id": task.ID})
}

// ---- GET /api/v3/contents/generations/tasks/{id} ----

// applyArkObservation 把一次上游观测套用到任务记录（终态保护：已终态不再改）。
// 返回最新记录与「status 是否发生迁移」（迁移才触发回调推送）。
func (svc *Service) applyArkObservation(id string, obs arkObservation, now int64) (*ArkTask, bool) {
	statusChanged := false
	artifactWait := int64(svc.cfg.ArtifactWait().Seconds())
	updated, _, err := svc.ark.Update(id, func(cur *ArkTask) bool {
		if arkIsTerminal(cur.Status) {
			return false // 终态不可被非终态覆盖
		}
		switch obs.Status {
		case arkStatusSucceeded:
			statusChanged = true
			cur.Status = arkStatusSucceeded
			cur.Error = nil
			cur.VideoURL = obs.VideoURL
			cur.AudioURL = obs.AudioURL
			cur.DurationActual = obs.Duration
			if obs.Points > 0 {
				cur.ActualPoints = obs.Points
			}
			cur.ArtifactPendingSince = 0
			cur.UpdatedAt = now
			cur.StatusHistory = append(cur.StatusHistory, arkStatusEvent{Status: arkStatusSucceeded, At: now})
			return true
		case arkStatusFailed:
			statusChanged = true
			cur.Status = arkStatusFailed
			cur.Error = obs.Err
			if cur.Error == nil {
				cur.Error = &arkTaskError{Code: "InternalServiceError", Message: "upstream generation failed"}
			}
			// 失败也可能已扣分（实测 NB3 TIMEOUT 照扣）；有观测值就记，usage 照实给。
			if obs.Points > 0 {
				cur.ActualPoints = obs.Points
			}
			cur.UpdatedAt = now
			cur.StatusHistory = append(cur.StatusHistory, arkStatusEvent{Status: arkStatusFailed, At: now})
			return true
		case arkObsArtifactPending:
			// 产物闸门：上游报成功但没产物 —— 不判 succeeded，记下起点继续等；
			// 超过 artifact_wait 才判 failed + ArtifactMissing（自造码，文档已列）。
			if cur.ArtifactPendingSince == 0 {
				cur.ArtifactPendingSince = now
				return true // 落盘起点（updated_at 不动：状态没变）
			}
			if now-cur.ArtifactPendingSince > artifactWait {
				statusChanged = true
				cur.Status = arkStatusFailed
				cur.Error = &arkTaskError{Code: "ArtifactMissing", Message: fmt.Sprintf("upstream reported success but produced no video_url within %ds", artifactWait)}
				cur.UpdatedAt = now
				cur.StatusHistory = append(cur.StatusHistory, arkStatusEvent{Status: arkStatusFailed, At: now})
				return true
			}
			return false
		default: // running（含未知状态词收敛）
			changed := false
			if cur.ArtifactPendingSince != 0 {
				cur.ArtifactPendingSince = 0
				changed = true
			}
			if cur.Status != arkStatusRunning {
				cur.Status = arkStatusRunning
				cur.UpdatedAt = now
				cur.StatusHistory = append(cur.StatusHistory, arkStatusEvent{Status: arkStatusRunning, At: now})
				statusChanged = true
				changed = true
			}
			return changed
		}
	})
	if err != nil {
		log.Printf("ark observe: update failed id=%s err=%v", id, err)
		t, _ := svc.ark.Get(id)
		return t, false
	}
	return updated, statusChanged
}

// expireArkTask 本地判定过期：非终态且 now-created_at > execution_expires_after → expired。
func (svc *Service) expireArkTask(id string, now int64) (*ArkTask, bool) {
	changed := false
	updated, _, err := svc.ark.Update(id, func(cur *ArkTask) bool {
		if !arkExpired(cur, now) {
			return false
		}
		cur.Status = arkStatusExpired
		cur.Error = &arkTaskError{Code: "RequestTimeout", Message: fmt.Sprintf("task expired: execution_expires_after=%ds elapsed without a terminal status", cur.ExecutionExpiresAfter)}
		cur.UpdatedAt = now
		cur.StatusHistory = append(cur.StatusHistory, arkStatusEvent{Status: arkStatusExpired, At: now})
		changed = true
		return true
	})
	if err != nil {
		t, _ := svc.ark.Get(id)
		return t, false
	}
	return updated, changed
}

func (svc *Service) handleArkGet(w http.ResponseWriter, r *http.Request, keyFP string) {
	id := r.PathValue("id")
	t, ok := svc.ark.Get(id)
	if !ok || t.KeyFingerprint != keyFP {
		// 跨凭证读任务：本地直接 404，根本不发上游请求。
		writeArkError(w, arkTaskNotFound(id))
		return
	}
	now := time.Now().Unix()

	// 终态：直接回记录，不再打扰上游（重启后也能查）。
	// 成功终态若还没转存（首次抓取失败 / 旧记录），在这里补一次（有次数上限，失败不改变任务状态）。
	if arkIsTerminal(t.Status) {
		t = svc.archiveAndNotify(r.Context(), t, false, true)
		writeArkJSON(w, http.StatusOK, renderArkTask(t))
		return
	}
	if arkExpired(t, now) {
		cur, changed := svc.expireArkTask(id, now)
		if cur == nil {
			writeArkError(w, arkInternal("task state could not be updated"))
			return
		}
		if changed && cur.CallbackURL != "" {
			svc.dispatchArkCallback(svc.callbackCtx, id, true)
		}
		writeArkJSON(w, http.StatusOK, renderArkTask(cur))
		return
	}

	acc := svc.taskAccount(t.Account, t.AccountUserID)
	if acc == nil {
		writeArkError(w, arkInternal("task account is not configured"))
		return
	}
	detail, err := svc.sk.NodeDetail(r.Context(), acc, t.UpstreamNodeID)
	if err != nil {
		// 观测期失败：5xx 可重试，绝不改任务状态、绝不重新 POST。
		writeArkError(w, arkErrFromUpstream(err, "poll"))
		return
	}
	cur, statusChanged := svc.applyArkObservation(id, observeArkDetail(detail), time.Now().Unix())
	if cur == nil {
		writeArkError(w, arkInternal("task state could not be updated"))
		return
	}
	cur = svc.archiveAndNotify(r.Context(), cur, statusChanged, true)
	writeArkJSON(w, http.StatusOK, renderArkTask(cur))
}

// ---- GET /api/v3/contents/generations/tasks（可选端点 · 列表） ----

func (svc *Service) handleArkList(w http.ResponseWriter, r *http.Request, keyFP string) {
	q := r.URL.Query()
	statusFilter := strings.TrimSpace(q.Get("filter.status"))
	if statusFilter != "" && !arkIsValidStatus(statusFilter) {
		writeArkError(w, arkBadRequest("filter.status", "filter.status must be one of queued, running, succeeded, failed, expired, cancelled"))
		return
	}
	modelFilter := strings.TrimSpace(q.Get("filter.model"))
	tierFilter := strings.TrimSpace(q.Get("filter.service_tier"))
	taskIDs := map[string]bool{}
	for _, id := range q["filter.task_ids"] {
		if id != "" {
			taskIDs[id] = true
		}
	}
	pageNum, pageSize := 1, 20
	if v := strings.TrimSpace(q.Get("page_num")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			writeArkError(w, arkBadRequest("page_num", "page_num must be an integer in [1,500]"))
			return
		}
		pageNum = n
	}
	if v := strings.TrimSpace(q.Get("page_size")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			writeArkError(w, arkBadRequest("page_size", "page_size must be an integer in [1,500]"))
			return
		}
		pageSize = n
	}

	start := (pageNum - 1) * pageSize
	total := 0
	items := make([]map[string]any, 0, pageSize)
	for _, t := range svc.ark.orderedTasks() {
		if t.KeyFingerprint != keyFP {
			continue
		}
		if statusFilter != "" && t.Status != statusFilter {
			continue
		}
		if modelFilter != "" && t.Model != modelFilter {
			continue
		}
		if tierFilter != "" && t.ServiceTier != tierFilter {
			continue
		}
		if len(taskIDs) > 0 && !taskIDs[t.ID] {
			continue
		}
		if total >= start && len(items) < pageSize {
			items = append(items, renderArkTask(t))
		}
		total++
	}
	writeArkJSON(w, http.StatusOK, map[string]any{"items": items, "total": total})
}

// ---- DELETE /api/v3/contents/generations/tasks/{id} ----

// handleArkDelete 实现官方 DELETE 状态矩阵中本渠道能诚实兑现的部分：
//   - 终态（succeeded/failed/expired）→ 删除本地记录（之后查不到），200 {};
//   - running → 400：上游 Seko 没有取消端点，不能假装取消（否则调用方以为停了，上游其实还在跑、积分照扣）；
//   - queued：本渠道不产生该态。
func (svc *Service) handleArkDelete(w http.ResponseWriter, r *http.Request, keyFP string) {
	id := r.PathValue("id")
	t, ok := svc.ark.Get(id)
	if !ok || t.KeyFingerprint != keyFP {
		writeArkError(w, arkTaskNotFound(id))
		return
	}
	if !arkIsTerminal(t.Status) {
		writeArkError(w, &arkError{
			Status:  400,
			Code:    "InvalidParameter",
			Type:    "BadRequest",
			Param:   "id",
			Message: fmt.Sprintf("only queued tasks can be cancelled; this task is %s and this channel's upstream exposes no cancel endpoint. Poll it until terminal, then DELETE removes the local record.", t.Status),
		})
		return
	}
	if err := svc.ark.Delete(id); err != nil {
		log.Printf("ark delete: %s err=%v", id, err)
		writeArkError(w, arkInternal("task could not be deleted"))
		return
	}
	svc.removeArkArtifact(id) // 记录删了，capability URL 立即 404；文件一并清掉
	log.Printf("ark delete id=%s status=%s", id, t.Status)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("{}"))
}

// ---- 回调推送（适配层自己实现，不透传上游） ----

func arkCallbackPending(t *ArkTask) bool {
	return t.CallbackURL != "" && t.Status != arkStatusCancelled && t.CallbackPushedStatus != t.Status
}

func (svc *Service) callbackReady(t *ArkTask) bool {
	if !arkCallbackPending(t) {
		return false
	}
	if !svc.canArchive(t) {
		return true
	}
	// 直链兜底必须已有明确失败，且没有另一轮下载正在更新产物。
	if t.ArtifactAttempts == 0 || t.ArtifactLastError == "" {
		return false
	}
	svc.artifactMu.Lock()
	defer svc.artifactMu.Unlock()
	return svc.artifactBusy[t.ID] == nil
}

func (svc *Service) archiveAndNotify(ctx context.Context, t *ArkTask, changed, async bool) *ArkTask {
	if svc.canArchive(t) {
		stored := svc.archiveArkTask(ctx, t.ID)
		if stored == nil {
			return t
		}
		// 仅首次迁移且本次确实抓取失败时允许直链兜底。等待取消或未取得槽位不算失败。
		if svc.canArchive(stored) && (!changed || stored.ArtifactAttempts <= t.ArtifactAttempts) {
			return stored
		}
		t = stored
	}
	if (changed || arkIsTerminal(t.Status)) && arkCallbackPending(t) {
		svc.dispatchArkCallback(svc.callbackCtx, t.ID, async)
	}
	return t
}

func (svc *Service) tryCallbackSlot() bool {
	select {
	case svc.callbackSlots <- struct{}{}:
		return true
	default:
	}
	// 标记后再试一次，覆盖首次尝试与设置标记之间恰好释放槽位的竞态。
	svc.callbackOverflow.Store(true)
	select {
	case svc.callbackSlots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (svc *Service) dispatchArkCallback(ctx context.Context, id string, async bool) {
	if ctx.Err() != nil || !svc.tryCallbackSlot() {
		return
	}
	deliver := func(id string) {
		defer func() { <-svc.callbackSlots }()
		svc.arkPushCallback(ctx, id)
	}
	push := func() {
		deliver(id)
		// 只有发生过满槽才扫描，复用当前投递协程，新的满槽由下一次释放接力。
		for ctx.Err() == nil && svc.callbackOverflow.Swap(false) {
			for _, t := range svc.ark.orderedTasks() {
				if ctx.Err() != nil {
					return
				}
				if !arkIsTerminal(t.Status) || !svc.callbackReady(t) {
					continue
				}
				if !svc.tryCallbackSlot() {
					return
				}
				deliver(t.ID)
			}
		}
	}
	if async {
		svc.jobs.Go(push)
	} else {
		push()
	}
}

// arkPushCallback 在状态迁移后把「与 GET 同一份序列化」的任务对象 POST 给 callback_url。
// 幂等：同一状态只推一次（CallbackPushedStatus 占位）；5 秒超时、最多 3 次；cancelled 不推。
func (svc *Service) arkPushCallback(ctx context.Context, id string) {
	t, claimed, err := svc.ark.Update(id, func(cur *ArkTask) bool {
		if ctx.Err() != nil || !svc.callbackReady(cur) {
			return false
		}
		cur.CallbackPushedStatus = cur.Status
		cur.CallbackAttempts = 0
		cur.CallbackStatus = ""
		return true
	})
	if err != nil || !claimed {
		return
	}
	body, err := json.Marshal(renderArkTask(t))
	if err != nil {
		return
	}
	attempts, delivered := svc.postArkCallback(ctx, t.CallbackURL, body)
	_, _, err = svc.ark.Update(id, func(cur *ArkTask) bool {
		if cur.Status != t.Status || cur.CallbackPushedStatus != t.Status {
			return false
		}
		cur.CallbackAttempts = attempts
		if attempts == 0 {
			cur.CallbackPushedStatus = ""
		} else if delivered {
			cur.CallbackStatus = "delivered"
		} else {
			cur.CallbackStatus = "failed"
		}
		return true
	})
	if err != nil {
		log.Printf("ark callback bookkeeping failed id=%s err=%v", id, err)
	}
	log.Printf("ark callback id=%s status=%s attempts=%d delivered=%v", id, t.Status, attempts, delivered)
}

func (svc *Service) postArkCallback(parent context.Context, target string, body []byte) (int, bool) {
	client := svc.arkHTTP
	if client == nil {
		client = newArkCallbackClient()
	}
	for i := 1; i <= 3; i++ {
		if parent.Err() != nil {
			return i - 1, false
		}
		ok := false
		func() {
			ctx, cancel := context.WithTimeout(parent, 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
			if err != nil {
				return
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			ok = resp.StatusCode >= 200 && resp.StatusCode < 300
		}()
		if ok {
			return i, true
		}
		if i < 3 {
			select {
			case <-parent.Done():
				return i, false
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	return 3, false
}

// ---- 后台协调器（默认关闭；ark_worker_interval_s > 0 才启动） ----
//
// 惰性轮询做不到两件事：caller 不轮询时 callback_url 永不触发、execution_expires_after 看门狗永不生效。
// 本协调器周期性地：① 非终态且已过期的任务 → expired（+推送）；② 带 callback_url 的非终态任务 → 回查上游，
// 状态迁移则推送。单实例口径（进程内 Ticker）。

func (svc *Service) startArkWorker(ctx context.Context) {
	interval := svc.cfg.ArkWorkerInterval()
	if interval <= 0 {
		return
	}
	svc.jobs.Go(func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				svc.arkWorkerTick(ctx)
			}
		}
	})
}

func (svc *Service) arkWorkerTick(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, 4)
	for _, t := range svc.ark.orderedTasks() {
		if ctx.Err() != nil {
			return
		}
		if arkIsTerminal(t.Status) {
			if !svc.canArchive(t) && !arkCallbackPending(t) {
				continue
			}
		} else if t.CallbackURL == "" && !arkExpired(t, time.Now().Unix()) {
			continue
		}
		if !acquireSlot(ctx, slots) {
			return
		}
		wg.Go(func() {
			defer func() { <-slots }()
			svc.advanceArkTask(ctx, t)
		})
	}
}

func (svc *Service) advanceArkTask(ctx context.Context, t *ArkTask) {
	if arkIsTerminal(t.Status) {
		svc.archiveAndNotify(ctx, t, false, false)
		return
	}
	now := time.Now().Unix()
	if arkExpired(t, now) {
		if cur, changed := svc.expireArkTask(t.ID, now); changed && cur != nil && cur.CallbackURL != "" {
			svc.dispatchArkCallback(svc.callbackCtx, t.ID, false)
		}
		return
	}
	acc := svc.taskAccount(t.Account, t.AccountUserID)
	if acc == nil {
		return
	}
	detail, err := svc.sk.NodeDetail(ctx, acc, t.UpstreamNodeID)
	if err != nil {
		return // 观测期失败：下一轮再试
	}
	if cur, changed := svc.applyArkObservation(t.ID, observeArkDetail(detail), time.Now().Unix()); changed && cur != nil {
		svc.archiveAndNotify(ctx, cur, true, false)
	}
}

// ---- 回调出站的 SSRF 守卫（callback_url 是用户可控出站，单独过公网地址校验） ----

var errArkCallbackBlocked = errors.New("callback target is not a public address")

func newArkCallbackClient() *http.Client {
	tr := &http.Transport{
		Proxy:               nil,
		DialContext:         arkGuardedDialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:     90 * time.Second,
	}
	return &http.Client{Timeout: 5 * time.Second, Transport: tr}
}

func arkGuardedDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 4 * time.Second}
	return dialPublic(ctx, network, addr, net.DefaultResolver.LookupIPAddr, d.DialContext)
}

func dialPublic(ctx context.Context, network, addr string,
	lookup func(context.Context, string) ([]net.IPAddr, error),
	dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	// Transport 的拨号可能独立于请求存活，DNS 与所有候选地址共享总期限。
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := lookup(ctx, host)
	if err != nil {
		return nil, err
	}
	var firstErr error
	for _, ipa := range ips {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !arkIsPublicIP(ipa.IP) {
			firstErr = errArkCallbackBlocked
			continue
		}
		conn, derr := dial(ctx, network, net.JoinHostPort(ipa.IP.String(), port))
		if derr == nil {
			return conn, nil
		}
		firstErr = derr
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("no addresses for %s", host)
	}
	return nil, firstErr
}

func arkIsPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 { // 100.64.0.0/10 CGNAT
			return false
		}
	}
	return true
}

// rewriteArkModelBody 按面板「模型重定向」规则改写方舟创建请求体里的 model 字段。
// 未命中规则 / 无规则 / 请求体不是 JSON 对象 → 原样返回（让 parseArkCreate 报它自己的错）。
func (svc *Service) rewriteArkModelBody(body []byte) []byte {
	if svc.pstore == nil {
		return body
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}
	rawModel, ok := m["model"]
	if !ok {
		return body
	}
	var name string
	if err := json.Unmarshal(rawModel, &name); err != nil {
		return body
	}
	trimmed := strings.TrimSpace(name)
	redirected := svc.redirectModel(trimmed)
	if redirected == trimmed || redirected == "" {
		return body
	}
	nb, err := json.Marshal(redirected)
	if err != nil {
		return body
	}
	m["model"] = nb
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}
