// Package server 暴露 OpenAI 兼容 HTTP 接口，内部驱动 pool 挑号 + upstream 转发。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"

	"sync"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/custom"
	"github.com/linguo2625469/workbuddy2api-panel/internal/httpauth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/livecfg"
	"github.com/linguo2625469/workbuddy2api-panel/internal/logfmt"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/prompt"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
	"github.com/linguo2625469/workbuddy2api-panel/internal/session"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
	"github.com/linguo2625469/workbuddy2api-panel/internal/usage"
)

// Config handler 依赖。
type Config struct {
	Pool     *pool.Pool
	Upstream *upstream.Client
	// Dispatcher 多 provider 分发器（可选）。nil 时 clientFor 退化为 WorkBuddy
	// 客户端，测试与裸用场景行为不变。
	Dispatcher *upstream.Dispatcher
	// TraeWorkDisabled 关闭 Trae 的 Work 通道（config providers.trae.work_enabled=false）：
	// Work 专属模型请求直接 503，SOLO 撞权益不足时也不降级到 Work。
	TraeWorkDisabled bool
	APIKey           string // 空 = 不鉴权（静态值；与 Live 同时给出时 Live 优先）
	MaxRotate        int    // 单请求最多换号次数，默认 3
	// Session 会话粘性路由器（可选；nil = 关闭粘性，纯 Pick 轮换）。
	Session *session.Router
	// UserMessages 进程内缓存"每个粘性会话最后一条 user 消息"（不落盘、有界）；
	// nil = 关闭（粘性 tab 的「最后问题」列显示 —）。
	UserMessages *session.UserMessageCache
	// StickyCount 返回当前粘性会话绑定数（供 /status）；nil 时报告 0。
	StickyCount func() int
	// RedisMode 观测字段（"upstash" / "noop"），供 /status 透出。
	RedisMode    string
	SoftCooldown time.Duration // 429/限流文案软冷却基数，默认 600s（连续触发指数退避，封顶 soft_rate_max）
	RefreshSkew  time.Duration // token 提前刷新窗口，默认 10m

	// Panel 管理面板 handler（可选；nil = 不挂载）。挂载在 /panel/ 前缀下，
	// 面板自带 Bearer 鉴权（同一 api_key）与内嵌静态资源，主路由只做转发。
	Panel http.Handler

	// Live 运行期可变配置（面板在线改 api_key / soft_rate / 脱敏开关时立即生效）。
	// nil 时回退静态字段（测试与裸用场景）。
	Live *livecfg.Holder

	// PromptMode "custom"（网关用自有提示词替换 system）/ "passthrough"（透传）。
	PromptMode string
	// PromptText custom 模式下注入的系统提示词文本（来自 config.PromptText）。
	PromptText string
	// PersonaText 人格提示词文本（haio 分支；空 = 人格层关闭）。
	//
	// PersonaReplace 人格层注入方式（haio 分支）：true=覆盖 / false=追加。
	//   - true ：人格替换掉客户端所有 system/developer（prompt.Rewrite）
	//   - false：保留客户端 system，人格插在其后（prompt.Append）
	//
	// 人格层与工程提示词层完全解耦：人格开启时 PersonaText 接管注入内容，
	// 注入方式由 PersonaReplace 决定，**不再看 PromptMode**。PromptMode 继续
	// 只管工程提示词（人格关闭时的行为逐字不变）。
	// 配置键是 prompt.persona_mode（replace / append），归一后经
	// config.PersonaReplace 传入。
	PersonaText string
	// PersonaReplace 见 PersonaText 说明；人格层关闭时无意义。
	PersonaReplace bool
	// PersonaLatch 人格门锁，nil = 无门锁。
	//
	// 命中时直接短路返回激活页正文，不打上游、不消耗额度。判定在请求体解析后
	// 立刻做（早于选号），所以命中请求连账号都不占。
	PersonaLatch *prompt.Latch

	// GlobalEnabled global realm 路由开关（config global.enabled，缺省 true）。
	// handler 侧第三道闸（与 main 注入 auth 开关、upstream.GlobalEnabled 呼应）：
	// false（显式逃生门）时即便 auth realm=global 也不提供 global: 模型名
	// （modelList 不列 global 名单）。
	GlobalEnabled bool

	// ModelsHidden 模型黑名单原始条目（config models.hidden；Live 为 nil 的
	// 裸用/测试路径经 loadLive() 归一化后使用）。
	ModelsHidden []string

	// Usage 逐请求用量记录器（可选；nil = 不记录）。
	// 在 recordAttempt 这一唯一汇聚点调用，因此流式/非流式、成功/失败都会计入，
	// 且与 pool 的每账号累计器同源，两条口径不会漂移。
	Usage *usage.Recorder

	// RequestLog 请求指标与脱敏 JSONL 归档（可选；nil = 不记录）。
	RequestLog *reqlog.Recorder

	// Custom 自定义模型连接注册表（可选；nil = 只服务 wb/trae）。
	Custom *custom.Registry
	// CustomState 自定义连接的运行态（密钥冷却 / 测试 / 发现缓存）。
	CustomState *custom.RuntimeState
	// CustomClient 自定义上游出站客户端。
	CustomClient *custom.Client

	// RecordClientInfo 是否在请求日志里记录调用来源（客户端 IP / User-Agent）。
	// 来自 logging.request_client_info（缺省 true）；关闭时 reqlog 事件的来源字段
	// 保持为空，归档与面板都不出现来源信息。
	RecordClientInfo bool
}

// loadLive 返回当前运行期快照；Live 为 nil 时用静态字段合成。
func (h *Handler) loadLive() livecfg.Snapshot {
	if h.cfg.Live != nil {
		return h.cfg.Live.Load()
	}
	return livecfg.Snapshot{
		APIKey:           h.cfg.APIKey,
		SoftCooldown:     h.cfg.SoftCooldown,
		RecordClientInfo: h.cfg.RecordClientInfo,
		HiddenModels:     livecfg.NormalizeHiddenModels(h.cfg.ModelsHidden),
	}
}

// softCooldown 返回当前生效的软冷却基数（热改优先，<=0 回退默认）。
func (h *Handler) softCooldown() time.Duration {
	if d := h.loadLive().SoftCooldown; d > 0 {
		return d
	}
	if h.cfg.SoftCooldown > 0 {
		return h.cfg.SoftCooldown
	}
	return 600 * time.Second
}

// notFoundCooldown 上游 404 的固定短冷却时长。
// 与 SoftCooldown 分流的原因：404 是上游**偶发**路径缺失，不是"本账号在限流"，
// 若共用 soft_rate（600s 起 + 指数升级），一次偶发 404 会把好账号罚 10 分钟并逐次加倍。
// 故固定 60s 防雪崩即可，不随 soft_rate 配置、也不参与软退避指数。
const notFoundCooldown = 60 * time.Second

// ServiceName 网关身份标识。经 /healthz 响应体 service 字段与 X-Service 头同时透出：
// 宿主（如 workbuddy-switch 托管网关子进程）探测同端口的旧服务/其他服务时，对方即使
// 返回 2xx 也不带本标识，宿主据此可识别"假成功"。
const ServiceName = "workbuddy2api"

// Handler 主路由。
type Handler struct {
	cfg     Config
	mux     *http.ServeMux
	degrade degradeGate
	// wafIP WAF IP 级拦截状态机（fail-fast，wafip.go）：短窗多号 WAF 403 →
	// 激活期轮转遇 WAF 403 直接终止（不放大请求量）。进程内状态、重启清零。
	wafIP wafIPGate
}

// NewHandler 构建 handler。
// clientFor 返回处理该 provider 的上游客户端。语义（避免误路由）：
//   - 注入了 Dispatcher：直接按 provider 取；返回 nil 表示该 provider 未接入/未启用，
//     调用方必须显式报错，**绝不回落到 WorkBuddy**（否则 Trae 请求会被发给 wb 上游）。
//   - 未注入 Dispatcher（测试/裸用）：只有 WorkBuddy 可用，Trae 返回 nil。
func (h *Handler) clientFor(provider auth.Provider) upstream.ChatClient {
	if h.cfg.Dispatcher != nil {
		return h.cfg.Dispatcher.For(provider)
	}
	if provider == auth.ProviderTrae {
		return nil
	}
	return upstream.NewWBClient(h.cfg.Upstream)
}

// toPoolChannel 把 upstream.Channel 转成 pool.Channel（DESIGN §6.6）。
// 两个包同形但独立定义（pool 不能被 upstream 反向依赖，否则成环），这里做显式
// 转换而不是靠字符串零值巧合——只认 ChannelWork，其余（含零值）一律按 SOLO，
// 保证 wb 与既有调用点行为不变。
func toPoolChannel(ch upstream.Channel) pool.Channel {
	if ch == upstream.ChannelWork {
		return pool.ChannelWork
	}
	return pool.ChannelSOLO
}

func NewHandler(cfg Config) *Handler {
	if cfg.MaxRotate <= 0 {
		cfg.MaxRotate = 3
	}
	if cfg.SoftCooldown <= 0 {
		cfg.SoftCooldown = 600 * time.Second // 软限流基数（连续触发按指数退避放大）
	}
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = 10 * time.Minute
	}
	if cfg.PromptMode == "" {
		cfg.PromptMode = "custom" // 缺省 custom：网关自有提示词
	}
	h := &Handler{cfg: cfg, mux: http.NewServeMux()}
	h.mux.HandleFunc("POST /v1/chat/completions", h.withAuth(h.chatCompletions))
	h.mux.HandleFunc("POST /v1/responses", h.withAuth(h.responsesCompletions))
	// 联网搜索（Anthropic Messages 兼容形态，见 messages.go）。路径刻意不占用
	// /v1/messages——那是 Anthropic 模型对话的标准路径，留给未来的 chat 转发。
	h.mux.HandleFunc("POST /v1/search/messages", h.withAuth(h.messages))
	h.mux.HandleFunc("GET /v1/models", h.withAuth(h.models))
	h.mux.HandleFunc("GET /status", h.withAuth(h.status))
	h.mux.HandleFunc("GET /healthz", h.healthz)
	if cfg.Panel != nil {
		h.mux.Handle("/panel/", cfg.Panel) // /panel → /panel/ 由 ServeMux 自动重定向
		// Trae 网页登录回调落点（DESIGN §16 缺口 2）：回调 URL 是固定端口下的
		// /authorize（浏览器 302 跳转，带不上 Bearer），必须免鉴权挂在根 mux。
		// 面板未启用 Trae 登录能力时不注册（保持旧行为：未匹配路由 404）。
		if pa, ok := cfg.Panel.(interface {
			TraeAuthorizeHandler() http.HandlerFunc
		}); ok {
			h.mux.HandleFunc("GET /authorize", pa.TraeAuthorizeHandler())
		}
	}
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 计费/统计口径：haiou 侧的 /v1/responses 与 main 侧的搜索端点都要进请求日志。
	// tracedRequest 覆盖 chat / responses / search 三类入口，搜索行额外标注产品名
	// （它不是模型调用，面板「模型」列空着无法区分这类流量）。
	if h.cfg.RequestLog != nil && h.tracedRequest(r) {
		trace := &requestTrace{id: reqlog.NewRequestID(), start: time.Now(), path: r.URL.Path}
		if isSearchPath(r.URL.Path) {
			trace.model = searchToolLabel
		}
		if h.loadLive().RecordClientInfo {
			trace.captureClientInfo(r)
		}
		r = r.WithContext(context.WithValue(r.Context(), requestTraceKey{}, trace))
		obs := &responseObserver{ResponseWriter: w}
		w.Header().Set("X-Request-Id", trace.id)
		h.cfg.RequestLog.Begin()
		defer func() {
			status := obs.status
			if status == 0 {
				status = http.StatusOK
			}
			h.cfg.RequestLog.Record(trace.event(status))
		}()
		h.mux.ServeHTTP(obs, r)
		return
	}
	h.mux.ServeHTTP(w, r)
}

// tracedRequest 判断该请求是否需要请求日志记账（指标 + JSONL 归档）。
//
// 搜索与 chat 共用同一份账本：搜索同样消耗账号额度、同样会因上游/账号问题失败，
// 不记账等于在面板「请求记录」里完全看不见搜索流量（此前正是如此——只挂
// /v1/chat/completions 一个硬编码路径）。
func (h *Handler) tracedRequest(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	return r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/responses" || isSearchPath(r.URL.Path)
}

// isSearchPath 判断是否为搜索端点。
func isSearchPath(path string) bool {
	return path == "/v1/search/messages"
}

func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !httpauth.VerifyBearer(r, h.loadLive().APIKey) {
			writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
			return
		}
		next(w, r)
	}
}

func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	total, healthy, _, _, _ := h.cfg.Pool.CountsDetailed()
	// 用 ServableNow 判定：healthy>0 但全占满在途时 chat 会 503，探活必须同口径，
	// 否则负载均衡器会把流量持续打进无法受理的实例。
	status := http.StatusOK
	if !h.cfg.Pool.ServableNow() {
		status = http.StatusServiceUnavailable
	}
	// realm_servable 域可服务维度：不改判活语义（存在性探活保持不变），
	// 只新增 CN/global 各自可达性供双域部署运维观察（任一域不可用单独告警）。
	realmServable := map[string]bool{
		"cn":     h.cfg.Pool.ServableForRealm("cn"),
		"global": h.cfg.Pool.ServableForRealm("global"),
	}
	// 恒无鉴权（负载均衡/编排探活只需 2xx/503 语义），身份靠 service 字段 + X-Service 头双保险。
	w.Header().Set("X-Service", ServiceName)
	writeJSON(w, status, map[string]any{
		"healthy":        healthy,
		"total":          total,
		"service":        ServiceName,
		"realm_servable": realmServable,
	})
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	total, healthy, cooling, disabled, inFlightFull := h.cfg.Pool.CountsDetailed()
	sticky := 0
	if h.cfg.StickyCount != nil {
		sticky = h.cfg.StickyCount()
	}
	redisMode := h.cfg.RedisMode
	if redisMode == "" {
		redisMode = "noop"
	}
	// cost_explore 探索台账（issue #136 §5 可观测性）：累计探索事件数 + 各
	// (域, 模型) 的最近探索时刻（键 "realm|model"）。与 accounts[].model_costs
	// 行对照即可读出「探索→毕业」全链路（单一事实来源，不做双表示）。零回归只增键。
	exploreEvents, exploreLast := h.cfg.Pool.CostExploreStatus()
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts":       h.cfg.Pool.List(),
		"total":          total,
		"healthy":        healthy,
		"cooling":        cooling,
		"disabled":       disabled,
		"in_flight_full": inFlightFull,
		// realm_totals 按域分组的计数汇总（双 realm 并存时运维一眼看到各域可用性）：
		// 只新增字段，既有 total/healthy/cooling/disabled/in_flight_full 汇总键不变（零回归）。
		"realm_totals": map[string]map[string]int{
			"cn":     countsMapFrom(h.cfg.Pool.CountsDetailedForRealm("cn")),
			"global": countsMapFrom(h.cfg.Pool.CountsDetailedForRealm("global")),
		},
		"sticky_sessions": sticky,
		"redis_mode":      redisMode,
		// model_locks 当前有未过期模型级限流的 (域, 模型) 全清单：账号池视图回答
		// 「哪些号不能用」，本键回答「哪些模型不能用、锁了几个号、还要锁多久」。
		// 与 ModelBlocked（请求失败时的单模型判定）互补；无锁时为 null。零回归只增键。
		"model_locks": h.cfg.Pool.ModelLockView(),
		// credit_floor 生效的积分保底值（0 = 关闭）。与 accounts[].credits +
		// model_costs 对照即可判定「某号为何对某模型不出票」。零值也显式写出
		// （运维口径：缺失会让人误以为没记录）。
		"credit_floor": h.cfg.Pool.CreditFloor(),
		// cost_explore 事件与 per-model 时间戳（时间值由 encoding/json 写 RFC3339）。
		"cost_explore": map[string]any{
			"events_total": exploreEvents,
			"per_model":    exploreLast,
		},
	})
}

// countsMapFrom 把 CountsDetailed 五元组打包成 /status 的域分组建模。
func countsMapFrom(total, healthy, cooling, disabled, inFlightFull int) map[string]int {
	return map[string]int{
		"total":          total,
		"healthy":        healthy,
		"cooling":        cooling,
		"disabled":       disabled,
		"in_flight_full": inFlightFull,
	}
}

// dynamicModelsCache 动态模型缓存。
var dynamicModelsCache struct {
	sync.RWMutex
	ids      []upstream.ModelInfo
	fetched  time.Time // 最近一次成功拉取时间
	lastFail time.Time // 最近一次拉取失败时间（负缓存）
}

const (
	// dynamicModelsTTL 模型目录缓存时长。曾是 1h；缩到 10min 对齐「面板实时、
	// API 缓存」的漂移痛点（PR #38 报告）：目录新增模型时面板立即可见，公开
	// /v1/models 最多滞后一个 TTL。再短就不值得——每次失效都是 2 次上游探测。
	dynamicModelsTTL        = 10 * time.Minute
	modelsFetchFailCooldown = 5 * time.Minute
)

// models 返回模型列表：纯动态（缓存 10min），失败/无号返回空列表（无静态兜底——
// 拉不出目录即意味着上游不可用，假名单只会让客户端选到 11102 的模型）。
func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   h.modelList(),
	})
}

// fmtCreditsPrefix 从上游 credits 原文提取倍率并格式化为 "[x0.05 credit]"。
// 上游格式不统一："x0.05 credits" / "x0.29" / "x0.00 credits" 等，
// 统一提取 x数字 部分，去 "credits" 后缀。
func fmtCreditsPrefix(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, "credits")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return "[" + s + " credit]"
}

// applyModelInfoFields 把上游模型对象全字段（ModelInfo）按「空值省略」写出规则
// 合入 /v1/models 条目：name/description/credits/tags/vendor/能力旗标/
// max_allowed_size/reasoning_effort/reasoning_summary。CN 动态分支与 global
// 探测命中分支共用（两域模型对象同构），保证输出字段集一致。
// 不覆盖 id/object/created/owned_by 及调用方先前写好的基础字段；上游未下发的
// 字段（零值）整体省略——不编造。
func applyModelInfoFields(entry map[string]any, mi upstream.ModelInfo) map[string]any {
	if mi.Name != "" {
		entry["name"] = mi.Name
	}
	if mi.Description != "" {
		// 积分倍率前缀：从 "x0.05 credits" / "x0.29" 等格式提取纯数字，
		// 统一为 "[x0.05 credit]" 前缀拼入 description，方便下游面板直接展示。
		if mi.Credits != "" {
			entry["description"] = fmtCreditsPrefix(mi.Credits) + " " + mi.Description
		} else {
			entry["description"] = mi.Description // descriptionZh 中文描述
		}
	}
	if mi.Credits != "" {
		entry["credits"] = mi.Credits // 积分倍率原文（如 "x0.05"），仅展示
	}
	if len(mi.Tags) > 0 {
		entry["tags"] = mi.Tags
	}
	if mi.Vendor != "" {
		entry["vendor"] = mi.Vendor
	}
	if mi.IsDefault {
		entry["is_default"] = true
	}
	if mi.SupportsImages {
		entry["supports_images"] = true // 多模态能力透出
	}
	if mi.SupportsReasoning {
		entry["supports_reasoning"] = true
		if mi.CanDisableThinking {
			entry["can_disable_thinking"] = true
		}
	}
	if mi.SupportsToolCall {
		entry["supports_tool_call"] = true
	}
	if mi.OnlyReasoning {
		entry["only_reasoning"] = true
	}
	if mi.MaxAllowedSize > 0 {
		entry["max_allowed_size"] = mi.MaxAllowedSize
	}
	if mi.ReasoningEffort != "" {
		entry["reasoning_effort"] = mi.ReasoningEffort
	}
	if mi.ReasoningSummary != "" {
		entry["reasoning_summary"] = mi.ReasoningSummary
	}
	return entry
}

// modelList 模型列表：CN 模型输出统一加 "cn:" 前缀（gateway 路由协议，与 resolveModel
// 对称）；global.enabled=true 时追加 global: 前缀的国际版名单。
// 纯动态：动态拉取失败/无号 → 该域空列表，无静态兜底。
func (h *Handler) modelList() []map[string]any {
	out := make([]map[string]any, 0)
	// models.hidden 黑名单：快照外提，避免逐条目重复 Load。
	hidden := h.loadLive().HiddenModels
	for _, mi := range h.fetchDynamicModels() {
		if _, ok := hidden["cn:"+mi.ID]; ok {
			continue
		}
		entry := map[string]any{
			"id":       "wb:" + mi.ID,
			"object":   "model",
			"created":  1753600000,
			"owned_by": "workbuddy",
		}
		// context_length / max_output_tokens 四级查找（upstream.model_catalog）：
		// 上游动态值（maxInputTokens/maxOutputTokens）权威 → 静态种子表 →
		// model.json 本地缓存 → models.dev 按需拉取（异步不阻塞本次响应，拉到后
		// 写 model.json 供下次命中）→ 1M 兜底 / max_output_tokens 省略。
		// 上游零值不再透出假 131072（误导 Codex/ZCode 等按 context_length 提前
		// 截断、白白丢上下文）。
		entry["context_length"] = upstream.ContextWindowListingV4(mi.ID, mi.ContextWindow, h.cfg.Upstream.HTTP)
		if mo, ok := upstream.MaxOutputTokensListingV4(mi.ID, mi.MaxTokens, h.cfg.Upstream.HTTP); ok {
			entry["max_output_tokens"] = mo
		}
		// 上游模型对象全字段透出（name/描述/标签/倍率/能力旗标等，空值省略）。
		entry = applyModelInfoFields(entry, mi)
		// effort 能力透出——远端 supportedEfforts 权威，缺失落到 CN 静态兜底表
		// （客户端可发现档位，不再盲传）。无档位 → 省略字段。
		if efforts, def := upstream.EffortListing("cn", mi.ID, mi.Efforts, mi.DefaultEffort); efforts != nil {
			entry["reasoning_supported_efforts"] = efforts
			if def != "" {
				entry["reasoning_default_effort"] = def
			}
		}
		out = append(out, entry)
	}
	// global 模型名单：仅 GlobalEnabled=true 时列出（逃生门）。
	// 名单 = 纯动态探测结果（fetchGlobalModels，失败/无号 → 空）。
	if h.cfg.GlobalEnabled {
		// global 域 effort 能力三级查找：探测下发桶（权威）→ 静态兜底表 → 省略。
		// 先 fetchGlobalModels（内部探测并落 effort 桶），再按 id 取快照。
		globalIDs, globalAccount := h.fetchGlobalModels()
		// 探测对象形态的全字段条目（与 fetchGlobalModels 共享同一次探测缓存）：
		// 命中 id 才透出富字段；窄表/失败 → nil，按裸 ID 条目输出（不编造字段）。
		// globalAccount 为 nil（无 global 号）时返回 nil，跳过富字段映射。
		globalInfos := map[string]upstream.ModelInfo{}
		for _, mi := range h.cfg.Upstream.FetchGlobalModelInfos(globalAccount) {
			globalInfos[mi.ID] = mi
		}
		globalEfforts, globalDefaults := h.cfg.Upstream.GlobalEffortSnapshot()
		for _, id := range globalIDs {
			if _, ok := hidden["global:"+id]; ok {
				continue
			}
			entry := map[string]any{
				"id":       "wb:global:" + id,
				"object":   "model",
				"created":  1753600000,
				"owned_by": "workbuddy",
			}
			// context_length / max_output_tokens 四级查找（与 CN 动态分支同口径）。
			var remoteCtx, remoteOut int64
			if mi, ok := globalInfos[id]; ok {
				entry = applyModelInfoFields(entry, mi)
				remoteCtx, remoteOut = mi.ContextWindow, mi.MaxTokens
			}
			entry["context_length"] = upstream.ContextWindowListingV4(id, remoteCtx, h.cfg.Upstream.HTTP)
			if mo, ok := upstream.MaxOutputTokensListingV4(id, remoteOut, h.cfg.Upstream.HTTP); ok {
				entry["max_output_tokens"] = mo
			}
			if efforts, def := upstream.EffortListing("global", id, globalEfforts[id], globalDefaults[id]); efforts != nil {
				entry["reasoning_supported_efforts"] = efforts
				if def != "" {
					entry["reasoning_default_effort"] = def
				}
			}
			out = append(out, entry)
		}
	}
	// Trae 模型名单：池里有 cn 的 Trae 账号时才列出（在线 get_detail_param 拉取，
	// 与 trae2api 的 modelList 同口径）；id 统一带 "trae:" 前缀，channel 取自模型名。
	if keys := h.cfg.Pool.AvailableKeysForProviderModelRealm(auth.ProviderTrae, "", "cn"); len(keys) > 0 {
		acct := h.cfg.Pool.AuthByKey(keys[0])
		if acct != nil {
			if ml, ok := h.clientFor(auth.ProviderTrae).(upstream.ModelLister); ok {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				infos, err := ml.FetchModels(ctx, acct)
				cancel()
				if err != nil {
					log.Printf("WARN: [server] trae models fetch: %v", err)
				}
				for _, mi := range infos {
					entry := map[string]any{
						"id":       "trae:" + mi.ID,
						"object":   "model",
						"created":  1753600000,
						"owned_by": "trae",
						"channel":  string(upstream.TraeChannelForModel(mi.ID)),
					}
					if mi.ContextWindow > 0 {
						entry["context_length"] = mi.ContextWindow
					}
					if mi.MaxTokens > 0 {
						entry["max_output_tokens"] = mi.MaxTokens
					}
					if mi.Name != "" {
						entry["name"] = mi.Name
					}
					if mi.Credits != "" {
						entry["credits"] = mi.Credits
					}
					if mi.IsDefault {
						entry["is_default"] = true
					}
					if mi.ID != "Auto" {
						entry["supports_reasoning"] = mi.SupportsReasoning
					}
					if mi.SupportsImages {
						entry["supports_images"] = true
					}
					if len(mi.Efforts) > 0 {
						entry["reasoning_supported_efforts"] = mi.Efforts
						if mi.DefaultEffort != "" {
							entry["reasoning_default_effort"] = mi.DefaultEffort
						}
					}
					out = append(out, entry)
				}
			}
		}
	}
	// 自定义模型名单：直接读 registry（无上游调用、不需要账号）。
	out = append(out, h.customModelList()...)
	return out
}

// fetchGlobalModels 返回 global 模型名单（纯动态探测结果）及被探测账号。
// 缓存/失败回落封在 upstream.FetchGlobalModels（内部 1h + 5min 负缓存）。
// 本方法只负责"何时探测"：池中无 global 账号 → 空名单 + nil 账号（零上游调用）。
// 返回的 acct 供调用方在同一账号上取富 ModelInfo（FetchGlobalModelInfos 与
// FetchGlobalModels 共享缓存，不会触发第二次上游探测）。
// GlobalEnabled=false 时 modelList 已不进入本分支（逃生门在调用方 gate）。
//
// 选号显式带 ProviderWorkBuddy：global 端点属 WorkBuddy 专有，不过滤 provider 时
// 一旦池里出现 realm=global 的 Trae 号就会拿 Trae token 打 WorkBuddy 端点。
func (h *Handler) fetchGlobalModels() ([]string, *auth.Auth) {
	acct := h.cfg.Pool.PickExcludingForProviderRealm(nil, "", "global", auth.ProviderWorkBuddy)
	if acct == nil {
		return nil, nil
	}
	return h.cfg.Upstream.FetchGlobalModels(acct), acct
}

// fetchDynamicModels 从第一个可用 CN 账号拉模型列表（含 contextWindow/maxTokens），
// 缓存 10min。
// 选号与 /panel/api/models 完全同口径（按 provider + realm 过滤后取首个可用号），
// 而非 Pool.Pick()：Pick 无 realm 过滤，混合池里可能选中 global 号去打 CN 端点，
// 表现为偶发失败/面板与 /v1/models 两套目录（PR #38 报告并给出的选号修复）。
// 缓存 + 5min 负缓存按既有语义**保留**（#38 原案整体删除缓存被拒）：公开端点逐请求
// 实时拉取 = 每次 2 个上游探测，客户端周期性刷新模型列表会持续打上游；上游故障时
// 无冷却窗口，客户端重试即放大请求量——负缓存正是为此设计（见 handler_test 吸收
// 上游 9832283 的注释）；且 cachedModelsSnapshot（gateway_hint 判定）依赖缓存写入。
func (h *Handler) fetchDynamicModels() []upstream.ModelInfo {
	dynamicModelsCache.RLock()
	if len(dynamicModelsCache.ids) > 0 && time.Since(dynamicModelsCache.fetched) < dynamicModelsTTL {
		out := dynamicModelsCache.ids
		dynamicModelsCache.RUnlock()
		return out
	}
	// 失败负缓存：冷却期内不再请求上游。
	if !dynamicModelsCache.lastFail.IsZero() && time.Since(dynamicModelsCache.lastFail) < modelsFetchFailCooldown {
		dynamicModelsCache.RUnlock()
		return nil
	}
	dynamicModelsCache.RUnlock()

	// 选号显式带 ProviderWorkBuddy：AvailableUIDsForRealm("cn") 不过滤 provider，
	// 而 Trae 账号 Realm() 也是 cn —— 纯 Trae 池会选中 Trae 号去打 WorkBuddy 端点，
	// 上游回 401 且此处静默失败，只污染 5min 负缓存（混池时连累正常的 CN 分支）。
	keys := h.cfg.Pool.AvailableKeysForProviderModelRealm(auth.ProviderWorkBuddy, "", "cn")
	if len(keys) == 0 {
		return nil
	}
	acct := h.cfg.Pool.AuthByKey(keys[0])
	if acct == nil {
		return nil
	}
	infos, err := h.cfg.Upstream.FetchModels(acct)
	if err != nil || len(infos) == 0 {
		// 拉取失败只进负缓存（5min lastFail），不 NoteError：NoteError 喂的是 chat
		// 熔断器，models 端点偶发 5xx 跨界惩罚 chat 通道健康的账号；
		// models 拉取失败 ≠ 账号 chat 不可用。
		// 只在真正打上游失败时记一行（负缓存期内前面已直接 return，不会刷屏）：
		// 此前这里静默，CN 域不可达时 /v1/models 只剩 global 模型却毫无线索。
		if err == nil {
			err = fmt.Errorf("models api returned empty list")
		}
		log.Printf("WARN: [server] /v1/models: CN 模型目录拉取失败（%s 内不再重试，cn: 模型暂不列出）: %v",
			modelsFetchFailCooldown, err)
		dynamicModelsCache.Lock()
		dynamicModelsCache.lastFail = time.Now()
		dynamicModelsCache.Unlock()
		return nil
	}
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = infos
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{} // 成功则清空负缓存
	dynamicModelsCache.Unlock()
	return infos
}

// cachedModelsSnapshot 只读模型目录缓存（TTL 内快照）；缓存冷/空 → nil。
// 不发起任何上游调用（hint 判定用：错误路径加一次 FetchModels 网络调用既拖慢
// 错误响应、又污染上游调用语义）。
func cachedModelsSnapshot() []upstream.ModelInfo {
	dynamicModelsCache.RLock()
	defer dynamicModelsCache.RUnlock()
	if len(dynamicModelsCache.ids) == 0 || time.Since(dynamicModelsCache.fetched) >= dynamicModelsTTL {
		return nil
	}
	return dynamicModelsCache.ids
}

func (h *Handler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	h.chatCore(w, r, body, protoChat, body)
}

// responsesCompletions POST /v1/responses：读 body → 转 chat 形状 → chatCore。
//
// 转换必须发生在会话键提取之前（chatCore 内）——Responses 客户端的粘性靠
// prompt_cache_key / metadata，两者已在转换中透传。
func (h *Handler) responsesCompletions(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeResponsesError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	chatBody, cerr := responsesRequestToChat(raw)
	if cerr != nil {
		var re *responsesError
		if errors.As(cerr, &re) {
			writeResponsesError(w, re.Status, re.Code, re.Message)
			return
		}
		writeResponsesError(w, http.StatusBadRequest, "invalid_request", cerr.Error())
		return
	}
	// rawBody 传原始 body：请求日志与 chatStat 要记客户端实际发出的内容
	//（记转换后的 chat body 会让归档与面板「运行日志」与真实流量对不上）。
	h.chatCore(w, r, chatBody, protoResponses, raw)
}

// protocol 出站响应协议。chatCompletions 与 responsesCompletions 共用 chatCore。
type protocol int

const (
	protoChat protocol = iota
	protoResponses
)

// chatErr 按协议写错误（HTTP 头尚未发出时）。
func chatErr(w http.ResponseWriter, proto protocol, status int, code, msg, hint string) {
	if proto == protoResponses {
		writeResponsesErrorHint(w, status, code, msg, hint)
		return
	}
	writeOpenAIErrorHint(w, status, code, msg, hint)
}

// recordAttempt 记录一次上游尝试到账号累计器与面板用量账本。WorkBuddy 与
// Trae 共用这一入口，避免两套响应归一化各记一份导致口径漂移。
//
// credit/hasCredit 只表示上游明确回传的本次扣费。Trae 的 token_usage 实测不含
// credit 字段，因此 hasCredit=false；不能用签到余额差估算单请求扣费（并发请求
// 与后台刷新都会污染差值），否则会伪造历史。
func (h *Handler) recordAttempt(st *chatStat, uid, bareModel, fallbackModel, modelRate string,
	delta pool.TokenUsageDelta, credit float64, hasCredit bool, started time.Time, ttfb time.Duration) {
	if st == nil {
		return
	}
	st.attempts++
	if delta.HasPromptTokens {
		st.promptTokens = delta.PromptTokens
	}
	if delta.HasCompletionTokens {
		st.completionTokens = delta.CompletionTokens
	}
	if delta.HasTotalTokens {
		st.totalTokens = delta.TotalTokens
	} else if delta.HasPromptTokens || delta.HasCompletionTokens {
		st.totalTokens = st.promptTokens + st.completionTokens
	}
	delta.Model = bareModel
	if delta.Model == "" {
		delta.Model = fallbackModel
	}
	latency := time.Since(started)
	latencyMs := latency.Milliseconds()
	if latencyMs < 1 {
		latencyMs = 1
	}
	delta.HasLatencyMs = true
	delta.LatencyMs = latencyMs

	// HasCompletionTokens 是「本次有没有 token 观测」的独立判断，与速率怎么算
	// 无关，所以留在调用点；速率本身的边界（TTFB 缺失/超界）收在 tokensPerSecond。
	if delta.HasCompletionTokens {
		if tps, ok := tokensPerSecond(delta.CompletionTokens,
			time.Duration(latencyMs)*time.Millisecond, ttfb); ok {
			delta.HasTokensPerSecond = true
			delta.TokensPerSecond = tps
		}
	}
	if h.cfg.Pool != nil {
		h.cfg.Pool.RecordTokenUsage(uid, delta)
	}

	// 用量时序记录。ok 以「上游是否给了 usage」判定：空 delta 意味着这次尝试
	// 没拿到任何 token 统计（传输错误 / >=400 / 解析失败），计为失败尝试。
	// 失败也计入请求数——否则重试放大在「用量」视图里看不见。
	if h.cfg.Usage == nil {
		return
	}
	realm := "cn"
	if h.cfg.Pool != nil {
		if a, ok := h.cfg.Pool.Status(uid); ok && a.Realm != "" {
			realm = a.Realm
		}
	}
	h.cfg.Usage.Add(time.Now(), realm, uid, delta.Model, usage.Delta{
		PromptTokens:     delta.PromptTokens,
		HasPromptTokens:  delta.HasPromptTokens,
		CompletionTokens: delta.CompletionTokens,
		HasCompletion:    delta.HasCompletionTokens,
		TotalTokens:      delta.TotalTokens,
		HasTotal:         delta.HasTotalTokens,
		Credit:           credit,
		HasCredit:        hasCredit,
		HasCacheTokens:   st.hasCache,
		CacheHitTokens:   st.cacheHit,
		CacheMissTokens:  st.cacheMiss,
		ModelRate:        modelRate,
		LatencyMs:        delta.LatencyMs,
		HasLatency:       delta.HasLatencyMs,
		TokensPerSecond:  delta.TokensPerSecond,
		HasTPS:           delta.HasTokensPerSecond,
	}, delta.HasTotalTokens || delta.HasCompletionTokens || delta.HasPromptTokens)
}

// chatCore 两条路由共用的核心链路。body 是出站用的 chat 形状请求体；
// rawBody 是客户端原始 body（仅供观测），proto 决定响应形状。
// 会话键提取（session.ExtractKey）作用于 body——Responses 转换已在
// responsesCompletions 里先行完成，粘性仍能命中。
func (h *Handler) chatCore(w http.ResponseWriter, r *http.Request, body []byte, proto protocol, rawBody []byte) {
	// 客户端 IP 提取（按请求传递到 ChatStream，不透传时 upstream 侧忽略）；
	// 消除早年共享字段方案的并发交叉污染（issue：ClientIP 竞态）。
	clientIP := upstream.ExtractClientIP(r)
	var peek struct {
		Stream bool   `json:"stream"`
		Model  string `json:"model"`
	}
	_ = json.Unmarshal(body, &peek)

	// 工具名名单：上游在没有 tools 的请求里会把工具调用吐成原生标记文本
	// （见 upstream/dsml.go），修复层用它做严格判定。名单来自「本请求声明的 tools」
	// 与「会话历史里出现过的工具名」两个来源——实测 tools 声明会在中转环节丢失，
	// 只认前者会让修复层在最需要它的场景下失效。
	// 在提示词/模型名改写之前取（那些改写不动 tools / messages[].tool_calls 子树）。
	declaredTools := upstream.ToolNameAllowlist(body)

	// 路由协议解析（DESIGN §3.1）：model 名可带 "[provider:][realm:]" 前缀。
	// 剥出 provider + realm + bareModel；bareModel 用于选号/粘性/出站 body 重写
	// （前缀是网关侧路由协议，上游只认裸名）。过渡期裸名 → (workbuddy, cn, 原串)。
	provider, realm, bareModel, realmExplicit, rmErr := resolveModelDetail(peek.Model)
	if rmErr != nil {
		// provider 必填（DESIGN §3.1）：缺前缀/未知 provider 一律 400，
		// 不再有「未知前缀整体当裸名」的兜底。
		st := newChatStat(time.Now(), rawBody, peek.Stream)
		st.status = http.StatusBadRequest
		st.done()
		chatErr(w, proto, http.StatusBadRequest, "invalid_request", rmErr.Error(), "")
		return
	}
	upClient := h.clientFor(provider)
	isTrae := provider == auth.ProviderTrae
	if upClient == nil {
		// provider 未接入/未启用：明确报错，绝不回落 WorkBuddy（见 clientFor 注释）。
		st := newChatStat(time.Now(), rawBody, peek.Stream)
		st.status = http.StatusServiceUnavailable
		st.done()
		chatErr(w, proto, http.StatusServiceUnavailable, "provider_not_enabled",
			"provider "+string(provider)+" 未接入或未启用", "")
		return
	}
	// Trae phase 1 只支持 cn（DESIGN §4.4 / §15.3 决议 6）：trae:global:* 必须明确
	// 报错，不静默回落 cn。若不拦在这里，选号会因「池里没有 global 的 Trae 账号」
	// 报成 503 no_healthy_account——那会被读成「号全挂了」，而不是「该 realm 不支持」。
	if isTrae && realm == "global" {
		st := newChatStat(time.Now(), rawBody, peek.Stream)
		st.status = http.StatusBadRequest
		st.done()
		chatErr(w, proto, http.StatusBadRequest, "realm_not_supported",
			"Trae 暂不支持 global realm（phase 1 仅 cn）：请改用 trae:cn:<model>", "")
		return
	}
	// Trae 通道路由（DESIGN §4.5/§6.6）：Work 专属模型走 Work 通道，其余 SOLO；
	// SOLO 撞权益不足时同一请求内降级到 Work（只在首字节前，见下方 fallback）。
	chatChannel := upstream.ChannelSOLO
	if isTrae {
		chatChannel = upstream.TraeChannelForModel(bareModel)
	}
	if isTrae && chatChannel == upstream.ChannelWork && h.cfg.TraeWorkDisabled {
		// Work 通道被配置关闭：Work 专属模型直接报错，不静默改走 SOLO。
		st := newChatStat(time.Now(), rawBody, peek.Stream)
		st.status = http.StatusServiceUnavailable
		st.done()
		chatErr(w, proto, http.StatusServiceUnavailable, "work_disabled",
			"Trae Work 通道已禁用（upstream.providers.trae.work_enabled=false）", "")
		return
	}
	workFallbackTried := false
	modelRate := ""
	if h.cfg.Upstream != nil {
		modelRate = h.cfg.Upstream.ModelRate(realm, bareModel)
	}
	// 跨域回退（issue #135）：只有「写了 provider、没写 realm」的请求才允许回退，
	// 且必须显式开启 pool.cross_domain_fallback。语义 = 「同 provider 内不绑死单域」：
	// 首选域（缺省 cn）选不到可用号（账号级冷却/熔断/在途占满，或该域账号对这个模型
	// 11102 后进入模型级负缓存）时，改用同 provider 的另一域再选一次。
	// 显式 wb:cn: / wb:global: 是用户的明确意图，永不回退；也绝不跨 provider 借号
	// （模型名、计费与上游协议都不同，默默替用户换 provider 是错的）。
	crossRealm := false
	if h.cfg.Pool != nil {
		crossRealm = !realmExplicit && h.cfg.Pool.CrossDomainFallback()
	}

	// 请求级统计：出口即打一行表格日志（任何路径都会走到）。
	st := newChatStat(time.Now(), body, peek.Stream)
	if tr := requestTraceFrom(r); tr != nil {
		tr.stat = st
		// 来源在 ServeHTTP 入口采集（此时才知道开关与请求头），此处转交给统计对象，
		// 让 stdout 流水行与归档事件共用同一份来源值，两处不会漂移。
		st.clientIP, st.userAgent = tr.clientIP, tr.userAgent
	}
	defer st.done()

	// models.hidden 黑名单：点名调用直接拒绝，不打上游、不占选号。
	// 与 /v1/models 的列表过滤对称（只藏列表不够，知道名字仍可硬调）。
	// 键为 realm+bare（隐藏配置按域归一化，见 livecfg.NormalizeHiddenModels），
	// 与 provider 无关——两个 provider 的同一域同名模型一并隐藏。
	if _, hide := h.loadLive().HiddenModels[realm+":"+bareModel]; hide {
		writeOpenAIErrorHint(w, http.StatusBadRequest, "model_unavailable",
			"model is hidden by gateway configuration, try another model", "")
		st.status = http.StatusBadRequest
		st.outcome = reqlog.OutcomeHTTPError
		return
	}

	// 人格门锁：命中即短路返回激活页正文。位置的两头都有讲究——
	// 在 st 之后：命中也要进请求日志与统计，否则面板上会凭空少一条流量。
	// 在选号之前：激活词不需要上游，命中请求连账号都不占，也不必走 Release。
	h.latchDebugLog(body) // 调试专用：仅 WB2A_LATCH_DEBUG=1 输出，排查"content 是冷咖啡却不触发"
	if h.cfg.PersonaLatch != nil {
		if hit, ok := personaLatchInput(body); ok && h.cfg.PersonaLatch.MatchWholeTrimmed(hit) {
			h.servePersonaLatch(w, proto, peek.Stream, peek.Model, st)
			return
		}
	}

	// 自定义模型：走独立通道（不选号、不占账号、不进窄池）。
	// 位置在人格门锁之后、选号之前：命中激活词仍短路；自定义请求永不触碰 pool。
	if provider == auth.ProviderCustom {
		h.serveCustom(w, r, realm, bareModel, peek.Stream, body, rawBody, proto, st)
		return
	}

	tried := map[auth.AccountKey]bool{}
	// authRevokedRetried 记录本次请求中哪些账号因 401 网关层鉴权失效（ErrAuthRevoked）
	// 已做过一次 refresh 重试。防止「refresh 成功但新 token 仍被拒」时同一账号无限刷新
	// ——每号每请求最多刷新一次，第二次命中落常规失败路径（软冷却换号）。
	authRevokedRetried := map[auth.AccountKey]bool{}
	// forcedAcct 非空时下一轮强制复用该账号（401 鉴权失效 refresh 成功后同号重试）。
	var forcedAcct *auth.Auth
	var lastErr error
	// modelBlock 记录本次是否因「模型级冷却」而选不到号（下方 acct==nil 分支填充）。
	// 默认零值 Blocked=false = 按既有的"没有可用账号"口径报错。
	var modelBlock pool.ModelBlockStatus

	// 会话粘性：从请求体提取会话键并解析绑定主键（找不到/无效则 stickyKey 为空，走普通轮换）。
	// ExtractKey 与粘性开关解耦（issue #35 侧）：关闭粘性时会话头族的聚合主键仍按
	// 会话级（RequestIDForKey(sessKey)），不悄悄退化成轮级——提取本身与粘性无关。
	sessKey := session.ExtractKey(body)
	// 粘性键带 provider 维度：绑定只记账号主键、不区分 provider，而 Trae 与
	// WorkBuddy 的 realm 同为 cn —— 下方 sticky 校验的 realm 判据拦不住跨 provider
	// 命中。同一会话从 wb:* 切到 trae:* 时会命中 WorkBuddy 号，拿 WB 的 token 去打
	// Trae 端点 → 上游 401 → TraeClassify 判成 ErrSessionDead → 把 WorkBuddy 账号
	// 永久禁用（需人工重登）。按 (provider, sessKey) 二维隔离后，两个 provider 各自
	// 维持自己的会话亲和性，互不覆盖。
	// chatMeta 一侧的会话聚合键仍用原始 sessKey（那是客户端对话维度，与 provider 无关）。
	stickySessKey := sessKey
	if sessKey != "" {
		stickySessKey = string(provider) + "|" + sessKey

		// 会话维度入统计/归档：粘性键（provider|sessKey）与标题（首条 user 文本）
		// 供面板「粘性会话」聚合展示；无会话键请求保持空（不参与聚合）。
		st.sessionKey = stickySessKey
		// 缓存"最后一条 user 消息"（进程内、不落盘）：面板粘性 tab 展示最近一问。
		// body 是 chat 形状（responses 已转换），在人格改写前取——改写会动消息内容。
		if h.cfg.UserMessages != nil && stickySessKey != "" {
			if msg := session.LastUserMessage(body); msg != "" {
				h.cfg.UserMessages.Set(stickySessKey, msg)
			}
		}

	}
	var stickyKey auth.AccountKey
	if h.cfg.Session != nil && sessKey != "" {
		// 按模型解析：绑定号在**当前模型**被 6004 限额时视为不可用 → 重新分配，
		// 而不是钉在限额号上反复失败（"限额后换不动号"的正解）。
		// 有序策略（轮询/顺序耗尽）下改用 LookupForModel：只复用已有绑定，不给新会话
		// 做哈希分配——否则一致性哈希会绕过池的调度游标，策略的确定性失效。
		resolve := h.cfg.Session.ResolveForModel
		if h.cfg.Pool != nil && h.cfg.Pool.StrategyForRealm(realm) != pool.WeightedRandom {
			resolve = h.cfg.Session.LookupForModel
		}
		if key, ok := resolve(stickySessKey, peek.Model); ok {
			stickyKey = auth.AccountKey(key)
		}
	}

	// 轮级聚合键：按 body 里最后一条 user 消息派生（同轮内所有上游调用同键，
	// 换 user 消息换键）。#170 起带会话键的客户端也统一走轮级（对齐官方桌面 CLI
	// 的 X-Conversation-Request-ID 轮级语义——TraceStartHook 每次 USER_PROMPT_SUBMIT
	// 清空重生成），故不再限 sessKey=="" 才计算；sessKey 由下方派生处以复合键方式
	// 入键（防不同会话同轮文本互撞）。
	// 必须在下方 prompt.Rewrite 之前取——改写会动 messages 内容，之后取会让键漂移。
	turnKey := session.TurnKey(body)

	// gateway_hint 判定所需的请求形态（image_url part）：在改写前取（与 turnKey
	// 同理）。11133「模型不支持图片」指向的前提。
	reqHasImage := hasImagePart(body)

	// 在途租约：成功选中即占名额；函数出口（含成功 return 与 panic）统一释放。
	var heldUID string
	defer func() {
		if heldUID != "" {
			h.cfg.Pool.Release(heldUID)
		}
	}()
	releaseHeld := func() {
		if heldUID != "" {
			h.cfg.Pool.Release(heldUID)
			heldUID = ""
		}
	}
	// unbindSticky 解绑当前会话粘性号（stickyKey 非空时）。供「粘性号不可用/被抢」与 fail 共用。
	// 幂等：stickyKey 已空则空操作；不会误解绑其他轮的绑定。仅当 Session != nil 时 stickyKey 才会非空。
	unbindSticky := func() {
		if stickyKey != "" {
			h.cfg.Session.Unbind(stickySessKey)
			stickyKey = ""
		}
	}
	// fail 在轮转失败分支统一：释放租约 + 若失败号正是粘性号则解绑（下次请求重新分配）。
	// 入参是 AccountKey（不是 uid）：粘性绑定与身份都以主键为准。
	fail := func(acctKey auth.AccountKey) {
		releaseHeld()
		if stickyKey != "" && acctKey == stickyKey {
			unbindSticky()
		}
	}
	// ttfb 首 token 等待（仅流式有观测；非流式传 0 = 无观测，速率不扣减）。
	// 显式入参而不是读 st.ttfb：后者在流式分支里是**调用之后**才赋值的，
	// 靠顺序传递会让将来重排代码时静默把速率算回旧的错口径。
	recordAttempt := func(uid string, delta pool.TokenUsageDelta, credit float64, hasCredit bool, started time.Time, ttfb time.Duration) {
		h.recordAttempt(st, uid, bareModel, peek.Model, modelRate, delta, credit, hasCredit, started, ttfb)
	}

	// 系统提示词改写（出站前、轮转前；每个请求一次）。
	//   - custom：用自有提示词替换客户端 system/developer（从源头消灭 system 指纹误报）。
	//   - append：开头连续 system/developer 块后插自有提示词，既有消息逐字不动
	//     （客户端项目规范/工具约定与网关提示词并用，issue #129）。
	//   - passthrough + 降级期：换 Degraded 中性提示词直达，不再先撞 400。
	//   - passthrough / append 非降级期：透传客户端原始 system（append 则再插一条网关 system）。
	// 降级裁决：append 在降级期退化为 replace（Rewrite(Degraded)）——append 带
	// 指纹原文重试是确定性再撞墙，replace 是一次性最小抢救（issue #129 设计 §4）。
	degradedApplied := false
	if h.cfg.PersonaText != "" {
		// 人格层（haio 分支）：人格文本取代 PromptText 作为注入内容，
		// 注入方式由 PersonaReplace 决定，与 PromptMode 解耦。
		// 降级期同样让位给 Degraded——带指纹原文重试是确定性再撞墙，
		// 与 append 的降级裁决同口径（覆盖/追加在降级期都退化为 replace）。
		if h.degrade.Active() {
			body = prompt.Rewrite(body, prompt.Degraded)
			degradedApplied = true
		} else if h.cfg.PersonaReplace {
			body = prompt.Rewrite(body, h.cfg.PersonaText)
		} else {
			body = prompt.Append(body, h.cfg.PersonaText)
		}
	} else if h.cfg.PromptMode == "custom" && h.cfg.PromptText != "" {
		body = prompt.Rewrite(body, h.cfg.PromptText)
	} else if h.cfg.PromptMode == "append" && h.cfg.PromptText != "" && !h.degrade.Active() {
		body = prompt.Append(body, h.cfg.PromptText)
	} else if (h.cfg.PromptMode == "passthrough" || h.cfg.PromptMode == "append") && h.degrade.Active() {
		body = prompt.Rewrite(body, prompt.Degraded)
		degradedApplied = true
	}

	// outbound model 名重写为 bareModel（D6）：realm 前缀是网关侧路由协议，
	// 上游不认前缀（global 账号也请求裸模型名）。裸名时 bareModel==peek.Model 恒等。
	if bareModel != peek.Model {
		body = rewriteModel(body, bareModel)
	}

	// 会话头族（issue #35）：后台按 X-Conversation-Request-ID（对话轮级）聚合请求，
	// 官方客户端一次 user send 内所有 tool call/重试/换号复用同一个 ID。此处**轮转
	// 循环外**生成一次，循环内每次出站原样复用 → 换号/重试/降级全部同 ID，后台不再
	// 碎片化（此前网关一个都不发，上游按 HTTP 请求逐条记账，同一对话几十上百个
	// RequestID）。
	//   - conversationID：body 提取（透传客户端原值，缺省空串——不伪造）；
	//   - conversationRequestID：入站 X-Conversation-Request-ID 透传优先，否则按
	//     粘性 key 进程内稳定生成；粘性 key 也空时走轮级兜底（TurnKey/TurnRequestID），
	//     无 user 消息时退化成本请求级随机——轮转内捕获一次即共享；
	//   - messageID 在 ChatHeaders 内每条消息生成（消息级独立，无需外部可见）。
	// ConversationID passes the client dialog id through. Clients that have none
	// (Anthropic / Claude Code traffic) fall back to the session key, otherwise
	// the upstream prompt_cache_key degrades into one constant per account and
	// every client on that account ends up sharing a single, constantly evicted
	// prefix-cache slot.
	convID := session.ResolveConversationID(body)
	if convID == "" {
		convID = sessKey
	}
	chatMeta := upstream.ChatMeta{ConversationID: convID}
	if v := r.Header.Get("X-Conversation-Request-ID"); v != "" {
		chatMeta.ConversationRequestID = v
	} else if turnKey != "" && sessKey != "" {
		// 轮级复合键：sessKey 入键防跨会话同轮文本互撞（#170 统一轮级）。
		chatMeta.ConversationRequestID = session.TurnRequestID(sessKey + ":" + turnKey)
	} else if turnKey != "" {
		// 无会话键客户端：纯轮级键（既有兜底语义不变，存量会话键值零漂移）。
		chatMeta.ConversationRequestID = session.TurnRequestID(turnKey)
	} else if sessKey != "" {
		// 残留空态兜底（无 user 消息/无可签名内容）：会话级聚合，好于请求级随机。
		chatMeta.ConversationRequestID = session.RequestIDForKey(sessKey)
	} else {
		// 无会话键也无轮级键：请求级随机（轮转内捕获一次即共享）。
		chatMeta.ConversationRequestID = session.TurnRequestID("")
	}
	chatMeta.TraceID = r.Header.Get("X-Trace-ID")

	for i := 0; i < h.cfg.MaxRotate; i++ {
		// 选号：refresh 成功后强制复用同号（token 已换新）> 粘性号 > 普通轮换。
		var acct *auth.Auth
		if forcedAcct != nil {
			acct = forcedAcct
			forcedAcct = nil
		}
		if acct == nil && stickyKey != "" {
			acct = h.cfg.Pool.PickByKeyForModel(stickyKey, bareModel)
			// 跨域回退开启且请求未显式写 realm 时，粘性号可以落在同 provider 的任一域
			// （回退成功后绑的是另一域的账号，下一轮不该被 realm 校验立刻解绑）。
			if acct == nil || (realm != "" && acct.Realm() != realm && !crossRealm) {
				// 粘性号在当前模型不可用（冷却/占满/该模型被 6004 限额）或 realm 不符 → 解绑，
				// 本次回落普通轮换。
				unbindSticky()
				acct = nil
			} else if acct.Provider() != provider {
				// provider 不符：纵深防御。粘性键已带 provider 维度（见 stickySessKey），
				// 正常读不到别的 provider 的绑定；但绑定号可能由外部 Store（Redis 快照）
				// 回填，或将来键构造再漂移——照用会拿 A provider 的 token 打 B provider
				// 端点，上游 401 被判成 ErrSessionDead 后**永久禁用那个无辜的账号**。
				// 本次不走粘性，但保留绑定（切 provider 是临时行为，不该毁掉原绑定）。
				acct = nil
			}
		}
		if acct == nil {
			// 模型感知 + realm 感知选号：模型非空时启用 6004 模型级冷却豁免
			// （healthyForModel），realm 谓词过滤跨域账号。
			// 带通道维度：Trae 的 Work 请求不被 SOLO 触发的账号级冷却挡住（DESIGN §6.6）。
			pickRealm := realm
			if crossRealm &&
				h.cfg.Pool.ServableForProviderModelRealmChannel(provider, bareModel, realm, toPoolChannel(chatChannel)) == 0 &&
				h.cfg.Pool.ServableForProviderModelRealmChannel(provider, bareModel, otherRealm(realm), toPoolChannel(chatChannel)) > 0 {
				// 首选域此刻没有真正可服务的号（11102 模型级负缓存 / 账号级冷却 /
				// 在途占满），而同 provider 的另一域有 → 直接换域选号（issue #135）。
				// 先看健康度再选，避免拿全冷却兜底捞回来的旧域账号白撞一次上游。
				pickRealm = otherRealm(realm)
			}
			acct = h.cfg.Pool.PickExcludingForProviderRealmChannel(tried, bareModel, pickRealm, provider, toPoolChannel(chatChannel))
			if acct == nil && crossRealm {
				// 该域选不到（并发抢名额/轮换耗尽/另一域刚冷却完）→ 同 provider 的另一域
				// 再试一次，保持尽力而为语义；tried 已记录失败号，轮转仍由 MaxRotate 封顶。
				acct = h.cfg.Pool.PickExcludingForProviderRealmChannel(tried, bareModel, otherRealm(pickRealm), provider, toPoolChannel(chatChannel))
			}
		}
		if acct == nil {
			st.status = http.StatusServiceUnavailable
			// 记下"是不是模型级阻塞"。选号返回 nil 有两种完全不同的成因：
			//   (a) 池子真的没有可用号（账号级冷却/在途占满/积分保底）；
			//   (b) 号都在，但每个号都对这个模型处于模型级冷却（11102/11158/6004）。
			// 两者此前都报 no_healthy_account，导致「模型不可用」被读成「号全挂了」。
			// 在这里取一次快照，供下方错误构造区分（issue #102 附带发现 1）。
			modelBlock = h.cfg.Pool.ModelBlockedForRealm(bareModel, realm)
			break
		}
		st.uid = acct.UID
		// 同步昵称：请求流水行只写 uid8 时无法直观看是哪一号，昵称随本次选号带入日志行。
		st.nick = acct.Nickname
		if crossRealm && h.cfg.Upstream != nil && acct.Realm() != realm {
			// 跨域回退命中：按实际服务域取积分倍率，用量/账本记的是真实域口径，
			// 而不是请求前缀声明的域。
			modelRate = h.cfg.Upstream.ModelRate(acct.Realm(), bareModel)
		}
		tried[acct.Key()] = true

		// 占用在途名额：Pick 已跳过满额账号，此处 CAS 兜底并发抢名额的竞态。
		if !h.cfg.Pool.Acquire(acct.UID) {
			// 若被抢的正是粘性号，立即解绑并回落普通轮换，避免下一轮仍撞同一个
			// 满载粘性号再浪费一次 PickByUID 往返（语义与 fail()/PickByUID-nil 的解绑一致）。
			if stickyKey != "" && acct.Key() == stickyKey {
				unbindSticky()
			}
			if !rotateBackoff(i, r.Context()) {
				// 客户端已断连：换号重试无意义，终止轮转走末端错误透传。
				break
			}
			continue // 最后一个名额被并发抢走 → 换号
		}
		heldUID = acct.UID

		// token 临近过期 → 先 refresh（失败冷却换号）
		if acct.NeedsRefresh(h.cfg.RefreshSkew) {
			if err := upClient.RefreshToken(r.Context(), acct); err != nil {
				lastErr = err
				var ue *upstream.Error
				if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
					h.cfg.Pool.Disable(acct.UID, "refresh session dead")
				} else {
					h.cfg.Pool.NoteError(acct.UID)
				}
				fail(acct.Key())
				if !rotateBackoff(i, r.Context()) {
					break // ctx 取消：终止轮转（refresh 失败换号退避）
				}
				continue
			}
			if err := acct.SaveAtomic(); err != nil {
				// 刷新成功但落盘失败：下次启动会用旧 token，必须暴露
				log.Printf("ERR: [server] chat refresh acct=%s: save auth failed: %v", logfmt.Label(acct.UID, acct.Nickname), err)
			}
		}

		// 客户端 IP 按请求传递（PassthroughIP 开启时注入；消除共享字段竞态）。
		attemptStarted := time.Now()
		rc, status, respBody, terr := upClient.ChatStream(r.Context(), acct, body, clientIP, chatMeta, chatChannel)
		// 分类信封一次成型：upstream 已在错误路径返回 *upstream.Error（Kind +
		// Retry-After 头解析）。传输层错误（非 *Error）走抖动换号分支；防御分支
		// （terr 为 nil 但 status>=400，如 ErrNone 兜底）回落本地 Classify，双保险。
		var uerr *upstream.Error
		if errors.As(terr, &uerr) {
			status = uerr.Status
		}
		if uerr == nil && terr != nil {
			// 上游超时 / 停滞：**不换号、不罚号**。
			//
			// 超时不是账号的问题：同一份请求换到别的号，撞上的是同一个慢上游，
			// 只会把客户端拖到 MaxRotate × header_timeout（部署值 600s 时最坏
			// 约半小时），期间还给一串健康号喂连败计数。此前全仓没有任何超时
			// 识别，超时和"网络抖动"共用同一条换号路径。
			//
			// 判定三态：net.Error.Timeout()（ResponseHeaderTimeout / Client.Timeout）、
			// 显式 deadline（DeadlineExceeded / os.ErrDeadlineExceeded）、以及
			// **客户端仍在但 ctx 被取消**——那只能是我们自己的空闲看门狗掐的流，
			// 也就是上游停滞。客户端主动断连时 r.Context() 已取消，走下面的抖动分支。
			if isUpstreamTimeout(terr, r.Context().Err() != nil) {
				recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
				st.status = http.StatusServiceUnavailable
				setChatStatError(st, "upstream_timeout", terr.Error())
				lastErr = fmt.Errorf("%w: %v", errUpstreamTimeout, terr)
				log.Printf("WARN: [server] upstream timeout acct=%s: %v (rotation stopped, account not penalized)",
					logfmt.Label(acct.UID, acct.Nickname), terr)
				break
			}
			// 网络层抖动：只换号，不喂熔断计数（传输层错误对连续失败连坐熔断过于严苛）。
			// 连败兜底（issue #114）：喂连败计数——连不上上游是「不知道原因的失败」，
			// 连败 N 次临时出池，单次/偶发不罚（NoteFailures 内部达阈才动作）。
			// 上游 client 已打 transport error 日志。
			recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
			st.status = http.StatusServiceUnavailable
			setChatStatError(st, "transport_error", terr.Error())
			lastErr = terr
			h.cfg.Pool.NoteFailures(acct.UID)
			fail(acct.Key())
			if !rotateBackoff(i, r.Context()) {
				break // ctx 取消：终止轮转（传输层错误换号退避）
			}
			continue
		}
		if status >= 400 {
			recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
			st.status = status
			var kind upstream.ErrKind
			if uerr != nil {
				kind = uerr.Kind
			} else {
				kind = h.classifyForChannel(provider, chatChannel, status, string(respBody))
				uerr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody)}
			}
			errBody := string(respBody)
			if strings.TrimSpace(errBody) == "" && uerr != nil {
				errBody = uerr.Msg
			}
			setChatStatError(st, kind.String(), errBody)
			if isTrae {
				// TraeClient 的非 2xx 只回 status+body，不像 WorkBuddy 客户端那样在
				// upstream 层打 WARN。这里补一行，面板「运行日志」可直接看到上游
				// 业务码与原文，而不是只剩最终 503。
				log.Printf("WARN: [server] trae upstream acct=%s model=%s status=%d kind=%s body=%s",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, status, kind, logfmt.Truncate(errBody, 200))
			}
			// 401 风暴识别（issue #278 P2-5）：refresh 成功后 120s 内再次 401 →
			// 疑似会话吊销/风控，打显式 WARN 归因（24h 防重），不额外改变现有轮转策略。
			if status == http.StatusUnauthorized && !isTrae {
				authStorm.detect401(acct.Key(), logfmt.Label(acct.UID, acct.Nickname), time.Now())
			}
			// 401 真实凭证吊销（accessToken 对应服务端会话被吊销）：对齐官方客户端
			// refreshRunAuth —— 用 refreshToken 换一份新 token 后**同号重试一次**，而不是
			// 当普通 4xx 换号、对外伪装成 503。每号每请求最多刷新一次，第二次命中不再
			// 刷新（落常规失败路径），防「refresh 成功但新 token 仍被拒」无限循环。
			// 只处理 WorkBuddy 账号：Trae 的 401 由其自身通道分类，不走这条。
			// 边缘网关 HTML 401（APISIX/openresty）是请求形态被风控拒绝，归 ErrSoftRate
			// 换号重试；这里再显式排斥一次，避免无谓轮换 RT 把 RT 链作废（PR #279 / 84afd97）。
			if !isTrae && kind == upstream.ErrAuthRevoked &&
				!upstream.IsEdgeHTML401(status, errBody) && !authRevokedRetried[acct.Key()] {
				authRevokedRetried[acct.Key()] = true
				log.Printf("WARN: [server] chat auth revoked acct=%s: 401WWW-Authenticate invalid_token/revoked, refreshing token (body=%s)",
					logfmt.Label(acct.UID, acct.Nickname), logfmt.Truncate(errBody, 160))
				if rerr := upClient.RefreshToken(r.Context(), acct); rerr != nil {
					// refresh 失败：refresh token 也 revoked（ErrSessionDead）→ 会话不可自愈，
					// 永久禁用需人工重登（与 1172 行 NeedsRefresh 失败同口径）；其余换号。
					lastErr = rerr
					var rue *upstream.Error
					if errors.As(rerr, &rue) && rue.Kind == upstream.ErrSessionDead {
						h.cfg.Pool.Disable(acct.UID, "refresh session dead (auth revoked, 401)")
					} else {
						h.cfg.Pool.NoteError(acct.UID)
					}
					fail(acct.Key())
					if !rotateBackoff(i, r.Context()) {
						break
					}
					continue
				}
				// refresh 成功：新 token 已在 RefreshToken 内写回 auth 对象，落盘持久化
				// （下次启动/别的进程用新 token），同号重试本次请求。
				if serr := acct.SaveAtomic(); serr != nil {
					log.Printf("ERR: [server] chat auth-revoked refresh acct=%s: save auth failed: %v",
						logfmt.Label(acct.UID, acct.Nickname), serr)
				}
				authStorm.noteRefreshOK(acct.Key(), time.Now())
				forcedAcct = acct
				delete(tried, acct.Key())
				fail(acct.Key())
				if !rotateBackoff(i, r.Context()) {
					break
				}
				continue
			}
			// Trae：SOLO 撞权益/配额不足（1005/4008）→ 同一账号降级到 Work 通道重试一次
			// （trae2api 的 executeWorkRequest 语义）。此时响应首字节尚未写出，可以安全切换；
			// 通道切换不计入换号预算（DESIGN §4.6），所以把该账号从 tried 里放回。
			if isTrae && !h.cfg.TraeWorkDisabled && kind == upstream.ErrHardCredit &&
				chatChannel == upstream.ChannelSOLO && !workFallbackTried {
				workFallbackTried = true
				chatChannel = upstream.ChannelWork
				delete(tried, acct.Key())
				log.Printf("INFO: [server] trae SOLO 权益不足 → 降级 Work 通道 acct=%s model=%s: %s",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, logfmt.Truncate(string(respBody), 160))
				fail(acct.Key())
				continue
			}
			// 内容拦截误报（passthrough/append 模式首遇）：判定为 system 指纹误报，
			// 触发降级到次日 00:00 CST，换 Degraded 中性提示词同请求内重试（append
			// 降级重试同样退化为 replace——原文在场只会确定性再撞 400）。
			// 第二次仍被拦（用户内容本身触发审核）→ 回内容防火墙错误（见下分支）。
			// 内容问题非账号问题：applyErrorPolicy 不罚账号（见 ErrContentBlocked 分支）。
			if kind == upstream.ErrContentBlocked && (h.cfg.PromptMode == "passthrough" || h.cfg.PromptMode == "append") && !degradedApplied {
				h.degrade.Trigger()
				body = prompt.Rewrite(body, prompt.Degraded)
				degradedApplied = true
				delete(tried, acct.Key()) // 单账号池也能拿到重试机会（降级重试占一次名额）
				releaseHeld()
				log.Printf("content-blocked (likely fingerprint false positive) -> degraded prompt retry")
				continue
			}
			if kind == upstream.ErrContentBlocked {
				// 内容命中网关内容防火墙：立即回客户端，**不轮转**——换任何账号都会撞同一
				// 审核，轮转纯属浪费时间。不罚账号（ErrContentBlocked 分支无冷却/熔断/NoteError）。
				// error-passthrough：message 装上游 body 原文（code/msg/requestId 原样），
				// 不再改写成网关固定文案——客户端必须看到真实错误才能排查。
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				fail(acct.Key())
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					// 空 body 兜底：无上游原文可透传，保留可读分类文案（不编造原文）。
					msg = "content blocked by upstream content firewall"
				}
				setChatStatError(st, "content_blocked", msg)
				chatErr(w, proto, http.StatusBadRequest, "content_blocked", msg,
					h.hintOf(upstream.ErrContentBlocked, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 11115「prompt is too long」：立即透传上游原文回客户端，**不罚号不轮转**
			// ——上下文超限是请求的问题（同一 body 换任何号都超限，白扔健康号配额；
			// 与 WAF IP fail-fast 同哲学：确定与账号无关的错误直接终止轮转）。
			// applyErrorPolicy ErrPromptTooLong 分支零动作，fail 只释放租约。
			// message 装上游 body 原文（含真实 token 数与上限值——上游原文是最有价值
			// 的错误信息，客户端必须看到，禁止固定词覆盖）。
			if kind == upstream.ErrPromptTooLong {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				fail(acct.Key())
				msg := promptTooLongMessage(string(respBody))
				setChatStatError(st, "prompt_too_long", msg)
				chatErr(w, proto, http.StatusBadRequest, "prompt_too_long", msg,
					h.hintOf(upstream.ErrPromptTooLong, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 图片格式/数据无效：立即透传上游原文回客户端，不罚号不轮转。
			// 同一 body 换账号仍是同样的解析结果，轮转只会放大无效请求。
			if kind == upstream.ErrImageInvalid {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				fail(acct.Key())
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					msg = "image request was rejected by upstream"
				}
				setChatStatError(st, "image_invalid", msg)
				chatErr(w, proto, http.StatusBadRequest, "image_invalid", msg,
					h.hintOf(upstream.ErrImageInvalid, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 请求体解析失败（11101）：与 11115 / 图片无效同一哲学——同一 body 换任何
			// 账号都是同样的解析结果，轮转只会放大无效请求（每号一次上游调用 +
			// rotateBackoff 占用在途名额）。更要紧的是：继续轮转后末端会落到
			// 「其余保持 503」，把确定失败的请求伪装成"账号不可用、稍后再试"，
			// 客户端于是对必然失败的请求无限重试。立即透传上游原文回 400。
			if kind == upstream.ErrBadParams {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				fail(acct.Key())
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					msg = "chat request body was rejected by upstream"
				}
				setChatStatError(st, "bad_params", msg)
				chatErr(w, proto, http.StatusBadRequest, "bad_params", msg,
					h.hintOf(upstream.ErrBadParams, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusBadRequest
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// 6021「queue.full.title」渠道级容量满载：**不罚号不轮转**，立即透传
			// 上游原文回客户端（503 + upstream_busy）。上游集群排队打满时换任何
			// 账号都撞同一堵墙——按限流处置会逐号软冷却，实测 2 秒绞杀整池健康号
			// （2026-10-15 实案），且换号白撞把无效请求放大 MaxRotate 倍。客户端
			// 按 SDK 退避重试即可；等待窗口过去渠道恢复即成功。
			if kind == upstream.ErrUpstreamBusy {
				h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
				fail(acct.Key())
				msg := string(respBody)
				if strings.TrimSpace(msg) == "" {
					msg = "upstream capacity is full (queue.full); retry after a short wait"
				}
				writeOpenAIErrorHint(w, http.StatusServiceUnavailable, "upstream_busy", msg,
					h.hintOf(upstream.ErrUpstreamBusy, string(respBody), bareModel, reqHasImage, uerr))
				st.status = http.StatusServiceUnavailable
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
			// lastErr 携带完整 body（uerr.Msg 在 upstream 侧截断 200 字符，透传语义
			// 要求原文全量）+ Kind/RetryAfter（末端映射与冷却时长共用）。
			lastErr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody), RetryAfter: uerr.RetryAfter}
			h.applyErrorPolicyFor(acct.UID, kind, string(respBody), bareModel, uerr, chatChannel)
			fail(acct.Key())
			// WAF IP 级 fail-fast（优先于 rotateBackoff 退避——IP 级拦截时退避无意义）：
			// 该次 WAF 403 喂入 IP 级状态机，若激活（短窗多号命中，IP 被拦而非账号）
			// 则立即终止轮转——继续换号只会把请求放大 MaxRotate 倍打同一出口 IP，
			// 加重风控。账号级软冷却已在上方 applyErrorPolicy 照常记账。
			if kind == upstream.ErrWafBlock && h.wafIP.noteWaf(acct.UID) {
				break
			}
			if !rotateBackoff(i, r.Context()) {
				break // ctx 取消：终止轮转（分类错误换号退避）
			}
			continue
		}
		// 成功判定与粘性绑定一律**延后到这一跳真正成功之后**（见下方流式/非流式分支）：
		// 上游「200 已开流 + 一帧 error」是真实形态（6004 限流、内容拦截、审核），
		// 此前在读第一帧之前就 NoteSuccess + 清 11102 负缓存 + 绑粘性 → 被限流的号
		// 记成健康、粘性把会话钉死在它身上，后续每一轮都打同一个限流号。
		if isTrae {
			// Trae 成功路径（SOLO 原生流）：格式归一化与错误处置都在 serveTraeSuccess 内，
			// 不落入下方 WorkBuddy 专属的 StreamHint / markup repair / 统计路径。
			h.serveTraeSuccess(w, r, acct, rc, bareModel, peek.Stream, st, stickySessKey, chatChannel, proto, attemptStarted)
			return
		}
		if peek.Stream {
			// 流式：透传结束后立即关闭上游 body，避免 defer 在轮转场景下堆积 fd。
			st.status = http.StatusOK
			stats := newChatStatsReaderSince(rc, st.start)
			// gateway_hint（SSE）：成功状态 200 已开流，中途 error 帧透传时附加
			// hint 字段（hintFn 惰性求值——正常流零开销，只有真撞到 error 帧才
			// 组装请求上下文做判定）。
			// errFrame：上游 error 帧原文（观察者旁路采集），用于流尾的账号处置。
			var errFrame string
			// Responses：把 chat chunk 写出包一层翻译器（显式转发 http.Flusher，
			// 见 upstream.NewResponsesWriter）。三个流式写入点一行不改。
			out := w
			var rw *upstream.ResponsesWriter
			if proto == protoResponses {
				rw = upstream.NewResponsesWriter(w, func(msg string) string {
					return h.hintOf(upstream.FrameKind(msg), msg, bareModel, reqHasImage, nil)
				})
				out = rw
			}
			// 标记修复：上游在没有 tools 的请求里会把工具调用吐成原生标记文本，
			// 这里在透传前还原成 delta.tool_calls（见 upstream/dsml.go）。
			// 第二个参数为 true = 名单为空时启用弱判定——tools 声明在链路上丢失是
			// 实测最常见的泄漏成因，只做严格判定等于对主场景不设防。
			repair := upstream.NewMarkupRepair(declaredTools, true)
			sErr := upstream.StreamHint(out, stats, upstream.FrameHintFunc(func() upstream.HintContext {
				return h.hintContext(bareModel, reqHasImage)
			}), upstream.WithErrorFrameObserver(func(payload string) {
				errFrame = payload
				if rw != nil {
					rw.ObserveErrorFrame(payload)
				}
			}),
				upstream.WithMarkupRepair(repair))
			switch {
			case upstream.IsEmptyStreamError(sErr):
				// 上游 200 但空流（0 有效帧）：StreamHint 已写 error 帧 + [DONE]
				// 兜底（HTTP 头已发出只能 200），但这是上游缺陷不是成功——日志/
				// 状态收敛到 502 观测，与非流式 Aggregate 空流→502 upstream_parse
				// 同语义（此前 `_ =` 吞错把失败流记成 200，运维看到假成功）。
				// 只认 IsEmptyStreamError：客户端断连的写失败不误标（人已走，
				// 502 观测没有意义）。
				st.status = http.StatusBadGateway
				st.outcome = reqlog.OutcomeStreamError
				setChatStatError(st, "empty_upstream_stream", "upstream returned 200 but no SSE frames")
				log.Printf("WARN: [server] stream acct=%s model=%s: empty upstream stream (200+0 frames)", logfmt.Label(acct.UID, acct.Nickname), bareModel)
			case errFrame != "":
				// 上游以 error 帧报错（6004 限流 / 内容拦截 / 审核）：按帧内容分类并
				// 处置账号——**不记成功、不清 11102 负缓存、不绑粘性**。此前这些动作
				// 在流开始前就做了，于是一个正在限流的号被当成健康号，粘性还会把
				// 整个会话钉在它身上，后续每轮都失败。
				kind := upstream.FrameKind(errFrame)
				h.applyErrorPolicy(acct.UID, kind, errFrame, bareModel, nil)
				st.status = http.StatusServiceUnavailable
				st.outcome = reqlog.OutcomeStreamError
				setChatStatError(st, kind.String(), errFrame)
				log.Printf("WARN: [server] stream acct=%s model=%s: upstream error frame kind=%s payload=%s",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(errFrame, 200))
			case sErr != nil:
				// 客户端写失败（断连）：上游帧无恙，账号健康——账号侧照常记成功
				// （与 default 同语义），请求日志归为 Interrupted（人已走，未完成）。
				st.outcome = reqlog.OutcomeInterrupted
				clearChatStatError(st)
				h.cfg.Pool.NoteSuccess(acct.UID)
				h.cfg.Pool.BlockModelClear(acct.UID, bareModel)
				if sessKey != "" && h.cfg.Session != nil {
					h.cfg.Session.Bind(stickySessKey, acct.Key())
				}
			default:
				// 真成功：这一跳读完且上游没有报错，才记成功并让粘性跟上。
				st.outcome = reqlog.OutcomeSuccess
				clearChatStatError(st)
				h.cfg.Pool.NoteSuccess(acct.UID)
				// 11102 负缓存清命：该账号该模型实测成功，立即解除避让（不必等 TTL 到期）。
				// BlockModelClear 按 "11102" reason 前缀识别，只清 11102 条目、不碰 6004 独立冷却。
				h.cfg.Pool.BlockModelClear(acct.UID, bareModel)
				// 粘性跟随最终成功号：本轮成功的账号成为该会话的粘性绑定（覆盖旧绑定）。
				// 若 sticky 号失败、轮换到别的号成功，这里把会话重绑到新号，多轮对话下一跳不再随机抽。
				if sessKey != "" && h.cfg.Session != nil {
					h.cfg.Session.Bind(stickySessKey, acct.Key())
				}
			}
			credit, hasCredit := stats.Credit()
			if hit, miss, ok := stats.CacheTokens(); ok {
				st.cacheHit, st.cacheMiss, st.hasCache = hit, miss, true
			}
			recordAttempt(acct.UID, stats.Usage(), credit, hasCredit, attemptStarted, stats.TTFB())
			// WARN 信号放 recordAttempt 之后：st.promptTokens 此时才是本次的观测值。
			if st.hasCache {
				cacheMissWarn.noteCacheTokens(bareModel, st.promptTokens, st.cacheHit, st.cacheMiss)
			}
			if n := repair.Converted(); n > 0 {
				// 修复命中：上游本来会把工具调用吐成正文标记，这里已还原成 tool_calls。
				// 打一行便于运维确认「这次不再空转」以及统计发生率。
				log.Printf("INFO: [server] stream acct=%s model=%s: repaired %d native tool call(s) from assistant text (tool names known=%d)",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, n, len(declaredTools))
			} else if m := repair.Seen(); m > 0 {
				// 识别到标记却没还原：说明判定没过（工具名不合规 / 块内夹带正文 /
				// 参数畸形）。单独记一行，排障时能一眼区分「没识别到」与「识别到但拒绝」。
				log.Printf("WARN: [server] stream acct=%s model=%s: saw %d native tool call block(s) but repaired none (tool names known=%d)",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, m, len(declaredTools))
			}
			st.ttfb = stats.TTFB()
			// usage 缺失时保留 chatStat.toks 的 -1 哨兵（观测缺失 → 显示 "-"），
			// 不写入零值——否则「没观测到 usage」被伪造成「测得 0 token」，
			// 与非流式走 completionTokens 返回 -1 的口径不一致。
			if toks, hasUsage := stats.Tokens(); hasUsage {
				st.toks = toks
			}
			// 成本账本：末帧 usage 带 credit 与 token 总数时记录实测单价，
			// 供下次选号把免费/便宜的号排在前面。
			if hasCredit {
				st.credit = credit
				st.hasCredit = true
				if total, tok := stats.TotalTokens(); tok && total > 0 {
					h.cfg.Pool.NoteModelCost(acct.UID, bareModel, credit, total)
				}
			}
			rc.Close()
			return
		}
		resp, err := upstream.Aggregate(rc)
		rc.Close()
		if err != nil {
			recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
			// 上游流解析失败：客户端还没看到任何输出，回 502 并告知原因。
			chatErr(w, proto, http.StatusBadGateway, "upstream_parse", err.Error(), "")
			st.status = http.StatusBadGateway
			st.outcome = reqlog.OutcomeHTTPError
			setChatStatError(st, "upstream_parse", err.Error())
			return
		}
		// 标记修复（非流式）：把正文里的原生工具调用标记还原成 message.tool_calls。
		// 只在「没有结构化 tool_calls」且「finish_reason 为 stop」时生效（见 dsml.go）；
		// 名单为空时走弱判定（tools 声明在中转环节丢失是常态）。
		mrepair := upstream.RepairAggregatedResponse(resp, declaredTools, true)
		if n := mrepair.Converted(); n > 0 {
			log.Printf("INFO: [server] non-stream model=%s: repaired %d native tool call(s) from assistant text (tool names known=%d)",
				bareModel, n, len(declaredTools))
		} else if m := mrepair.Seen(); m > 0 {
			log.Printf("WARN: [server] non-stream model=%s: saw %d native tool call block(s) but repaired none (tool names known=%d)",
				bareModel, m, len(declaredTools))
		}
		credit, total, hasCredit := usageCreditTotal(resp)
		if usage, ok := resp["usage"].(map[string]any); ok {
			if hit, miss, okC := cacheTokensFromUsage(usage); okC {
				st.cacheHit, st.cacheMiss, st.hasCache = hit, miss, true
			}
		}
		recordAttempt(acct.UID, usageDeltaFromResponse(resp), credit, hasCredit, attemptStarted, 0)
		if st.hasCache {
			cacheMissWarn.noteCacheTokens(bareModel, st.promptTokens, st.cacheHit, st.cacheMiss)
		}
		if proto == protoResponses {
			resp = chatCompletionToResponse(resp)
		}
		writeJSON(w, http.StatusOK, resp)
		st.status = http.StatusOK
		st.outcome = reqlog.OutcomeSuccess
		clearChatStatError(st)
		st.toks = completionTokens(resp)
		// 非流式同理：聚合成功（无 error 帧、非空流）才算这一跳成功，事后才记成功/绑粘性。
		h.cfg.Pool.NoteSuccess(acct.UID)
		h.cfg.Pool.BlockModelClear(acct.UID, bareModel)
		if sessKey != "" && h.cfg.Session != nil {
			h.cfg.Session.Bind(stickySessKey, acct.Key())
		}
		// 成本账本（非流式）：从聚合响应的 usage 取 credit 与 token 总数。
		if hasCredit {
			st.credit = credit
			st.hasCredit = true
			h.cfg.Pool.NoteModelCost(acct.UID, bareModel, credit, total)
		}
		return
	}
	// 末端错误透传（error-passthrough）：上游返回的错误原样透传，不再规范化成固定文案。
	// 上游返回（*upstream.Error）→ error.message 装**上游 body 原文**（code/msg/
	// requestId 原样保留）。HTTP 状态码按 OpenAI 兼容口径映射类别：ErrSoftRate → 429
	// （限流语义、客户端应等待重试），其余保持 503。本地调度类错误（无可用账号/
	// 传输层抖动/非上游返回的 lastErr）→ 保留自有文案 no_healthy_account（本地错误
	// 没有上游原文可透传，不编造）。
	status := http.StatusServiceUnavailable
	code := "no_healthy_account"
	msg := "all accounts are temporarily unavailable, please retry later"
	// 上游超时：轮转已在传输层分支止损（见 isUpstreamTimeout），这里给一条**能区分**
	// 的文案，别混进"没有可用账号"——两者的排查方向完全不同。
	if errors.Is(lastErr, errUpstreamTimeout) {
		code = "upstream_timeout"
		msg = "upstream timed out: rotation stopped (another account would hit the same slow upstream), please retry later"
	}
	// gateway_hint（末端透传）：上游错误按 Kind + 原文 + 请求形态判定；本地调度类
	// 错误（无上游原文）固定 no_healthy_account hint。
	hint := upstream.NoHealthyAccountHint()
	// upstreamMsgPassed 记录 error.message 是否已被上游原文占据：模型级阻塞分支
	// 据此决定要不要覆盖 msg（上游原文优先，含 requestId）。
	upstreamMsgPassed := false
	var ue *upstream.Error
	if errors.As(lastErr, &ue) {
		hint = h.hintOf(ue.Kind, ue.Msg, bareModel, reqHasImage, ue)
		switch ue.Kind {
		case upstream.ErrSoftRate:
			status = http.StatusTooManyRequests
			code = "rate_limit_exceeded"
			msg = "rate limited: all accounts are cooling down, please wait a moment and try again"
			// 用户侧可操作指引：报出本域账号级软冷却的最近解禁时刻，并明确
			// 「等待解禁后重试（无需重新登录）」——限流是临时状态，重登无效。
			// 只补 gateway_hint，不动 msg：上游原文（ue.Msg）在下方优先透传。
			if h.cfg.Pool != nil {
				if until := h.cfg.Pool.EarliestSoftCooldownUntil(realm); !until.IsZero() {
					hint += "; earliest rate-limit unlock at " + until.Format(time.RFC3339) +
						" — wait until unlock and retry (no re-login needed)"
				} else {
					hint += "; rate limited temporarily — wait and retry (no re-login needed)"
				}
			}
		case upstream.ErrWafBlock:
			if h.wafIP.active() {
				// IP 级拦截措辞（fail-fast 终止路径）：网关出口 IP 被 WAF 拦截、
				// 轮转已止损、窗口过后自动解除。客户端提前重试无意义（换号不换 IP）；
				// 有上游原文时原文优先（下方统一）。
				code = "waf_ip_blocked"
				msg = "waf ip-level block: upstream firewall is blocking the gateway IP, rotation stopped; retry after the block window expires"
			}
		case upstream.ErrUpstreamBusy:
			// 6021 queue.full 渠道级容量满载（防御路径：正常已在轮转循环内
			// fail-fast 拦截）。503 + 可重试语义——上游原文（下方统一透传）
			// 含 requestId，客户端按 SDK 退避重试即可。
			code = "upstream_busy"
			msg = "upstream capacity is full (queue.full); retry after a short wait"
		case upstream.ErrModelBlocked:
			// 11102「该后端无此模型」：上游原文（下方统一透传）已经写清了原因，但
			// code 此前停在默认的 no_healthy_account —— 那是"服务端过载"的语义，
			// 客户端据此会不断重试（#81 里就是 503 → 客户端自动重试 5 次），而真正
			// 该做的是换个模型。用 400 + 明确的 code 把不可重试的性质讲清楚。
			code = "model_unavailable"
			status = http.StatusBadRequest
		case upstream.ErrAuthRevoked:
			// 401 网关层鉴权失效（accessToken 会话被吊销）。轮转内已尝试 refresh +
			// 同号重试仍失败（或 refresh 失败）才到这里。用 401 + 明确 code 告诉客户端
			// 「这是账号凭证问题，不是服务端过载」，不再伪装成 503 误导重试方向。
			// 上游原文（APISIX 401 HTML / WWW-Authenticate）在下方统一透传。
			status = http.StatusUnauthorized
			code = "auth_revoked"
			msg = "upstream session revoked (invalid_token): re-login the account or switch credentials"
		}
		if s := strings.TrimSpace(ue.Msg); s != "" {
			// 上游原文优先：透传 code/msg/requestId，不拼接本地前缀。
			msg = s
			upstreamMsgPassed = true
		}
	}
	// 模型级阻塞覆盖上面的通用文案（放在最后 = 优先级最高）。
	//
	// 为什么能覆盖 code 而不丢信息：modelBlock.Reason 就是 BlockModelBackoff 存下的
	// 上游原因，已在 hint 里原样带出，所以覆盖 message 不会丢掉上游信息，反而补上
	// 了上游不会告诉客户端的两件事——「有几个号被挡」和「最早什么时候解封」。
	//
	// 用 400 而非 503：这是"你选的这个模型当前不可用"，不是"服务端暂时过载"。
	// 换号重试必然同样失败，客户端不该按可重试错误处理。
	if modelBlock.Blocked {
		code = "model_unavailable"
		// 有上游原文时保留它（含 requestId，用户要拿去向上游反馈），只把"有几个号
		// 被挡、最早何时解封"这类本地调度信息放进 gateway_hint。
		if !upstreamMsgPassed {
			msg = "model is unavailable on every account (per-model cooldown), try another model"
		}
		// 保留上面已写入的限流/上游 hint，再追加模型级阻塞信息（此前整段覆盖，
		// 会把 ErrSoftRate 分支刚补的解禁时刻+指引丢掉）。
		if hint != "" {
			hint += "; "
		}
		hint += fmt.Sprintf("model_blocked: %d account(s) cooling down this model", modelBlock.Count)
		if !modelBlock.Until.IsZero() {
			hint += "; earliest unblock at " + modelBlock.Until.Format(time.RFC3339)
		}
		if s := strings.TrimSpace(modelBlock.Reason); s != "" {
			hint += "; upstream: " + s
		}
		status = http.StatusBadRequest
	}
	chatErr(w, proto, status, code, msg, hint)
	st.status = status
	st.outcome = reqlog.OutcomeHTTPError
	if st.errorCode == "" {
		setChatStatError(st, code, msg)
	}
}

// tokensPerSecond 计算吐字速率（token/s），返回 (速率, 是否有意义)。
//
// 分母用「生成耗时」= 端到端耗时 - 首 token 等待（TTFB），不是端到端耗时。
//
// 为什么要减：不减的话，首 token 等待越长、报告速率被压得越低。同一模型换个
// 上游或网络，TTFB 从 0.3s 涨到 2s，速率能凭空掉一半——读起来像"模型变慢了"，
// 其实只是排队久了。issue #34 报的正是这个，维护者也确认「速率计算时并没有减去
// 首token到达时间」。
//
// ttfb<=0 表示没有观测：非流式回复天然没有「首个 data 帧」（日志里那一列记的是
// "-"）。此时不猜、不扣——凭空假定一个 TTFB 会把分母推向零、把速率抬成虚高，
// 比不扣更糟。只有真测到才扣。
//
// 同理，ttfb 不小于总耗时时（时钟粒度、或 TTFB 落在计时终点之后）退回端到端耗时，
// 避免零/负分母。token 数为负哨兵值（-1 = 观测缺失）时返回 false。
//
// 扣除后不足 minGenWindow 也退回端到端（issue #127）：ttfb 量的是「首个 SSE 帧
// 到达」，当上游把整个响应攒到最后一次性下发（假流式/中间层攒批刷新——首帧与
// 末帧几乎同时到）时，total−ttfb 只剩几毫秒，拿它当分母会把几百 token 除成
// 上万 tok/s 的幻数。这种形态下「生成时长」根本不可测，诚实的分母只有端到端。
//
// 用量账本（handler）与控制台流水行（logging.go）都走这一个函数：两处各算一遍时
// 口径漂移过一次（流水行漏扣 TTFB、与面板数字对不上），共用是防再次分叉的唯一办法。
func tokensPerSecond(completionTokens int64, total, ttfb time.Duration) (float64, bool) {
	if completionTokens < 0 || total <= 0 {
		return 0, false
	}
	gen := total
	if ttfb > 0 {
		if g := total - ttfb; g >= minGenWindow {
			gen = g
		}
	}
	return float64(completionTokens) / gen.Seconds(), true
}

// minGenWindow 可信生成窗口的下限：扣除 TTFB 后剩余窗口不足该值即视为「生成
// 时长不可测」，退回端到端耗时（见 tokensPerSecond 注释，issue #127）。
// 真流式下首帧到末帧通常铺满剩余窗口，200ms 远低于正常生成时长，不影响真实
// 快速输出（如缓存命中后的爆发）被如实报告。
const minGenWindow = 200 * time.Millisecond

// promptTooLongMessage 11115 透传 message：上游 body 原文（含真实 token 数/
// 上限值/requestId，客户端自行排查）；空 body 兜底为可读分类短文案（不编造原文）。
func promptTooLongMessage(body string) string {
	if strings.TrimSpace(body) == "" {
		return "prompt is too long"
	}
	return body
}

// usageCreditTotal 从聚合响应取 usage.credit 与 total_tokens（成本台账非流式入口）。
// 任一字段缺失/非法 → ok=false（不记录）。
func usageCreditTotal(resp map[string]any) (credit float64, total int, ok bool) {
	usage, _ := resp["usage"].(map[string]any)
	if usage == nil {
		return 0, 0, false
	}
	c, hasCredit := usageCreditFromMap(usage)
	t, hasTotal := usageInt64(usage, "total_tokens")
	if !hasCredit || !hasTotal || t <= 0 {
		return 0, 0, false
	}
	return c, int(t), true
}

// usageCreditFromMap 读取上游明确回传的单次扣费 credit。
// 缺失/非法 → false：调用方必须保留「未观测」语义，不能按余额差估算。
func usageCreditFromMap(usage map[string]any) (float64, bool) {
	return usageFloat64(usage, "credit")
}

// rotateBackoff 轮转间指数退避 + 抖动（WAF 403 修复 P0-2）：第 i 次轮转失败
// （continue 换号前）等待 backoffAfter(i)（500ms·2^i 封顶 8s，±25% 抖动），
// ctx 取消（客户端断连/优雅停机）返回 false——调用方立即终止轮转（客户端已走，
// 换号重试无意义）。退避是「换号前歇一下」让上游频控窗口滑过；正常单号请求
// （首次成功）不经过本函数，零开销。
func rotateBackoff(i int, ctx context.Context) bool {
	d := backoffAfter(i)
	if d <= 0 {
		return ctx.Err() == nil
	}
	if !sleepCtx(ctx, d) {
		log.Printf("WARN: [server] rotate backoff aborted: ctx cancelled")
		return false
	}
	return true
}

// errUpstreamTimeout 上游超时的哨兵：末端出口据此给出与「没号可用」可区分的文案。
var errUpstreamTimeout = errors.New("upstream timeout")

// isUpstreamTimeout 判断这一跳的失败是否属于「上游超时 / 停滞」。超时不是账号的
// 问题，换号注定白换（同一份请求撞同一个慢上游），必须止损：不轮转、不罚号。
// 三态判定见传输层错误分支的注释。
func isUpstreamTimeout(err error, clientGone bool) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	return !clientGone && errors.Is(err, context.Canceled)
}

// applyErrorPolicy 按错误分类对账号施加冷却/禁用/熔断策略（最终版状态机）。
// kind 是唯一权威分类（来自 upstream.Classify / ChatStreamContext 的 *Error 信封），
// 此处不再按原始 status 二次判断。仅在 chatCompletions 轮转循环内调用：内容拦截
// 会立即 400 返回，其余种类 continue 换号（continue 前由 rotateBackoff 退避）。
//
// 十条路径，各司其职：
//   - ErrHardCredit → CooldownUntilTomorrow4AM：即时硬冷却到次日 04:00（等签到恢复）。
//   - ErrSoftRate → 优先对齐上游重置墙钟（带「将在 … 重置」时 6004 走模型级豁免、
//     非 6004 走账号级，均不指数堆加）；无重置时间才走有界退避。冷却时长优先采信
//     Retry-After 头（uerr.RetryAfter，body 文案墙钟之外的头形态来源）。
//   - ErrWafBlock → 账号级软冷却：**不 Disable**——WAF 403 是 IP/指纹维频控信号，
//     罚过即走、到期自愈。时长优先 Retry-After 头；缺失按 wafCooldownBase(60s)
//     起 · softStreak 指数、封顶 soft_rate_max 的既有 CooldownSoftRate 有界退避。
//     基数经 jitterDur 抖动（防多账号同相位冷却到期再聚团）。
//   - ErrNotFound → Cooldown(CoolSoft, notFoundCooldown 固定 60s)：短冷却防雪崩。
//   - ErrSessionDead → Disable：session 死亡，永久禁用（需人工重登）。
//   - ErrContentBlocked → 不罚账号；passthrough 首遇触发降级重试，最终仍拦则回 400。
//   - ErrBadParams → 不罚账号，且与 ErrPromptTooLong/ErrImageInvalid 同待遇：
//     调用方在轮转循环内即刻 400 透传原文终止（换号必然同样失败）。
//   - ErrPromptTooLong → 11115：请求的问题不是账号的问题。零动作（不冷却/不熔断/
//     不 NoteError、不喂连败），chatCompletions 已直接透传原文返回不轮转。
//   - ErrImageInvalid → 图片格式/数据无效：请求的问题不是账号的问题（同一 body
//     换任何号都会得到相同的解析错误）。零动作（不冷却/不熔断/不 NoteError、
//     不喂连败），chatCompletions 已直接透传原文返回不轮转。
//   - ErrModelBlocked → BlockModelBackoff：(账号, 模型) 11102/11158 负缓存避让。
//   - ErrServer → NoteError：喂单一连续失败计数器 fails + 累计错误 errTotal，
//     达到 breakerThreshold 触发熔断（指数退避）。
//   - 其他（default：ErrClient/ErrNone）→ 只换号不罚（防雪崩），不喂熔断；ErrClient
//     额外喂连败计数（NoteFailures，issue #114）：未知 4xx 连败 N 次临时出池。
//
// body 仅在 ErrSoftRate/ErrAccountFault 分支用于解析重置时间/分野；model 为请求
// 携带的模型名。uerr 是 ChatStreamContext 返回的分类信封（可携带 RetryAfter）；
// 零值/防御路径下为 nil，冷却时长回落既有计算。
func (h *Handler) applyErrorPolicy(uid string, kind upstream.ErrKind, body, model string, uerr *upstream.Error) {
	h.applyErrorPolicyFor(uid, kind, body, model, uerr, upstream.ChannelSOLO)
}

// applyErrorPolicyFor 按通道维度落实错误策略（DESIGN §6.6 第 ③ 点）。
// 只有一处与账号级不同：Trae Work 通道的 ErrHardCredit（work_credits 不足）只冷
// Work 出口（workUntil），不冷账号级 until —— SOLO 出口没撞限额，不该被连坐。
// 其余形态两条通道共用凭证与身份，一律按账号级处置（零回归）。
func (h *Handler) applyErrorPolicyFor(uid string, kind upstream.ErrKind, body, model string, uerr *upstream.Error, ch upstream.Channel) {
	if kind == upstream.ErrHardCredit && ch == upstream.ChannelWork {
		h.cfg.Pool.CooldownWorkUntilTomorrow4AM(uid, pool.TraeWorkCreditReason())
		return
	}
	switch kind {
	case upstream.ErrHardCredit:
		// 402 + 余额关键词即积分耗尽：同步冷却到次日 04:00（签到任务 09/21 点恢复），
		// 不需要异步核查（冗余）。立即换号。
		h.cfg.Pool.CooldownUntilTomorrow4AM(uid, "余额不足")
	case upstream.ErrSoftRate:
		// 统一对齐上游重置时间：只要 body 带「将在 … 重置」，无论业务 code 是
		// 6004 还是 11140 rate-limiting 等形态，都精确冷却到该墙钟、绝不指数堆加。
		//   - 模型级（6004）→ CooldownSoftForModel：写 modelCooldowns[model]，切模型豁免。
		//   - 账号级（非 6004）→ CooldownSoftRate：写账号级 until，不产生模型豁免。
		modelRateLimited := upstream.IsModelRateLimit(body)
		if resetAt, ok := upstream.ParseRateReset(body); ok {
			if modelRateLimited {
				h.cfg.Pool.CooldownSoftForModel(uid, h.softCooldown(), resetAt, model, "6004 model rate limit")
				return
			}
			h.cfg.Pool.CooldownSoftRate(uid, h.softCooldown(), resetAt, "429 rate limit")
			return
		}
		// body 无重置文案但带 Retry-After 头 → 冷却到该时刻（不做指数堆加）。
		// 头优先于「有界退避」，但低于 body 重置文案（文案是上游更权威的口径）。
		if uerr != nil && uerr.RetryAfter > 0 {
			h.cfg.Pool.CooldownSoftRate(uid, h.softCooldown(), time.Now().Add(uerr.RetryAfter), "429 rate limit (retry-after)")
			if modelRateLimited {
				h.cfg.Pool.RecordModelRateLimitAudit(uid, model, "6004 model rate limit (reset unknown)")
			}
			return
		}
		// 无重置时间 → 账号级有界退避（soft_rate 基数起、softStreak 翻倍、封顶
		// soft_rate_max；已在冷却中的兜底探测不翻倍）。基数取 h.softCooldown()
		// （热改优先），管理面板改 soft_rate 后立即生效。
		h.cfg.Pool.CooldownSoftRate(uid, h.softCooldown(), time.Time{}, "429 rate limit")
		if modelRateLimited {
			h.cfg.Pool.RecordModelRateLimitAudit(uid, model, "6004 model rate limit (reset unknown)")
		}
	case upstream.ErrWafBlock:
		// WAF 403（无业务信封拦截形态）。软冷却复用 CooldownSoftRate 家族：基数
		// wafCooldownBase（60s，抖动后落 [45s,75s]）、softStreak 指数升级、封顶
		// soft_rate_max、冷却中兜底探测不翻倍——全部继承既有语义。
		// Retry-After 头优先（WAF 拦截页可能带该头）。不 Disable。
		if uerr != nil && uerr.RetryAfter > 0 {
			h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Now().Add(uerr.RetryAfter), "waf 403 block (retry-after)")
			return
		}
		h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Time{}, "waf 403 block")
	case upstream.ErrSessionDead:
		h.cfg.Pool.Disable(uid, "12153 session dead")
	case upstream.ErrAuthRevoked:
		// 401 鉴权失效且 refresh 重试已耗尽（或 refresh 本身失败但未判 SessionDead）：
		// 软冷却换号，不永久禁用——这份 token 可能重登后恢复（区别于 12153 的终态）。
		// 若 refresh 失败被判 ErrSessionDead，则在 refresh 分支已 Disable，走不到这里。
		h.cfg.Pool.CooldownSoftRate(uid, h.softCooldown(), time.Time{}, "auth revoked 401 (refresh exhausted)")
	case upstream.ErrNotFound:
		// 404 短冷却（软冷却），防雪崩。固定 notFoundCooldown，不随 soft_rate 退避：
		// 偶发路径缺失不是限流信号，不该按限流惩罚升级。
		h.cfg.Pool.Cooldown(uid, pool.CoolSoft, notFoundCooldown, "upstream 404")
	case upstream.ErrAccountFault:
		// 账号级授权/配额故障按业务码分野（口径与 Classify 一致）：
		//   - 11140 + "request illegal" → 账号被上游限制（异常行为/风控）：硬禁用。
		//     解除只能由用户在 WorkBuddy 官方渠道申诉，重登无效（issue 1849 结论）。
		//   - 14017（trial not activated）→ register 未完成，补完 register 后可能自愈，
		//     **保持软冷却**（禁用会让用户补完 register 后仍无法用）。
		// 注意 11128 的 msg 同为 "request illegal"，但那是通道校验失败，已在
		// Classify 分流到 ErrChannelRefused，走不到这里。
		if upstream.IsAccountRestricted(body) {
			h.cfg.Pool.Disable(uid, "account restricted by upstream (11140 request illegal); appeal in WorkBuddy (submit feedback) to lift the restriction")
			return
		}
		h.cfg.Pool.Cooldown(uid, pool.CoolSoft, h.softCooldown(), "account fault (14017)")
	case upstream.ErrChannelRefused:
		// 11128 通道校验失败（上游判定请求可能不是官方客户端发出，displayMsg 就是
		// 「请求被拦截，请重新发送」）。账号本身健康——官方客户端可正常使用同一账号，
		// 这不是账号级故障，**不罚账号**（无冷却/熔断/NoteFailures）。与
		// ErrContentBlocked 同待遇，由轮转继续尝试（换号不改变通道指纹，若全池同错
		// 会把上游原文透传给客户端，提示排查客户端指纹）。
	case upstream.ErrServer:
		// 5xx 上游故障：Classify 已把 ≥500 判为 ErrServer，在此喂熔断计数（不再手写 status>=500）。
		h.cfg.Pool.NoteError(uid)
	case upstream.ErrContentBlocked:
		// 内容策略拦截（误报）：内容问题非账号问题，不罚账号（无冷却/熔断/NoteError）。
		// passthrough 模式由 chatCompletions 内降级重试处理；custom 模式本不会到此分支。
	case upstream.ErrPromptTooLong:
		// 11115「prompt is too long」：请求的问题不是账号的问题（同一 body 换任何
		// 号都超限）。零动作（不冷却/不熔断/不 NoteError，同 ErrContentBlocked 待遇），
		// chatCompletions 已直接透传原文返回不轮转——该分支只为文档完备。
	case upstream.ErrImageInvalid:
		// 图片格式/数据无效：请求的问题不是账号的问题（同一 body 换任何号都会
		// 得到相同解析错误）。零动作，chatCompletions 已 fail-fast 透传。
	case upstream.ErrBadParams:
		// 请求体解析失败（400 + Unmarshal chat params failed / 11101）：发给上游的 body
		// 有问题（网关侧不再截断，均为客户端畸形 JSON）。换了账号照样 400，
		// 不罚账号（无冷却/熔断/NoteError，同 ErrContentBlocked 待遇）；chatCompletions
		// 已 fail-fast 400 透传原文、终止轮转——「换号可能有不同模型权限」属 11102
		// （ErrModelBlocked）的分类域，与本类无关。
	case upstream.ErrUpstreamBusy:
		// 6021「queue.full.title」渠道级容量满载：账号余额健康、未限流、session 未死，
		// 换号也撞同一堵墙。零动作（不冷却/不熔断/不 NoteError/不喂连败，同
		// ErrContentBlocked 待遇）；chatCompletions 已 fail-fast 503 透传原文、
		// 终止轮转——该分支只为文档完备。
	case upstream.ErrModelBlocked:
		// 11102「该后端无此模型」/11158「该账号类型无此模型权限」：
		// (账号, 模型) 负缓存避让。复用 modelCooldowns 机制（与 6004 同域），
		// 选号侧 healthyForModel 对该账号自动避开该模型。
		// 立即换号（本轮 continue），该账号该模型冷却，下次选号避开。
		h.cfg.Pool.BlockModelBackoff(uid, model, upstream.ModelBlockReasonFor(body))
	default:
		// 其余（ErrClient/ErrNone）：只换号不罚（防雪崩），不喂熔断。
		// ErrClient（未知 4xx）喂连败计数（issue #114）：连续 N 次该形态失败 →
		// 账号临时出池（NoteFailures 达阈降权），单次/偶发不罚（不误伤）。ErrNone
		// 到这里属防御路径（status>=400 但分类成功），语义不明不喂。
		if kind == upstream.ErrClient {
			h.cfg.Pool.NoteFailures(uid)
		}
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "api_error",
			"code":    code,
		},
	})
}

// wafCooldownBase WAF 403 软冷却基数（建议 60s 起；抖动 ±25% 后落 [45s,75s]，
// 实际进入 CooldownSoftRate 后再按 softStreak 指数、封顶 soft_rate_max）。
// 与 SoftCooldown 分流的原因：WAF 403 是 IP/指纹维频控，信号比 429「账号级限流」轻
// （账号本身健康），但比 404 重（带粘性会连环）；60s 级的快速避让已足够让频控窗口
// 滑过。抖动复用 backoff.go jitterDur（单一来源）。
const wafCooldownBase = 60 * time.Second

// writeOpenAIErrorHint 同 writeOpenAIError，另在 error 对象上附加
// error.gateway_hint（hint 为空串时不带字段——未覆盖形态不编造）。
// message 仍是上游原文透传（hint 只做并列补充，绝不替换/包装 message）。
func writeOpenAIErrorHint(w http.ResponseWriter, status int, code, msg, hint string) {
	if hint == "" {
		writeOpenAIError(w, status, code, msg)
		return
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message":      msg,
			"type":         "api_error",
			"code":         code,
			"gateway_hint": hint,
		},
	})
}

// hasImagePart 报告聊天请求体是否携带多模态 image_url part（OpenAI 兼容形态
// messages[].content[] {type:"image_url"}）。畸形/其他形态一律 false（hint 侧
// 宁缺勿滥：判不出带图就不给「模型不支持图片」指向）。
func hasImagePart(body []byte) bool {
	var peek struct {
		Messages []struct {
			Content []struct {
				Type string `json:"type"`
			} `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &peek) != nil {
		return false
	}
	for _, m := range peek.Messages {
		for _, p := range m.Content {
			if p.Type == "image_url" {
				return true
			}
		}
	}
	return false
}

// hintContext 组装 chatCompletions 的 gateway_hint 判定上下文：请求裸模型名 +
// 是否带图 + 模型目录 supports_images 声明（目录未收录 → ModelInCatalog=false，
// 不做「不支持」判定，防查不到误判）。仅错误路径调用（成功请求零开销）。
//
// 目录查询只读既有缓存快照（cachedModelsSnapshot），**不触发上游拉取**：错误路径
// 加一次 FetchModels 网络调用既拖慢错误响应、又污染上游调用语义（错误风暴时放大
// 请求量——与 WAF IP fail-fast 的「不放大请求量」哲学相悖）。缓存冷（最近 10min 未
// 拉过）→ ModelInCatalog=false，11133 退中性 hint（宁缺勿滥，不编造能力事实）。
func (h *Handler) hintContext(bareModel string, hasImage bool) upstream.HintContext {
	ctx := upstream.HintContext{Model: bareModel, HasImage: hasImage}
	if bareModel == "" {
		return ctx
	}
	for _, mi := range cachedModelsSnapshot() {
		if mi.ID == bareModel {
			ctx.ModelInCatalog = true
			ctx.ModelSupportsImages = mi.SupportsImages
			return ctx
		}
	}
	return ctx
}

// hintOf 末端错误透传的统一 hint 入口：kind + 上游原文 + 请求上下文 →
// gateway_hint 文案（upstream.GatewayHint 单一事实来源）。uerr 为 nil 时回落
// body 原文判定（防御路径）。transport 层错误（lastErr 非 *upstream.Error 且
// 上游没回 body）→ 无 hint（不编造）。
func (h *Handler) hintOf(kind upstream.ErrKind, body, bareModel string, hasImage bool, uerr *upstream.Error) string {
	msg := body
	if uerr != nil && uerr.Msg != "" {
		msg = uerr.Msg
	}
	return upstream.GatewayHint(kind, msg, h.hintContext(bareModel, hasImage))
}

// personaLatchInput 取门锁判定用的用户输入。
//
// 只认「最后一条 user 消息」的纯文本，口径与 session.TurnKey 一致：
// 首条 user 在整个会话内不变，会把不同轮并进同一判定；取最后一条才对齐"这一轮
// 用户说了什么"。多模态 parts 只拼 text，纯图片请求不参与判定。
//
// 无 user 消息 / 该消息无文本 → ok=false（调用方跳过判定，不伪造输入）。
func personaLatchInput(body []byte) (string, bool) {
	if len(body) == 0 {
		return "", false
	}
	var obj struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &obj); err != nil {
		return "", false
	}
	for i := len(obj.Messages) - 1; i >= 0; i-- {
		if obj.Messages[i].Role != "user" {
			continue
		}
		return latchContentText(obj.Messages[i].Content), true
	}
	return "", false
}

// latchDebugLog 门锁判定调试快照：仅 WB2A_LATCH_DEBUG=1 时输出（生产零开销）。
//
// 用途：排查"我发的 content 明明就是 冷咖啡，却不短路返回激活页"。实战中
// 见到的根因有两类，日志把两类都摊开：
//  1. 客户端/中间层把原文包了一层，最后一条 user 消息根本不是裸激活词——
//     例如 agent 框架把激活词塞进 "Generate the session title ..." 的 JSON，
//     或在其后追加 <system-reminder> 技能目录；门锁只认「整条等于激活词」，
//     于是判不等、请求落到上游、返回一个普通回答，看上去像"激活词没生效"。
//  2. 输入混入 TrimSpace 去不掉的非打印字符（零宽空格 U+200B、BOM U+FEFF、
//     行/段分隔符 U+2028/U+2029）——MatchWholeTrimmed 只去 Unicode 空白，
//     残留一个零宽字符就会整句判不等。
//
// 这里把提取到的原文逐 rune 打 %U，让不可见字符与包装痕迹都现形。
func (h *Handler) latchDebugLog(body []byte) {
	if os.Getenv("WB2A_LATCH_DEBUG") != "1" {
		return
	}
	if h.cfg.PersonaLatch == nil {
		log.Print("[latch-debug] PersonaLatch == nil（门锁未加载：检查 prompt.persona_enabled / prompt.persona / 同名 .json）")
		return
	}
	log.Printf("[latch-debug] PersonaLatch words=%v", h.cfg.PersonaLatch.Words)
	hit, ok := personaLatchInput(body)
	if !ok {
		log.Print("[latch-debug] 未提取到 user 文本（无 user 消息，或 content 非文本/纯图片）")
		return
	}
	log.Printf("[latch-debug] raw(len=%d): %s", len(hit), runeHex(hit))
	trimmed := strings.TrimSpace(hit)
	log.Printf("[latch-debug] trimmed(len=%d): %s  match=%v", len(trimmed), runeHex(trimmed), h.cfg.PersonaLatch.MatchWholeTrimmed(hit))
}

// runeHex 把字符串逐 rune 转成 U+XXXX 序列，便于肉眼识别零宽/不可见字符。
func runeHex(s string) string {
	if s == "" {
		return "(empty)"
	}
	var b strings.Builder
	for _, r := range s {
		fmt.Fprintf(&b, "U+%04X ", r)
	}
	return strings.TrimSpace(b.String())
}

// latchContentText 取 content 文本：字符串直返，数组形态拼接各 part 的 text。
// 与 session 包的 contentText 同逻辑，但那是未导出函数，为一行逻辑去改
// session 的导出面不值得，这里本地实现一份。
func latchContentText(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	if s[0] == '"' {
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return ""
		}
		return str
	}
	if s[0] != '[' {
		return ""
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

// servePersonaLatch 写出门锁激活页：逐字返回 json 里的 reply，不打上游。
//
// 流式与非流式都要能接——客户端按自己的 stream 标志收，格式不对直接解析失败。
// usage 刻意不伪造：门锁不消耗上游 token，写 0 会被成本账本读成"这一跳零成本"，
// 缺失则保持"未上报"语义，下游对缺 usage 已有成熟处理。
func (h *Handler) servePersonaLatch(w http.ResponseWriter, proto protocol, stream bool, model string, st *chatStat) {
	text := h.cfg.PersonaLatch.Reply
	obj := latchCompletion(model, text)
	if !stream {
		if proto == protoResponses {
			obj = chatCompletionToResponse(obj)
		}
		writeJSON(w, http.StatusOK, obj)
		st.status = http.StatusOK
		st.outcome = reqlog.OutcomeSuccess
		clearChatStatError(st)
		return
	}
	// 流式手写一个最小 SSE，不复用 upstream.StreamHint——那是为转发上游字节流
	// 设计的（hint 判定 / 标记修复 / 统计读取器），门锁这里没有上游可读。
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	if proto == protoResponses {
		writeLatchResponsesSSE(w, obj)
	} else {
		// 标准 chat 流式形态：正文必须走 delta.content（分块），不能第一帧就塞
		// 完整 message.content——严格流式客户端只累加 delta.content，第一帧如果
		// 是 message 形态（content 在 message.content 里），聚合结果为空，报
		// "completed response with no content"。对齐 upstream 实发：先一帧空
		// delta（带 role），再一帧带内容的 delta，最后 finish_reason=stop + [DONE]。
		writeSSEFrame(w, map[string]any{
			"id": obj["id"], "object": "chat.completion.chunk",
			"created": obj["created"], "model": model,
			"choices": []any{map[string]any{
				"index": 0, "delta": map[string]any{"role": "assistant", "content": ""},
			}},
		})
		writeSSEFrame(w, map[string]any{
			"id": obj["id"], "object": "chat.completion.chunk",
			"created": obj["created"], "model": model,
			"choices": []any{map[string]any{
				"index": 0, "delta": map[string]any{"content": text},
			}},
		})
		writeSSEFrame(w, map[string]any{
			"id": obj["id"], "object": "chat.completion.chunk",
			"created": obj["created"], "model": model,
			"choices": []any{map[string]any{
				"index": 0, "delta": map[string]any{}, "finish_reason": "stop",
			}},
		})
		io.WriteString(w, "data: [DONE]\n\n")
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	st.status = http.StatusOK
	st.outcome = reqlog.OutcomeSuccess
	clearChatStatError(st)
}

// latchCompletion 门锁用的单候选 completion 对象。没有上游响应可取，
// id/created 现造；choices 只有一个 finish_reason=stop。
func latchCompletion(model, text string) map[string]any {
	return map[string]any{
		"id":      "chatcmpl-latch-" + strconv.FormatInt(time.Now().UnixNano(), 10),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": text},
			"finish_reason": "stop",
		}},
	}
}

// writeLatchResponsesSSE 按 Responses 协议写出门锁内容。
//
// 事件名与顺序对齐 internal/upstream/responses_stream.go 的真实输出——少发
// 任何一段都会让严格客户端卡在等待，所以这里完整走完 created → completed。
func writeLatchResponsesSSE(w http.ResponseWriter, obj map[string]any) {
	msg := obj["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	text, _ := msg["content"].(string)

	respID := "resp_" + strings.TrimPrefix(obj["id"].(string), "chatcmpl-")
	base := func(status string) map[string]any {
		return map[string]any{"id": respID, "object": "response", "status": status}
	}
	seq := int64(0)
	emit := func(event string, data map[string]any) {
		seq++
		// type 必须写进 data：真实上游 ResponsesWriter.emit 同样带 "type": typ，
		// 严格客户端（Codex 等）按 data.type 分发事件而不是 event: 行——缺它则
		// 连 response.completed 都认不出，报 "stream closed before response.completed"。
		data["type"] = event
		data["sequence_number"] = seq
		payload, _ := json.Marshal(data)
		io.WriteString(w, "event: "+event+"\n")
		io.WriteString(w, "data: "+string(payload)+"\n\n")
	}

	emit("response.created", map[string]any{"response": base("in_progress")})
	emit("response.in_progress", map[string]any{"response": base("in_progress")})
	emit("response.output_item.added", map[string]any{
		"output_index": 0,
		"item": map[string]any{
			"id": "msg_latch", "type": "message", "status": "in_progress",
			"role": "assistant", "content": []any{},
		},
	})
	emit("response.content_part.added", map[string]any{
		"item_id": "msg_latch", "output_index": 0, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
	})
	emit("response.output_text.delta", map[string]any{
		"item_id": "msg_latch", "output_index": 0, "content_index": 0, "delta": text,
	})
	emit("response.output_text.done", map[string]any{
		"item_id": "msg_latch", "output_index": 0, "content_index": 0, "text": text,
	})
	part := map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
	emit("response.content_part.done", map[string]any{
		"item_id": "msg_latch", "output_index": 0, "content_index": 0, "part": part,
	})
	done := map[string]any{
		"id": "msg_latch", "type": "message", "status": "completed",
		"role": "assistant", "content": []any{part},
	}
	emit("response.output_item.done", map[string]any{"output_index": 0, "item": done})
	completed := base("completed")
	completed["output"] = []any{done}
	completed["created_at"] = obj["created"]
	emit("response.completed", map[string]any{"response": completed})
}

// writeSSEFrame 写一个 data 帧并 flush（门锁内容短，写完即推）。
func writeSSEFrame(w http.ResponseWriter, obj map[string]any) {
	payload, err := json.Marshal(obj)
	if err != nil {
		return
	}
	io.WriteString(w, "data: "+string(payload)+"\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
