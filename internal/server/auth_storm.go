package server

import (
	"log"
	"sync"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

const (
	// authStormWindow 刷新凭证成功后再次收到 401 的归因窗口。
	// 刚换上的新 token 立刻又 401，基本排除「凭证自然过期」——多为上游会话吊销 / 风控。
	authStormWindow = 120 * time.Second
	// authStormAlertCooldown 同一账号的告警防刷屏冷却（与参考实现 24h 口径一致）。
	authStormAlertCooldown = 24 * time.Hour
)

// authStormGate 进程内 401 风暴识别（吸收 TraeWorkAssistant 14b13249 P2-5）。
// noteRefreshOK 记录「401 触发 refresh 成功」的时刻，detect401 在窗口内再次遇到
// 401 时打显式 WARN 告警，便于区分「凭证过期」与「会话吊销/风控」。
// 一轮风暴只报一次（命中后清除时间戳），24h 内同号不重复刷屏。
type authStormGate struct {
	mu        sync.Mutex
	refreshOK map[auth.AccountKey]time.Time
	alerted   map[auth.AccountKey]time.Time
}

var authStorm = &authStormGate{
	refreshOK: make(map[auth.AccountKey]time.Time),
	alerted:   make(map[auth.AccountKey]time.Time),
}

// noteRefreshOK 记录 refresh 成功时刻，顺便清理过期条目防内存增长。
func (g *authStormGate) noteRefreshOK(key auth.AccountKey, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k, ts := range g.refreshOK {
		if now.Sub(ts) > authStormWindow*4 {
			delete(g.refreshOK, k)
		}
	}
	for k, ts := range g.alerted {
		if now.Sub(ts) > authStormAlertCooldown {
			delete(g.alerted, k)
		}
	}
	g.refreshOK[key] = now
}

// detect401 在收到 401 时检查是否命中「刷新后短窗再 401」。命中返回 true（已告警）。
func (g *authStormGate) detect401(key auth.AccountKey, label string, now time.Time) bool {
	g.mu.Lock()
	ts, ok := g.refreshOK[key]
	delete(g.refreshOK, key) // 一轮风暴只报一次；下次「refresh 成功→再 401」重新计窗
	if !ok || now.Sub(ts) > authStormWindow {
		g.mu.Unlock()
		return false
	}
	if last, ok := g.alerted[key]; ok && now.Sub(last) < authStormAlertCooldown {
		g.mu.Unlock()
		return false
	}
	g.alerted[key] = now
	g.mu.Unlock()
	log.Printf("WARN: [server] 401 storm acct=%s: %ds after successful token refresh another 401 arrived; "+
		"suspected upstream session revocation / risk control (re-login may not help; wait or appeal)",
		label, int(now.Sub(ts).Seconds()))
	return true
}
