package main

// ratelimit.go — 按 API Key 的令牌桶限流（P1）。
//
// 每把 api_keys[i] 一个桶：速率 api_key_rate_limit_rpm/60 个/秒，突发 min(60, max(10, rpm/10))。
// 仅覆盖带 API Key 的推理接口（/v1/* 与 /api/v3/*），面板（/panel、/v1/stats、/admin/*）走独立的 Basic Auth。
// 桶按 key 下标隔离：一把 key 打满不影响另一把；非法 key 在鉴权阶段就 401，不会消耗桶。

import (
	"math"
	"sync"
	"time"
)

type tokenBucket struct {
	mu     sync.Mutex
	rate   float64 // 每秒补充的令牌数
	burst  float64 // 桶容量
	tokens float64
	last   time.Time
}

func newTokenBucket(rpm int) *tokenBucket {
	if rpm <= 0 {
		return nil
	}
	rate := float64(rpm) / 60.0
	burst := math.Max(10, math.Min(60, float64(rpm)/10.0))
	return &tokenBucket{rate: rate, burst: burst, tokens: burst, last: time.Now()}
}

// allow 消费一个令牌。被拒时返回建议的 Retry-After 秒数（向上取整，至少 1）。
func (b *tokenBucket) allow(now time.Time) (bool, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if now.After(b.last) {
		b.tokens = math.Min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	need := (1 - b.tokens) / b.rate
	retry := int(math.Ceil(need))
	if retry < 1 {
		retry = 1
	}
	return false, retry
}
