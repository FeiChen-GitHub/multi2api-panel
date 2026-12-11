package custom

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"sync/atomic"
)

// genID 生成内部主键：对 seed 做确定性哈希。
//
// 必须是确定性的：老配置（手写 / 早期版本未持久化 id）每次 Load 都会补 id，
// 随机生成会让"面板列表里的 id"与"注册表 / 密钥冷却状态里的 id"每次都不一致，
// 表现为删除/测试找不到连接。重复 seed 由 Normalize 追加后缀消歧。
func genID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return "c_" + hex.EncodeToString(sum[:8])
}

// modelRef 一条模型在注册表里的定位。
type modelRef struct {
	Provider *Provider
	Model    *ModelConfig
}

// ListedModel 供 /v1/models 与面板使用的扁平条目。
type ListedModel struct {
	Name               string // 调用名（custom:<Name>）
	UpstreamID         string // 上游真实模型名
	ProviderID         string
	ProviderName       string
	Protocol           Protocol
	ContextLength      int64
	MaxOutputTokens    int64
	SupportsToolCall   *bool
	SupportsImages     *bool
	SupportsReasoning  *bool
	CanDisableThinking bool
	Efforts            []string
	DefaultEffort      string
	Tags               []string
}

// Snapshot 不可变注册表视图（构建后只读）。
type Snapshot struct {
	providers []*Provider
	byName    map[string]modelRef
	names     []string
}

// Lookup 按调用名查模型。
func (s *Snapshot) Lookup(name string) (*Provider, *ModelConfig, bool) {
	if s == nil {
		return nil, nil, false
	}
	ref, ok := s.byName[name]
	if !ok {
		return nil, nil, false
	}
	return ref.Provider, ref.Model, true
}

// Providers 返回全部连接（只读，勿修改）。
func (s *Snapshot) Providers() []*Provider {
	if s == nil {
		return nil
	}
	return s.providers
}

// Models 返回全部模型条目（按连接顺序、模型顺序）。
func (s *Snapshot) Models() []ListedModel {
	if s == nil {
		return nil
	}
	out := make([]ListedModel, 0, len(s.byName))
	for _, p := range s.providers {
		if !p.EnabledNow() {
			continue
		}
		for i := range p.Models {
			m := &p.Models[i]
			out = append(out, ListedModel{
				Name:               m.Name,
				UpstreamID:         m.ID,
				ProviderID:         p.ID,
				ProviderName:       p.Name,
				Protocol:           p.Protocol,
				ContextLength:      m.ContextLength,
				MaxOutputTokens:    m.MaxOutputTokens,
				SupportsToolCall:   m.SupportsToolCall,
				SupportsImages:     m.SupportsImages,
				SupportsReasoning:  m.SupportsReasoning,
				CanDisableThinking: m.CanDisableThinking,
				Efforts:            m.Efforts,
				DefaultEffort:      m.DefaultEffort,
				Tags:               m.Tags,
			})
		}
	}
	return out
}

// ModelNames 返回全部调用名（测试/面板用）。
func (s *Snapshot) ModelNames() []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s.names))
	copy(out, s.names)
	return out
}

func buildSnapshot(providers []Provider) *Snapshot {
	s := &Snapshot{
		providers: make([]*Provider, 0, len(providers)),
		byName:    map[string]modelRef{},
		names:     make([]string, 0, len(providers)),
	}
	for i := range providers {
		p := providers[i] // 拷贝；Normalize 已保证字段独立
		s.providers = append(s.providers, &p)
	}
	for _, p := range s.providers {
		if !p.EnabledNow() {
			continue
		}
		for j := range p.Models {
			m := &p.Models[j]
			s.byName[m.Name] = modelRef{Provider: p, Model: m}
			s.names = append(s.names, m.Name)
		}
	}
	sort.Strings(s.names)
	return s
}

// Registry 原子持有当前快照；保存配置后整体替换。
type Registry struct {
	cur atomic.Pointer[Snapshot]
}

// NewRegistry 由配置构建注册表（内部做 Normalize + 校验）。
func NewRegistry(providers []Provider) (*Registry, error) {
	norm, err := Normalize(providers)
	if err != nil {
		return nil, err
	}
	r := &Registry{}
	r.cur.Store(buildSnapshot(norm))
	return r, nil
}

// Replace 热替换（校验失败返回 error，旧快照保持不变）。
func (r *Registry) Replace(providers []Provider) error {
	norm, err := Normalize(providers)
	if err != nil {
		return err
	}
	r.cur.Store(buildSnapshot(norm))
	return nil
}

// Snapshot 返回当前只读视图。
func (r *Registry) Snapshot() *Snapshot {
	if r == nil {
		return nil
	}
	return r.cur.Load()
}
