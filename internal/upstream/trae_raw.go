// trae_raw.go TRAE raw_chat v2 对话端点与多通道模型目录。
//
// 实测（2026-12-22，双账号）与 Ebony-Vinyl/dsh-our-free-model 对照：
//   - 旧端点 /api/agent/v3/llm_utils_chat（0.1.52）在任何设备头形态下均返回
//     HTTP 200 + SSE code=4011（伪装成限流）；
//   - 新端点 /api/ide/v2/llm_raw_chat（3.4.28 / 20261130）要求：
//     1) 15 位数字 X-Device-Id + 64 位小写 hex X-Machine-Id（见 trae_identity.go）；
//     2) X-Plugin-Channel=desktop、X-App-Function/X-Ide-Function=模型所属通道、
//     X-Request-Id / X-Custom-Trace-Id / X-Flow-Traceparent 追踪头；
//     3) body 除 function/config_name/model 外，还必须有 model_name=<config>__dev、
//     config_source=1、session_id 与 conversation_id，否则返回 3003 all models failed。
//
// 模型所属通道与 __dev 内部模型名从 batch_get_detail_param（22 个 function）拉取，
// 按账号指纹缓存；目录不可用时回落到 solo_work_lite + <model>__dev，并有短负缓存防雪崩。
package upstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

const (
	// TraeEpRawChat raw_chat v2 对话端点（当前 SOLO 主通道）。
	TraeEpRawChat = "/api/ide/v2/llm_raw_chat"
	// TraeEpBatchModels 多通道模型目录端点（真实 CN IDE 使用）。
	TraeEpBatchModels = "/api/ide/v1/batch_get_detail_param"

	traeRawIdeVersion     = "3.4.28"
	traeRawIdeVersionCode = "20261130"
	// traeRawDefaultChannel 目录不可用时的兜底对话通道。
	traeRawDefaultChannel = "solo_work_lite"
	// traeRawFallbackModel "Auto" 伪模型落到 raw_chat v2 时的默认真实模型。
	traeRawFallbackModel = "glm-5.3"

	traeRawCatalogTTL    = 5 * time.Minute
	traeRawCatalogNegTTL = 30 * time.Second
)

// traeRawBatchFunctions 与真实 CN IDE 一致：22 个 function 一次拉取，
// 只传聊天通道会导致非聊天通道条目位置错乱（dsh-our-free-model trae-auth.ts:860）。
var traeRawBatchFunctions = []string{
	"ui_builder_v2", "solo_coder", "chat_v3", "solo_builder",
	"builder_v3", "builder", "chat", "inline_chat", "git_ai",
	"custom_agent_generation", "utils", "code_reviewer",
	"code_review_summary", "solo_agent", "solo_agent_remote",
	"solo_work_remote", "solo_agent_lite", "solo_work_lite",
	"solo_design_lite", "solo_design_remote", "multimodal",
	"system_diagnosis",
}

// traeRawChannelPriority 可调用通道白名单，下标越小优先级越高。
// 对照 dsh-our-free-model trae-product.ts 的 TRAE_CHANNELS（实测白名单）。
var traeRawChannelPriority = []string{
	"solo_agent", "solo_work_lite", "solo_agent_remote", "solo_work_remote",
	"solo_agent_lite", "chat_v3", "builder_v3", "solo_coder",
	"solo_design_lite", "solo_design_remote", "git_ai", "code_reviewer",
	"code_review_summary", "multimodal", "system_diagnosis",
}

func traeRawChannelRank(channel string) int {
	for i, c := range traeRawChannelPriority {
		if c == channel {
			return i
		}
	}
	return -1
}

// traeRawRoute 一个 config_name 对应的对话通道与上游内部模型名。
type traeRawRoute struct {
	Function  string
	ModelName string // model_detail_list 中 __dev 结尾的 model_name
}

type traeRawCatalogEntry struct {
	routes    map[string]traeRawRoute
	fetchedAt time.Time
	negative  bool // 目录拉取失败：短 TTL 内不再重复打上游
}

var traeRawCatalog = struct {
	sync.Mutex
	entries map[string]traeRawCatalogEntry
}{entries: make(map[string]traeRawCatalogEntry)}

// traeRawChatHeaders 设置 raw_chat v2 对话头。
// 复用 SOLO 的认证/版本/设备基础头，再覆盖新版协议版本、通道追踪与派生设备身份。
func traeRawChatHeaders(req *http.Request, a *auth.Auth, channel string) {
	traeSOLOHeadersWith(req, a, true, traeIdeVersion, traeIdeVersionCode)
	req.Header.Set("X-Ide-Version", traeRawIdeVersion)
	req.Header.Set("X-Ide-Version-Code", traeRawIdeVersionCode)
	req.Header.Set("X-App-Version-Code", traeRawIdeVersionCode)
	req.Header.Set("X-Plugin-Channel", "desktop")
	req.Header.Set("X-App-Function", channel)
	req.Header.Set("X-Ide-Function", channel)
	req.Header.Set("X-Request-Id", traeNewUUID())
	trace := make([]byte, 16)
	if _, err := rand.Read(trace); err == nil {
		traceHex := hex.EncodeToString(trace)
		span := make([]byte, 8)
		_, _ = rand.Read(span)
		req.Header.Set("X-Custom-Trace-Id", traceHex)
		req.Header.Set("X-Flow-Traceparent", "04-"+traceHex+"-"+hex.EncodeToString(span)+"-01")
	}
	if did := traeChatDeviceID(a); did != "" {
		req.Header.Set("X-Device-Id", did)
	}
	if mid := traeChatMachineID(a); mid != "" {
		req.Header.Set("X-Machine-Id", mid)
	}
}

// traeRawCatalogBody 构造 batch_get_detail_param 请求体。
func traeRawCatalogBody() []byte {
	raw, _ := json.Marshal(map[string]any{
		"functions":                 traeRawBatchFunctions,
		"agent_type":                "",
		"current_config_info":       map[string]any{"config_name": "", "is_custom_model": false},
		"mode_type":                 0,
		"access_type":               0,
		"ab_force_vids":             "",
		"ab_autotest_advanced_mode": 0,
		"show_custom_model":         true,
	})
	return raw
}

// traeRawParseCatalog 解析 batch_get_detail_param 响应。
// 同一 config_name 出现在多个通道时，按白名单优先级取更靠前者（且必须有 __dev 明细）。
func traeRawParseCatalog(raw []byte) (map[string]traeRawRoute, error) {
	var resp struct {
		FunctionConfigs []struct {
			Function       string `json:"function"`
			ConfigInfoList []struct {
				ConfigName   string `json:"config_name"`
				Usage        string `json:"usage"`
				ConfigSwitch *bool  `json:"config_switch"`
				Invisible    bool   `json:"is_invisible_to_user"`
				Display      struct {
					IsCustomModel bool `json:"is_custom_model"`
				} `json:"display_config"`
				ModelDetailList []struct {
					ModelName string `json:"model_name"`
				} `json:"model_detail_list"`
			} `json:"config_info_list"`
		} `json:"function_configs"`
		Data struct {
			FunctionConfigs []struct {
				Function       string `json:"function"`
				ConfigInfoList []struct {
					ConfigName   string `json:"config_name"`
					Usage        string `json:"usage"`
					ConfigSwitch *bool  `json:"config_switch"`
					Invisible    bool   `json:"is_invisible_to_user"`
					Display      struct {
						IsCustomModel bool `json:"is_custom_model"`
					} `json:"display_config"`
					ModelDetailList []struct {
						ModelName string `json:"model_name"`
					} `json:"model_detail_list"`
				} `json:"config_info_list"`
			} `json:"function_configs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode batch_get_detail_param: %w", err)
	}
	groups := resp.FunctionConfigs
	if len(groups) == 0 {
		groups = resp.Data.FunctionConfigs
	}
	routes := make(map[string]traeRawRoute)
	rankOf := map[string]int{}
	for _, g := range groups {
		rank := traeRawChannelRank(g.Function)
		if rank < 0 {
			continue
		}
		for _, cfg := range g.ConfigInfoList {
			name := strings.TrimSpace(cfg.ConfigName)
			if name == "" || strings.EqualFold(name, "auto") {
				continue
			}
			if cfg.Usage != "" && !strings.EqualFold(cfg.Usage, "chat_completion") {
				continue
			}
			if cfg.Invisible || cfg.Display.IsCustomModel || (cfg.ConfigSwitch != nil && !*cfg.ConfigSwitch) {
				continue
			}
			var devName string
			for _, d := range cfg.ModelDetailList {
				if strings.HasSuffix(strings.TrimSpace(d.ModelName), "__dev") {
					devName = strings.TrimSpace(d.ModelName)
					break
				}
			}
			if devName == "" {
				continue
			}
			if prev, ok := rankOf[name]; ok && prev <= rank {
				continue
			}
			routes[name] = traeRawRoute{Function: g.Function, ModelName: devName}
			rankOf[name] = rank
		}
	}
	if len(routes) == 0 {
		return nil, fmt.Errorf("batch_get_detail_param returned no callable raw_chat routes")
	}
	return routes, nil
}

// fetchTraeRawRoutes 从上游拉取多通道目录。
func (c *TraeClient) fetchTraeRawRoutes(ctx context.Context, a *auth.Auth) (map[string]traeRawRoute, error) {
	if a == nil || strings.TrimSpace(a.AccessTokenValue()) == "" {
		return nil, fmt.Errorf("missing Trae access token")
	}
	host := strings.TrimRight(c.AgentHost, "/")
	if host == "" {
		host = TraeAgentHost
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+TraeEpBatchModels, bytes.NewReader(traeRawCatalogBody()))
	if err != nil {
		return nil, err
	}
	traeModelHeaders(req, a)
	if did := traeChatDeviceID(a); did != "" {
		req.Header.Set("X-Device-Id", did)
	}
	if mid := traeChatMachineID(a); mid != "" {
		req.Header.Set("X-Machine-Id", mid)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("batch_get_detail_param: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("read batch_get_detail_param: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("batch_get_detail_param HTTP %d: %s", resp.StatusCode, truncateText(string(raw), 200))
	}
	return traeRawParseCatalog(raw)
}

// traeRawRouteFor 按账号读取 raw_chat 路由表（5 分钟缓存，失败短负缓存）。
func (c *TraeClient) traeRawRouteFor(ctx context.Context, a *auth.Auth, model string) (traeRawRoute, bool) {
	fp := traeAuthFingerprint(a)
	now := time.Now()
	traeRawCatalog.Lock()
	entry, ok := traeRawCatalog.entries[fp]
	ttl := traeRawCatalogTTL
	if entry.negative {
		ttl = traeRawCatalogNegTTL
	}
	if ok && now.Sub(entry.fetchedAt) < ttl {
		r, found := entry.routes[model]
		traeRawCatalog.Unlock()
		return r, found && !entry.negative
	}
	traeRawCatalog.Unlock()

	routes, err := c.fetchTraeRawRoutes(ctx, a)
	traeRawCatalog.Lock()
	if err != nil {
		// 失败保留旧的可用目录，只延后重试时间；无旧目录时写负缓存。
		if len(entry.routes) == 0 {
			traeRawCatalog.entries[fp] = traeRawCatalogEntry{fetchedAt: now, negative: true}
		} else {
			traeRawCatalog.entries[fp] = traeRawCatalogEntry{routes: entry.routes, fetchedAt: now}
		}
		traeRawCatalog.Unlock()
		return traeRawRoute{}, false
	}
	traeRawCatalog.entries[fp] = traeRawCatalogEntry{routes: routes, fetchedAt: now}
	r, found := routes[model]
	traeRawCatalog.Unlock()
	return r, found
}

// TraeInvalidateRawCatalog 清空账号的 raw_chat 路由缓存（目录失配 3003 时触发刷新）。
func TraeInvalidateRawCatalog(a *auth.Auth) {
	traeRawCatalog.Lock()
	delete(traeRawCatalog.entries, traeAuthFingerprint(a))
	traeRawCatalog.Unlock()
}

// TraePrepareRawBody 在 SOLO 改写基础上补齐 raw_chat v2 必需字段，返回请求体与对话通道。
// 目录命中时用目录声明的 function 与 __dev 模型名；未命中时回落默认通道与 <model>__dev。
func (c *TraeClient) TraePrepareRawBody(ctx context.Context, a *auth.Auth, src []byte) ([]byte, string) {
	out := TraePrepareBody(src)
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil || obj == nil {
		obj = map[string]any{}
	}
	model, _ := obj["config_name"].(string)
	if strings.TrimSpace(model) == "" {
		model, _ = obj["model"].(string)
	}
	if strings.EqualFold(strings.TrimSpace(model), "auto") || strings.TrimSpace(model) == "" {
		model = traeRawFallbackModel
	}
	route, ok := c.traeRawRouteFor(ctx, a, model)
	if !ok {
		base := model
		if idx := strings.Index(base, "__"); idx >= 0 {
			base = base[:idx]
		}
		route = traeRawRoute{Function: traeRawDefaultChannel, ModelName: base + "__dev"}
	}
	obj["function"] = route.Function
	obj["model_name"] = route.ModelName
	obj["config_source"] = 1
	if s, _ := obj["session_id"].(string); s == "" {
		obj["session_id"] = traeNewUUID()
	}
	if s, _ := obj["conversation_id"].(string); s == "" {
		obj["conversation_id"] = traeNewUUID()
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return out, route.Function
	}
	return raw, route.Function
}
