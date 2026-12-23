package main

// daily.go — 每日登录积分自动领取（上游积分任务 taskType=login）。
//
// 上游事实（2026-12-23 实测，见 docs/upstream/seko-daily-login.md）：
//
//	POST /guodong-api/guodong-point-fusion/v1/points/tasks/complete  {"taskType":"login"}
//	     → {"code":200,"msg":"领取成功","data":null}           本次领取成功
//	     → {"code":1008000001,"msg":"任务已完成，无法重复领取"}  今天已经领过（幂等）
//
// 奖励 10 分（免费会员 functionSettings.dailyGiftPoints=10），expireTime=当日 23:59:59（北京时间），
// 当日 24:00 清零 ⇒ 每天北京时间 0 点之后必须重新领取一次；只读余额不会触发发放。
//
// 调度：后台循环启动即扫一遍（重启/首次部署当天补领），之后每 30s 扫一遍：
//   - 北京时间「今天」已确认领取的账号直接跳过（零上游请求）；
//   - 未领取的账号调一次 CompleteLoginTask（200=本次领取 / 1008000001=今天早已领过，都记为今天已领）；
//   - 失败按指数退避重试（1m 起，封顶 30m），成功后清空错误；
//   - 领取成功后立刻 forceRefresh 回查余额，刷新面板积分缓存。
//
// 状态只在内存：重启后为空，首次扫描用一次 complete 拿 1008000001 即可恢复「今天已领」。
// 同一账号单飞：同时只有一个上游领取请求，其余调用等待其结果（面板手动触发与后台扫描不打架）。

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"
)

const (
	dailyLoginSweep = 30 * time.Second // 扫描周期：北京时间 0 点后最迟 ~30s 内完成当日领取
	dailyRetryBase  = time.Minute      // 失败重试退避起步
	dailyRetryMax   = 30 * time.Minute // 失败重试退避上限
)

// cstZone 是站点自然日所在时区（北京时间 UTC+8，无夏令时）。
// 用 FixedZone 而不是 LoadLocation：distroless 镜像不带 tzdata。
var cstZone = time.FixedZone("CST", 8*3600)

// cstDate 返回 t 在北京时间下的自然日（YYYY-MM-DD）。
func cstDate(t time.Time) string { return t.In(cstZone).Format("2006-01-02") }

// dailyClaimState 是单账号的当日登录积分领取状态（内存态；由 svc.dailyMu 保护）。
type dailyClaimState struct {
	Date        string    // 已确认领取的北京时间日期（YYYY-MM-DD）
	At          time.Time // 确认时间（本地时钟）
	Result      string    // claimed（本次领取）| already（今天此前已领过）
	LastAttempt time.Time // 最近一次尝试时间（失败退避用）
	LastError   string    // 最近一次失败原因（成功后清空）
	FailCount   int       // 连续失败次数（退避用）
}

// dailyRetryBackoff 返回连续失败 failCount 次后的重试间隔：1m → 2m → 4m … 封顶 30m。
func dailyRetryBackoff(failCount int) time.Duration {
	d := dailyRetryBase
	for i := 1; i < failCount && d < dailyRetryMax; i++ {
		d *= 2
	}
	if d > dailyRetryMax {
		d = dailyRetryMax
	}
	return d
}

// now 返回当前时间（测试可通过 svc.nowFn 注入时钟）。
func (svc *Service) now() time.Time {
	if svc.nowFn != nil {
		return svc.nowFn()
	}
	return time.Now()
}

// dailyLoginLoop 是后台调度循环：启动先扫一次，之后每 30s 扫一次，ctx 取消即退出。
// 不纳入 svc.jobs.Wait（同 retentionLoop：不拖住 HTTP 排空）。
func (svc *Service) dailyLoginLoop(ctx context.Context) {
	svc.dailyLoginSweepOnce(ctx, false)
	t := time.NewTicker(dailyLoginSweep)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			svc.dailyLoginSweepOnce(ctx, false)
		}
	}
}

// dailyLoginSweepOnce 并发检查全部启用账号并领取当日登录积分；manual=true 跳过失败退避（面板手动触发）。
// 禁用账号不领取（面板仍显示其状态）。
func (svc *Service) dailyLoginSweepOnce(ctx context.Context, manual bool) {
	var wg sync.WaitGroup
	for _, e := range svc.accts.list() {
		if e.Disabled {
			continue
		}
		acc := e.Acc
		wg.Go(func() { svc.claimDailyLogin(ctx, &acc, manual) })
	}
	wg.Wait()
}

// claimDailyLogin 确保某账号「今天（北京时间）」的登录积分已领取，返回最新状态快照。
//
// 已确认今天领过 → 直接返回（不打上游）；失败退避期内（非 manual）→ 直接返回；
// 同一账号并发调用单飞：后来者等待在途请求结束并返回同一结果。
func (svc *Service) claimDailyLogin(ctx context.Context, acc *Account, manual bool) dailyClaimState {
	for {
		today := cstDate(svc.now())

		svc.dailyMu.Lock()
		st := svc.daily[acc.Name]
		if st == nil {
			st = &dailyClaimState{}
			svc.daily[acc.Name] = st
		}
		if st.Date == today {
			out := *st
			svc.dailyMu.Unlock()
			return out
		}
		if ch, ok := svc.dailyInflight[acc.Name]; ok {
			svc.dailyMu.Unlock()
			select {
			case <-ch:
				manual = false // 等到的就是最新一次尝试的结果：失败也按退避处理，不再立即重打上游
				continue
			case <-ctx.Done():
				return svc.dailyLoginSnapshot(acc.Name)
			}
		}
		now := svc.now()
		if !manual && st.LastError != "" && now.Sub(st.LastAttempt) < dailyRetryBackoff(st.FailCount) {
			out := *st
			svc.dailyMu.Unlock()
			return out
		}
		done := make(chan struct{})
		svc.dailyInflight[acc.Name] = done
		st.LastAttempt = now
		startAt := now
		svc.dailyMu.Unlock()

		claimed, err := svc.sk.CompleteLoginTask(ctx, acc)
		doneAt := svc.now()

		svc.dailyMu.Lock()
		st = svc.daily[acc.Name]
		if err != nil {
			// 进程退出/请求取消导致的失败不算账号问题，不进退避；其余错误记下并按退避重试。
			if ctx.Err() == nil {
				st.LastError = upstreamErrText(err)
				st.FailCount++
			}
		} else {
			// 用发起时间定日期：若请求恰好跨过北京时间零点，次日扫描会再幂等补一次
			// （新的一天已发 → complete 回 1008000001；仍发在旧的一天 → complete 回 200 补领）。
			st.Date = cstDate(startAt)
			st.At = doneAt
			st.Result = "already"
			if claimed {
				st.Result = "claimed"
			}
			st.LastError = ""
			st.FailCount = 0
		}
		out := *st
		delete(svc.dailyInflight, acc.Name)
		close(done)
		svc.dailyMu.Unlock()

		switch {
		case err != nil:
			if ctx.Err() == nil {
				log.Printf("daily-login %s: %s (retry in %s)", acc.Name, out.LastError, dailyRetryBackoff(out.FailCount))
			}
		case claimed:
			log.Printf("daily-login %s: claimed today's login points (%s)", acc.Name, out.Date)
			svc.refreshPointsAfterClaim(ctx, acc)
		default:
			log.Printf("daily-login %s: already claimed today (%s)", acc.Name, out.Date)
		}
		return out
	}
}

// dailyLoginSnapshot 返回账号的每日领取状态快照（无记录返回零值）。
func (svc *Service) dailyLoginSnapshot(name string) dailyClaimState {
	svc.dailyMu.Lock()
	defer svc.dailyMu.Unlock()
	if st := svc.daily[name]; st != nil {
		return *st
	}
	return dailyClaimState{}
}

// accountByName 按名称查账号（含禁用账号；找不到返回 nil）。
func (svc *Service) accountByName(name string) *Account {
	if e := svc.accts.byName(name); e != nil {
		acc := e.Acc
		return &acc
	}
	return nil
}

// handleAdminClaimDaily 立即为全部账号领取当日登录积分（已领的跳过；失败的不等退避直接重试）。
func (svc *Service) handleAdminClaimDaily(w http.ResponseWriter, r *http.Request) {
	svc.dailyLoginSweepOnce(r.Context(), true)
	writePanelJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": svc.accountViews()})
}

// handleAdminClaimDailyAccount 立即为单个账号领取当日登录积分。
func (svc *Service) handleAdminClaimDailyAccount(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	target := svc.accountByName(name)
	if target == nil {
		writePanelJSON(w, http.StatusNotFound, map[string]any{
			"ok":    false,
			"error": map[string]string{"code": codeNotFound, "message": "account not found"},
		})
		return
	}
	svc.claimDailyLogin(r.Context(), target, true)
	views := svc.accountViews()
	var view *accountView
	for i := range views {
		if views[i].Name == name {
			view = &views[i]
			break
		}
	}
	writePanelJSON(w, http.StatusOK, map[string]any{"ok": true, "account": view})
}

// dailyLoginView 返回账号在面板视图里的每日签到字段（今日是否已领 / 最近确认信息 / 错误）。
// now 为当前时间（北京时间自然日与 st.Date 比较）。
func dailyLoginView(st dailyClaimState, now time.Time) (today bool, date string, at int64, result, errText string) {
	if st.Date == "" {
		return false, "", 0, "", st.LastError
	}
	date = st.Date
	at = st.At.Unix()
	result = st.Result
	if st.Date == cstDate(now) {
		return true, date, at, result, st.LastError
	}
	// 昨天（或更早）的确认结果：今天尚未领取
	return false, date, at, result, st.LastError
}
