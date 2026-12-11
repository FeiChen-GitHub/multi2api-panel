package custom

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash/fnv"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// KeyState 单把密钥的运行态（冷却 / 连败 / 最近结果）。
type KeyState struct {
	FP            string    `json:"fp,omitempty"`
	CooldownUntil time.Time `json:"cooldown_until,omitempty"`
	FailStreak    int       `json:"fail_streak,omitempty"`
	LastOK        time.Time `json:"last_ok,omitempty"`
	LastErr       string    `json:"last_err,omitempty"`
}

// Cooldown 报告是否仍在冷却。
func (k *KeyState) Cooling(now time.Time) bool {
	return k != nil && k.CooldownUntil.After(now)
}

// TestResult 最近一次连接测试。
type TestResult struct {
	At        time.Time `json:"at"`
	OK        bool      `json:"ok"`
	LatencyMS int64     `json:"latency_ms,omitempty"`
	Sample    string    `json:"sample,omitempty"`
	Err       string    `json:"err,omitempty"`
	KeyID     string    `json:"key_id,omitempty"`
}

// Discovered 最近一次上游模型发现结果（仅展示/勾选，不自动启用）。
type Discovered struct {
	At     time.Time `json:"at"`
	Models []string  `json:"models"`
}

type providerState struct {
	Keys       map[string]*KeyState `json:"keys,omitempty"`
	LastTest   *TestResult          `json:"last_test,omitempty"`
	Discovered *Discovered          `json:"discovered,omitempty"`
}

type stateFile struct {
	Version   int                       `json:"version"`
	Providers map[string]*providerState `json:"providers"`
}

// RuntimeState 自定义连接的运行态：密钥冷却、测试结果、发现缓存。
// 独立于 state.json（账号池），文件可随时删除重建。
type RuntimeState struct {
	mu        sync.Mutex
	path      string
	providers map[string]*providerState
	lastSave  time.Time
}

// NewRuntimeStatePath 与 state.json 同目录的 custom_state.json。
func NewRuntimeStatePath(stateFile string) string {
	if stateFile == "" {
		return ""
	}
	dir := filepath.Dir(stateFile)
	return filepath.Join(dir, "custom_state.json")
}

// NewRuntimeState 加载（文件缺失/损坏 → 空状态，不阻塞启动）。
func NewRuntimeState(path string) *RuntimeState {
	st := &RuntimeState{path: path, providers: map[string]*providerState{}}
	if path == "" {
		return st
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return st
	}
	var f stateFile
	if err := json.Unmarshal(raw, &f); err != nil {
		log.Printf("WARN: [custom] %s 损坏（忽略，按键健康重建）: %v", path, err)
		return st
	}
	if f.Providers != nil {
		st.providers = f.Providers
	}
	return st
}

// saveLocked 原子落盘；失败只记 WARN（内存状态仍生效）。
func (s *RuntimeState) saveLocked() {
	s.lastSave = time.Now()
	if s.path == "" {
		return
	}
	raw, err := json.MarshalIndent(stateFile{Version: 1, Providers: s.providers}, "", "  ")
	if err != nil {
		return
	}
	if dir := filepath.Dir(s.path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		log.Printf("WARN: [custom] 运行态落盘失败: %v", err)
		return
	}
	if err := os.Rename(tmp, s.path); err != nil {
		log.Printf("WARN: [custom] 运行态改名失败: %v", err)
	}
}

// saveThrottledLocked 成功路径的落盘节流：LastOK 每次请求都会变，但没必要逐请求写盘。
// 失败/测试/发现等关键变更仍即时落盘。
func (s *RuntimeState) saveThrottledLocked(now time.Time) {
	if now.Sub(s.lastSave) < 10*time.Second {
		return
	}
	s.saveLocked()
}

func (s *RuntimeState) providerLocked(id string) *providerState {
	ps := s.providers[id]
	if ps == nil {
		ps = &providerState{Keys: map[string]*KeyState{}}
		s.providers[id] = ps
	}
	if ps.Keys == nil {
		ps.Keys = map[string]*KeyState{}
	}
	return ps
}

// keyFP 密钥指纹：值变化（换 key）时自动清空冷却。
func keyFP(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

// PickKey 选一把可用密钥。sessionKey 非空时按哈希做亲和（同一会话尽量同 key）。
// 返回 nil 表示该连接没有可用密钥（未配置 / 环境变量为空 / 全部冷却中）。
func (s *RuntimeState) PickKey(p *Provider, sessionKey string, now time.Time) *KeyConfig {
	return s.PickKeyExcept(p, sessionKey, nil, now)
}

// PickKeyExcept 同 PickKey，但跳过 tried 里已失败的密钥（换 key 重试用）。
func (s *RuntimeState) PickKeyExcept(p *Provider, sessionKey string, tried map[string]bool, now time.Time) *KeyConfig {
	if p == nil || len(p.Auth.Keys) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.providerLocked(p.ID)
	type cand struct {
		key *KeyConfig
		st  *KeyState
	}
	cands := make([]cand, 0, len(p.Auth.Keys))
	for i := range p.Auth.Keys {
		k := &p.Auth.Keys[i]
		if tried != nil && tried[k.ID] {
			continue
		}
		val, err := k.KeyValue()
		if err != nil {
			log.Printf("WARN: [custom] %s 密钥 %s 不可用: %v", p.Name, k.ID, err)
			continue
		}
		ks := ps.Keys[k.ID]
		if ks == nil {
			ks = &KeyState{}
			ps.Keys[k.ID] = ks
		}
		fp := keyFP(val)
		if ks.FP != fp {
			// 换了 key：旧冷却/连败属于旧凭证，清零。
			ks.FP = fp
			ks.CooldownUntil = time.Time{}
			ks.FailStreak = 0
		}
		cands = append(cands, cand{key: k, st: ks})
	}
	if len(cands) == 0 {
		return nil
	}

	// 会话亲和：先按哈希挑一个起点，再线性扫描可用项。
	start := 0
	if sessionKey != "" {
		h := fnv.New32a()
		_, _ = h.Write([]byte(sessionKey))
		start = int(h.Sum32() % uint32(len(cands)))
	}
	var best *KeyConfig
	var bestUntil time.Time
	for i := 0; i < len(cands); i++ {
		c := cands[(start+i)%len(cands)]
		if !c.st.Cooling(now) {
			return c.key
		}
		if best == nil || c.st.CooldownUntil.Before(bestUntil) {
			best, bestUntil = c.key, c.st.CooldownUntil
		}
	}
	// 全部冷却：取最早解锁的（尽力而为，不阻塞请求）。
	return best
}

// MarkSuccess 记录一次成功。
func (s *RuntimeState) MarkSuccess(providerID, keyID string, now time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.providerLocked(providerID)
	ks := ps.Keys[keyID]
	if ks == nil {
		ks = &KeyState{}
		ps.Keys[keyID] = ks
	}
	ks.LastOK = now
	ks.LastErr = ""
	ks.FailStreak = 0
	ks.CooldownUntil = time.Time{}
	s.saveThrottledLocked(now)
}

// MarkFailure 记录一次失败并按 cooldown 冷却该 key（<=0 用 30s 兜底）。
func (s *RuntimeState) MarkFailure(providerID, keyID string, cooldown time.Duration, msg string, now time.Time) {
	if s == nil {
		return
	}
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.providerLocked(providerID)
	ks := ps.Keys[keyID]
	if ks == nil {
		ks = &KeyState{}
		ps.Keys[keyID] = ks
	}
	ks.FailStreak++
	ks.LastErr = truncate(msg, 160)
	until := now.Add(cooldown)
	if until.After(ks.CooldownUntil) {
		ks.CooldownUntil = until
	}
	s.saveLocked()
}

// ClearCooldown 手动编辑密钥后清除冷却（面板保存时按 ID 调用）。
func (s *RuntimeState) ClearCooldown(providerID, keyID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.providerLocked(providerID)
	if ks := ps.Keys[keyID]; ks != nil {
		ks.CooldownUntil = time.Time{}
		ks.FailStreak = 0
	}
	s.saveLocked()
}

// SetTestResult 记录最近一次连接测试。
func (s *RuntimeState) SetTestResult(providerID string, r *TestResult) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.providerLocked(providerID)
	ps.LastTest = r
	s.saveLocked()
}

// SetDiscovered 记录最近一次模型发现。
func (s *RuntimeState) SetDiscovered(providerID string, models []string, now time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.providerLocked(providerID)
	ps.Discovered = &Discovered{At: now, Models: append([]string(nil), models...)}
	s.saveLocked()
}

// ProviderStatus 面板展示用的运行态快照（拷贝，调用方随意持有）。
type ProviderStatus struct {
	Keys       map[string]KeyState
	LastTest   *TestResult
	Discovered *Discovered
}

// Status 返回某连接的运行态拷贝。
func (s *RuntimeState) Status(providerID string) ProviderStatus {
	out := ProviderStatus{Keys: map[string]KeyState{}}
	if s == nil {
		return out
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.providers[providerID]
	if ps == nil {
		return out
	}
	for id, ks := range ps.Keys {
		if ks != nil {
			out.Keys[id] = *ks
		}
	}
	if ps.LastTest != nil {
		t := *ps.LastTest
		out.LastTest = &t
	}
	if ps.Discovered != nil {
		d := *ps.Discovered
		out.Discovered = &d
	}
	return out
}

// DropProvider 删除连接时清掉运行态。
func (s *RuntimeState) DropProvider(providerID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.providers, providerID)
	s.saveLocked()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
