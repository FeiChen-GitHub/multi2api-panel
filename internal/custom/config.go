// Package custom 承载"自定义模型接入"：任意 OpenAI 兼容上游（Chat Completions
// 或 Responses）的配置、注册表、密钥健康、出站与协议转换。
//
// 设计要点（docs/custom-models-design.md v5）：
//   - 不复用 pool/账号：这里没有签到、积分、realm、AccountKey 的语义；
//     每个"连接"只有 base_url + 密钥 + 协议 + 模型清单。
//   - 对外模型名固定为 custom:<模型名称>；名称全局唯一、由用户填写；
//     模型 ID 是上游真实名，允许重复，出站改写为它。
//   - 上游两种协议：chat（直通）与 responses（双向转换）。
package custom

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Protocol 上游接口形态。
type Protocol string

const (
	ProtocolChat      Protocol = "chat"
	ProtocolResponses Protocol = "responses"
)

// Effort 风格（chat 协议）。
const (
	EffortNone            = "none"
	EffortReasoningEffort = "reasoning_effort"
	EffortThinkingObject  = "thinking_object"
	EffortEnableThinking  = "enable_thinking"
	// EffortReasoning 是 responses 协议唯一可用的"声明档位"风格：reasoning:{effort:…}。
	EffortReasoning = "reasoning"
	// EffortDisableThinking 强制关闭模型思考：注入 chat_template_kwargs.enable_thinking=false。
	// 用于 qwen3.5 这类思考/正文共享预算、思考吃光 max_tokens 导致正文为空的模型。
	EffortDisableThinking = "disable_thinking"
)

// validEfforts 档位值域，与 upstream/effort_catalog.go 的 effortRank 对齐。
var validEfforts = map[string]bool{
	"off": true, "minimal": true, "low": true, "medium": true,
	"high": true, "xhigh": true, "max": true,
}

// KeyConfig 一把密钥。Value 与 ValueEnv 二选一。
type KeyConfig struct {
	ID       string `json:"id"`
	Label    string `json:"label,omitempty"`
	Value    string `json:"value,omitempty"`
	ValueEnv string `json:"value_env,omitempty"`
}

// AuthConfig 鉴权方式。
type AuthConfig struct {
	// Type: bearer（默认，Authorization: Bearer）| header（自定义头）| query（查询参数）| none。
	Type       string      `json:"type,omitempty"`
	Header     string      `json:"header,omitempty"`
	QueryParam string      `json:"query_param,omitempty"`
	Keys       []KeyConfig `json:"keys,omitempty"`
}

// TimeoutConfig 出站超时。Header=首字节（响应头）超时；Idle=流中帧间隔超时。
type TimeoutConfig struct {
	Header string `json:"header,omitempty"`
	Idle   string `json:"idle,omitempty"`
}

// LimitsConfig 并发与速率限制。MaxInFlight 0 = 不限；RPM 0 = 不限（M2 生效）。
type LimitsConfig struct {
	MaxInFlight int `json:"max_in_flight,omitempty"`
	RPM         int `json:"rpm,omitempty"`
}

// RetryConfig 换 key 重试上限（不含首次）。
type RetryConfig struct {
	MaxAttempts int `json:"max_attempts,omitempty"`
}

// PromptConfig 是否向自定义上游注入网关提示词/人格。默认 passthrough。
type PromptConfig struct {
	Mode string `json:"mode,omitempty"`
}

// FeaturesConfig 出站改写开关。
type FeaturesConfig struct {
	// MarkupRepair WB 专属工具标记还原；自定义上游默认关。
	MarkupRepair bool `json:"markup_repair,omitempty"`
	// EffortStyle 见 Effort* 常量。
	EffortStyle string `json:"effort_style,omitempty"`
	// SendStreamOptions chat 协议流式请求是否带 stream_options.include_usage。
	SendStreamOptions *bool `json:"send_stream_options,omitempty"`
	// EmptyGuard 上游返回 200 但响应体为空时是否拦截并报 502。
	// 默认开（空体不是合法响应）；个别上游会先返回 200 再长时间不吐字节，
	// 若不希望网关为了判空而推迟响应头，可显式设为 false。
	EmptyGuard *bool `json:"empty_guard,omitempty"`
}

// DiscoverConfig 模型发现刷新周期（仅展示建议值）。
type DiscoverConfig struct {
	Refresh string `json:"refresh,omitempty"`
}

// ModelConfig 单个模型：Name 是调用名（唯一、路由用），ID 是上游真实名。
type ModelConfig struct {
	Name               string   `json:"name"`
	ID                 string   `json:"id"`
	ContextLength      int64    `json:"context_length,omitempty"`
	MaxOutputTokens    int64    `json:"max_output_tokens,omitempty"`
	SupportsToolCall   *bool    `json:"supports_tool_call,omitempty"`
	SupportsImages     *bool    `json:"supports_images,omitempty"`
	SupportsReasoning  *bool    `json:"supports_reasoning,omitempty"`
	CanDisableThinking bool     `json:"can_disable_thinking,omitempty"`
	Efforts            []string `json:"efforts,omitempty"`
	DefaultEffort      string   `json:"default_effort,omitempty"`
	Tags               []string `json:"tags,omitempty"`
}

// Provider 一个自定义连接。
type Provider struct {
	ID       string   `json:"id"`
	Name     string   `json:"name,omitempty"`
	BaseURL  string   `json:"base_url"`
	Protocol Protocol `json:"protocol,omitempty"`
	Kind     string   `json:"kind,omitempty"`
	// TLSSkipVerify 跳过上游 TLS 证书校验。仅用于自签名证书的内网/测试上游
	// （如 https://172.16.x.x:port）。默认 false；开启后无法验证对方身份，
	// 公网上游请勿开启。
	TLSSkipVerify bool              `json:"tls_skip_verify,omitempty"`
	Auth          AuthConfig        `json:"auth,omitempty"`
	Query         map[string]string `json:"query,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	Proxy         string            `json:"proxy,omitempty"`
	Timeout       TimeoutConfig     `json:"timeout,omitempty"`
	Limits        LimitsConfig      `json:"limits,omitempty"`
	Retry         RetryConfig       `json:"retry,omitempty"`
	Prompt        PromptConfig      `json:"prompt,omitempty"`
	Features      FeaturesConfig    `json:"features,omitempty"`
	Discover      DiscoverConfig    `json:"discover,omitempty"`
	Models        []ModelConfig     `json:"models"`
	Enabled       *bool             `json:"enabled,omitempty"`
}

// EnabledNow 缺省启用。
func (p *Provider) EnabledNow() bool { return p.Enabled == nil || *p.Enabled }

// IsLocal 按 host 判断是否本地连接（回环/私网/容器 host 别名）。
func (p *Provider) IsLocal() bool {
	u, err := url.Parse(p.BaseURL)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	switch strings.ToLower(host) {
	case "localhost", "host.docker.internal", "gateway.docker.internal":
		return true
	}
	if strings.HasSuffix(strings.ToLower(host), ".local") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	return false
}

// HeaderTimeout / IdleTimeout 解析后的值（Normalize 已填默认）。
func (t TimeoutConfig) HeaderDuration() time.Duration { return parseDur(t.Header, 0) }
func (t TimeoutConfig) IdleDuration() time.Duration   { return parseDur(t.Idle, 0) }

func parseDur(s string, def time.Duration) time.Duration {
	s = strings.TrimSpace(s)
	if s == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return def
	}
	return d
}

var nameRe = regexp.MustCompile(`^[^\s\x00-\x1f]{1,96}$`)

// Normalize 补齐默认值并做校验，返回深拷贝（不修改入参）。
//
// 规则汇总（启动与面板保存同一套）：
//   - base_url：http/https、无 query/fragment、去尾斜杠与误粘的 /chat/completions、
//     /responses；允许内网（本地模型是核心场景）。
//   - protocol：chat（默认）/ responses。
//   - kind：host 回环/私网 → local，否则 cloud；timeout/limits 按 kind 预填。
//   - auth：无 key → none；有 key → bearer（可显式 header/query）。
//   - 模型：name 全局唯一（缺省用 id 补），id 非空；efforts 合法且 default 命中。
//   - responses 协议只接受 none / reasoning 两种 effort 风格。
func Normalize(in []Provider) ([]Provider, error) {
	out := make([]Provider, 0, len(in))
	seenID := map[string]bool{}
	seenName := map[string]string{} // 模型名称 → 连接名
	for i := range in {
		p := in[i] // 值拷贝；下面凡是 map/slice 都重建
		p.Auth.Keys = append([]KeyConfig(nil), p.Auth.Keys...)
		if err := normalizeBaseURL(&p); err != nil {
			return nil, fmt.Errorf("custom_providers[%d]: %w", i+1, err)
		}
		if p.Name == "" {
			p.Name = urlHost(p.BaseURL)
		}
		if p.ID == "" {
			// 确定性 ID：老配置没写 id 时也保持稳定（否则每次 Load 都变，
			// 面板列表 / 冷却状态 / 删除接口会对不上）。
			base := genID(p.BaseURL + "|" + p.Name)
			id := base
			for n := 2; seenID[id]; n++ {
				id = fmt.Sprintf("%s-%d", base, n)
			}
			p.ID = id
		}
		if seenID[p.ID] {
			return nil, fmt.Errorf("custom_providers: 连接 ID %q 重复", p.ID)
		}
		seenID[p.ID] = true
		if p.Protocol == "" {
			p.Protocol = ProtocolChat
		}
		switch p.Protocol {
		case ProtocolChat, ProtocolResponses:
		default:
			return nil, fmt.Errorf("custom_providers[%s]: protocol 只支持 chat / responses，收到 %q", p.ID, p.Protocol)
		}
		if p.Kind == "" {
			if p.IsLocal() {
				p.Kind = "local"
			} else {
				p.Kind = "cloud"
			}
		}
		switch p.Kind {
		case "local", "cloud":
		default:
			return nil, fmt.Errorf("custom_providers[%s]: kind 只支持 local / cloud，收到 %q", p.ID, p.Kind)
		}
		fillTimeouts(&p)
		fillAuth(&p)
		if err := normalizeAuth(&p); err != nil {
			return nil, fmt.Errorf("custom_providers[%s]: %w", p.ID, err)
		}
		if err := normalizeFeatures(&p); err != nil {
			return nil, fmt.Errorf("custom_providers[%s]: %w", p.ID, err)
		}
		if len(p.Models) == 0 {
			return nil, fmt.Errorf("custom_providers[%s]: 至少需要一个模型", p.ID)
		}
		models := make([]ModelConfig, 0, len(p.Models))
		for j := range p.Models {
			m := p.Models[j]
			m.Name = strings.TrimSpace(m.Name)
			m.ID = strings.TrimSpace(m.ID)
			if m.Name == "" {
				m.Name = m.ID
			}
			if m.ID == "" {
				return nil, fmt.Errorf("custom_providers[%s]: 模型 #%d 的 ID 为空", p.ID, j+1)
			}
			if !nameRe.MatchString(m.Name) {
				return nil, fmt.Errorf("custom_providers[%s]: 模型名称 %q 非法（1~96 字符、不能含空白/控制字符）", p.ID, m.Name)
			}
			if strings.HasPrefix(m.Name, "cn:") || strings.HasPrefix(m.Name, "global:") {
				return nil, fmt.Errorf("custom_providers[%s]: 模型名称 %q 不能以 cn: / global: 开头（会被当成 realm 段）", p.ID, m.Name)
			}
			if owner, ok := seenName[m.Name]; ok {
				return nil, fmt.Errorf("模型名称 %q 已被连接「%s」使用，请修改", m.Name, owner)
			}
			seenName[m.Name] = p.Name
			if err := normalizeModel(&m); err != nil {
				return nil, fmt.Errorf("custom_providers[%s]: 模型 %q: %w", p.ID, m.Name, err)
			}
			models = append(models, m)
		}
		p.Models = models
		p.Query = copyMap(p.Query)
		p.Headers = copyMap(p.Headers)
		out = append(out, p)
	}
	return out, nil
}

func normalizeBaseURL(p *Provider) error {
	raw := strings.TrimSpace(p.BaseURL)
	if raw == "" {
		return fmt.Errorf("base_url 为空")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("base_url 解析失败: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("base_url 必须是 http/https")
	}
	if u.Host == "" {
		return fmt.Errorf("base_url 缺少 host")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("base_url 不能带 query/fragment")
	}
	path := strings.TrimSuffix(u.Path, "/")
	for _, suffix := range []string{"/chat/completions", "/responses", "/models"} {
		if strings.HasSuffix(path, suffix) {
			path = strings.TrimSuffix(path, suffix)
			break
		}
	}
	u.Path = strings.TrimSuffix(path, "/")
	p.BaseURL = u.String()
	return nil
}

func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "custom"
	}
	return u.Host
}

func fillTimeouts(p *Provider) {
	local := p.Kind == "local"
	if strings.TrimSpace(p.Timeout.Header) == "" {
		if local {
			p.Timeout.Header = "300s"
		} else {
			p.Timeout.Header = "120s"
		}
	}
	if strings.TrimSpace(p.Timeout.Idle) == "" {
		if local {
			p.Timeout.Idle = "300s"
		} else {
			p.Timeout.Idle = "180s"
		}
	}
	if p.Limits.MaxInFlight <= 0 {
		if local {
			p.Limits.MaxInFlight = 2
		} else {
			p.Limits.MaxInFlight = 4
		}
	}
	if p.Limits.MaxInFlight > 64 {
		p.Limits.MaxInFlight = 64
	}
	if p.Retry.MaxAttempts <= 0 {
		p.Retry.MaxAttempts = 2
	}
	if p.Retry.MaxAttempts > 5 {
		p.Retry.MaxAttempts = 5
	}
}

func fillAuth(p *Provider) {
	if p.Auth.Type == "" {
		if len(p.Auth.Keys) > 0 {
			p.Auth.Type = "bearer"
		} else {
			p.Auth.Type = "none"
		}
	}
	if p.Auth.Type == "none" {
		p.Auth.Keys = nil
		return
	}
	if p.Auth.Header == "" {
		p.Auth.Header = "Authorization"
	}
	if p.Auth.QueryParam == "" {
		p.Auth.QueryParam = "api_key"
	}
}

func normalizeAuth(p *Provider) error {
	switch p.Auth.Type {
	case "none":
		return nil
	case "bearer", "header", "query":
	default:
		return fmt.Errorf("auth.type 只支持 bearer / header / query / none，收到 %q", p.Auth.Type)
	}
	if len(p.Auth.Keys) == 0 {
		return fmt.Errorf("auth.type=%s 但没有密钥", p.Auth.Type)
	}
	for i := range p.Auth.Keys {
		if p.Auth.Keys[i].ID == "" {
			p.Auth.Keys[i].ID = "k" + strconv.Itoa(i+1)
		}
		if p.Auth.Keys[i].Value == "" && p.Auth.Keys[i].ValueEnv == "" {
			return fmt.Errorf("密钥 #%d（%s）既没有 value 也没有 value_env", i+1, p.Auth.Keys[i].ID)
		}
	}
	return nil
}

func normalizeFeatures(p *Provider) error {
	style := strings.TrimSpace(p.Features.EffortStyle)
	if style == "" {
		style = EffortNone
	}
	if p.Protocol == ProtocolResponses {
		switch style {
		case EffortNone, EffortReasoning, EffortDisableThinking:
		default:
			return fmt.Errorf("responses 协议的 effort_style 只支持 none / reasoning / disable_thinking（收到 %q）", style)
		}
	} else {
		switch style {
		case EffortNone, EffortReasoningEffort, EffortThinkingObject, EffortEnableThinking, EffortDisableThinking:
		default:
			return fmt.Errorf("未知 effort_style %q", style)
		}
	}
	p.Features.EffortStyle = style
	return nil
}

func normalizeModel(m *ModelConfig) error {
	m.Efforts = dedupeEfforts(m.Efforts)
	for _, e := range m.Efforts {
		if !validEfforts[e] {
			return fmt.Errorf("不支持的档位 %q", e)
		}
	}
	m.DefaultEffort = strings.ToLower(strings.TrimSpace(m.DefaultEffort))
	if m.DefaultEffort != "" && !contains(m.Efforts, m.DefaultEffort) {
		return fmt.Errorf("default_effort=%q 不在 efforts 集合内", m.DefaultEffort)
	}
	if m.ContextLength < 0 || m.MaxOutputTokens < 0 {
		return fmt.Errorf("context_length / max_output_tokens 不能为负")
	}
	if m.DefaultEffort == "" && len(m.Efforts) > 0 {
		// 未指定默认档：不宣称默认（与 /v1/models 的 omitempty 口径一致）。
		m.DefaultEffort = ""
	}
	return nil
}

func dedupeEfforts(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, e := range in {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" || seen[e] {
			continue
		}
		seen[e] = true
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return effortRank(out[i]) < effortRank(out[j]) })
	return out
}

func effortRank(e string) int {
	switch e {
	case "off":
		return 0
	case "minimal":
		return 1
	case "low":
		return 2
	case "medium":
		return 3
	case "high":
		return 4
	case "xhigh":
		return 5
	case "max":
		return 6
	}
	return 9
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func copyMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// KeyValue 返回密钥明文（value 优先，其次读 value_env）。
func (k *KeyConfig) KeyValue() (string, error) {
	if strings.TrimSpace(k.Value) != "" {
		return k.Value, nil
	}
	if k.ValueEnv != "" {
		v := os.Getenv(k.ValueEnv)
		if strings.TrimSpace(v) == "" {
			return "", fmt.Errorf("环境变量 %s 为空", k.ValueEnv)
		}
		return v, nil
	}
	return "", fmt.Errorf("密钥 %s 没有可用值", k.ID)
}
