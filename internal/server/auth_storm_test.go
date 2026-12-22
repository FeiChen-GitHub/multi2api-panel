package server

import (
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// TestAuthStormGate 401 风暴识别：仅「refresh 成功 → 120s 内再 401」命中一次，
// 超窗 / 未刷新 / 24h 冷却内不重复告警。
func TestAuthStormGate(t *testing.T) {
	g := &authStormGate{refreshOK: map[auth.AccountKey]time.Time{}, alerted: map[auth.AccountKey]time.Time{}}
	key := auth.AccountKey("wb-test")
	base := time.Unix(1_800_000_000, 0)

	// 未记录 refresh 成功时不告警。
	if g.detect401(key, "test", base) {
		t.Fatal("detect401 without prior refresh must be false")
	}
	g.noteRefreshOK(key, base)
	// 窗口内再 401 → 命中并清窗（一轮风暴只报一次）。
	if !g.detect401(key, "test", base.Add(30*time.Second)) {
		t.Fatal("detect401 within 120s window must be true")
	}
	if g.detect401(key, "test", base.Add(31*time.Second)) {
		t.Fatal("second detect401 in same storm must be false")
	}
	// 24h 防重：重新记录 refresh 成功但仍在告警冷却期。
	g.noteRefreshOK(key, base.Add(1*time.Hour))
	if g.detect401(key, "test", base.Add(2*time.Hour)) {
		t.Fatal("alert within 24h cooldown must be suppressed")
	}
	// 冷却过期后重新计窗 → 再次告警。
	g.noteRefreshOK(key, base.Add(25*time.Hour))
	if !g.detect401(key, "test", base.Add(25*time.Hour+10*time.Second)) {
		t.Fatal("alert after 24h cooldown must fire")
	}
	// 超窗（>120s）不告警。
	g.noteRefreshOK(key, base.Add(30*time.Hour))
	if g.detect401(key, "test", base.Add(30*time.Hour+121*time.Second)) {
		t.Fatal("detect401 outside 120s window must be false")
	}
}
