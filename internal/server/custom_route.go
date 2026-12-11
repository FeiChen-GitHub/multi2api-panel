// custom_route.go 自定义模型请求的完整路径：不选号、不占账号、不进窄池。
//
// 上游两种协议（chat / responses）× 入站两种形状（chat / responses）四种组合：
//   - chat 入站 + chat 上游：改写 model/effort 后直通，字节透传；
//   - chat 入站 + responses 上游：chat→responses 请求转换 + responses→chat 响应翻译；
//   - responses 入站 + chat 上游：入站已由 responsesRequestToChat 转成 chat，
//     回程用 upstream.ResponsesWriter 翻译（与 WB 路径同款）；
//   - responses 入站 + responses 上游：请求转 responses，响应原样透传。
package server

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/custom"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
	"github.com/linguo2625469/workbuddy2api-panel/internal/session"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
	"github.com/linguo2625469/workbuddy2api-panel/internal/usage"
)

const customMaxBody = 32 << 20

// customEmptyHint 上游 200 + 空响应体时的可操作提示。
// 台面下最常见两个成因：合并预算超限、chat 端点收到 Responses 专用 content part。
const customEmptyHint = "上游返回 200 但响应体为空。" +
	"常见原因：prompt_tokens + max_tokens 超过上游合并预算（本类上游约 133120），" +
	"或 chat 端点收到 input_text 等 Responses 专用 content 类型。" +
	"请调低客户端的 max_tokens / contextWindow 后重试。"

// customModelList 返回自定义模型条目（/v1/models 口径）。
func (h *Handler) customModelList() []map[string]any {
	if h.cfg.Custom == nil {
		return nil
	}
	snap := h.cfg.Custom.Snapshot()
	if snap == nil {
		return nil
	}
	hidden := h.loadLive().HiddenModels
	listed := snap.Models()
	out := make([]map[string]any, 0, len(listed))
	for _, m := range listed {
		full := custom.FullName(m.Name)
		if _, hide := hidden[full]; hide {
			continue
		}
		entry := map[string]any{
			"id":           full,
			"object":       "model",
			"created":      1753600000,
			"owned_by":     "custom",
			"name":         m.Name,
			"provider":     "custom",
			"realm":        "custom",
			"source":       "custom",
			"source_key":   m.ProviderID,
			"source_label": m.ProviderName,
			"upstream_id":  m.UpstreamID,
			"protocol":     string(m.Protocol),
		}
		if m.ContextLength > 0 {
			entry["context_length"] = m.ContextLength
		}
		if m.MaxOutputTokens > 0 {
			entry["max_output_tokens"] = m.MaxOutputTokens
		}
		if m.SupportsToolCall != nil {
			entry["supports_tool_call"] = *m.SupportsToolCall
		}
		if m.SupportsImages != nil {
			entry["supports_images"] = *m.SupportsImages
		}
		if m.SupportsReasoning != nil {
			entry["supports_reasoning"] = *m.SupportsReasoning
		}
		if m.CanDisableThinking {
			entry["can_disable_thinking"] = true
		}
		if len(m.Efforts) > 0 {
			entry["reasoning_supported_efforts"] = m.Efforts
			if m.DefaultEffort != "" {
				entry["reasoning_default_effort"] = m.DefaultEffort
			}
		}
		if len(m.Tags) > 0 {
			entry["tags"] = m.Tags
		}
		out = append(out, entry)
	}
	return out
}

// serveCustom 处理一个已解析为 custom:<名称> 的请求。st 由调用方创建并 defer done。
func (h *Handler) serveCustom(w http.ResponseWriter, r *http.Request, realm, name string, stream bool,
	body, rawBody []byte, proto protocol, st *chatStat) {

	fail := func(status int, code, msg string) {
		st.status = status
		st.outcome = reqlog.OutcomeHTTPError
		setChatStatError(st, code, msg)
		chatErr(w, proto, status, code, msg, "")
	}

	if h.cfg.Custom == nil || h.cfg.CustomClient == nil || h.cfg.CustomState == nil {
		fail(http.StatusServiceUnavailable, "custom_unavailable", "自定义模型通道未启用")
		return
	}
	snap := h.cfg.Custom.Snapshot()
	p, m, ok := snap.Lookup(name)
	if !ok {
		fail(http.StatusBadRequest, "model_unavailable",
			"model "+custom.FullName(name)+" 未在自定义连接中登记")
		return
	}
	if !p.EnabledNow() {
		fail(http.StatusServiceUnavailable, "provider_disabled", "自定义连接「"+p.Name+"」已停用")
		return
	}
	if _, hide := h.loadLive().HiddenModels[custom.FullName(name)]; hide {
		fail(http.StatusBadRequest, "model_unavailable",
			"model is hidden by gateway configuration, try another model")
		return
	}

	st.uid = p.ID
	st.nick = p.Name
	sessKey := session.ExtractKey(body)

	upBody, err := custom.BuildBody(p, m, body, stream)
	if err != nil {
		fail(http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	maxAttempts := 1
	if p.Auth.Type != "none" && len(p.Auth.Keys) > 1 && p.Retry.MaxAttempts > 1 {
		maxAttempts = p.Retry.MaxAttempts
	}

	tried := map[string]bool{}
	var lastMsg string
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if r.Context().Err() != nil {
			st.status = 499
			st.outcome = reqlog.OutcomeInterrupted
			return
		}
		key := h.cfg.CustomState.PickKeyExcept(p, sessKey, tried, time.Now())
		if p.Auth.Type != "none" && key == nil {
			fail(http.StatusServiceUnavailable, "custom_keys_exhausted",
				"自定义连接「"+p.Name+"」没有可用密钥（未配置或全部冷却中）")
			return
		}
		st.attempts = attempt
		if key != nil {
			tried[key.ID] = true
		}
		started := time.Now()
		resp, derr := h.cfg.CustomClient.Do(r.Context(), p, key, upBody, stream)
		if derr != nil {
			lastMsg = derr.Error()
			if key != nil {
				h.cfg.CustomState.MarkFailure(p.ID, key.ID, 30*time.Second, lastMsg, time.Now())
			}
			if attempt < maxAttempts {
				continue
			}
			fail(http.StatusServiceUnavailable, "custom_upstream_error", lastMsg)
			return
		}
		if resp.StatusCode >= 400 {
			rawErr := custom.ReadErrorBody(resp)
			lastMsg = custom.ErrorBodyMessage(rawErr)
			if lastMsg == "" {
				lastMsg = http.StatusText(resp.StatusCode)
			}
			if key != nil && retryableStatus(resp.StatusCode) {
				cd := custom.CooldownFor(resp.StatusCode, custom.RetryAfter(resp.Header), attempt-1)
				h.cfg.CustomState.MarkFailure(p.ID, key.ID, cd, lastMsg, time.Now())
			}
			if attempt < maxAttempts && retryableStatus(resp.StatusCode) {
				continue
			}
			code, status := customErrorShape(resp.StatusCode)
			fail(status, code, lastMsg)
			return
		}

		if key != nil {
			h.cfg.CustomState.MarkSuccess(p.ID, key.ID, time.Now())
		}
		st.status = http.StatusOK
		st.outcome = reqlog.OutcomeSuccess
		h.serveCustomSuccess(w, r, resp, p, m, name, stream, proto, st, started)
		return
	}
	// 理论上不可达（循环内每个分支都 return/continue）。
	fail(http.StatusServiceUnavailable, "custom_upstream_error", lastMsg)
}

func retryableStatus(code int) bool {
	return code == 401 || code == 403 || code == 429 || code >= 500
}

// customErrorShape 把上游状态码映射成网关错误码与对客户端的状态码。
func customErrorShape(upstreamStatus int) (code string, status int) {
	switch {
	case upstreamStatus == 401 || upstreamStatus == 403:
		return "custom_key_invalid", http.StatusBadGateway
	case upstreamStatus == 429:
		return "custom_rate_limited", http.StatusTooManyRequests
	case upstreamStatus == 404:
		return "model_unavailable", http.StatusBadRequest
	case upstreamStatus >= 500:
		return "custom_upstream_error", http.StatusBadGateway
	default:
		return "custom_bad_request", upstreamStatus
	}
}

func (h *Handler) serveCustomSuccess(w http.ResponseWriter, r *http.Request, resp *http.Response,
	p *custom.Provider, m *custom.ModelConfig, name string, stream bool, proto protocol,
	st *chatStat, started time.Time) {

	defer resp.Body.Close()
	full := custom.FullName(name)

	if stream {
		// 上游返回 200 但一个字节都没有时（合并预算超限、或 chat 端点收到
		// input_text 这类 Responses 专用 content part），主动报明确错误，
		// 不要把空流透传给客户端让它等 finish_reason。此时响应头尚未发出。
		// provider 级 empty_guard=false 可关闭，恢复"先发响应头再逐帧转发"。
		guardEmpty := p.Features.EmptyGuard == nil || *p.Features.EmptyGuard
		br := bufio.NewReaderSize(resp.Body, 4096)
		// 只有"干净地读到 EOF 且一个字节都没有"才判定为空响应；
		// 其它错误（上游超时、连接被取消）按中断处理，不误报成空体。
		if guardEmpty {
			if _, perr := br.Peek(1); perr != nil {
				if perr == io.EOF {
					st.status = http.StatusBadGateway
					st.outcome = reqlog.OutcomeHTTPError
					setChatStatError(st, "custom_upstream_empty", customEmptyHint)
					chatErr(w, proto, http.StatusBadGateway, "custom_upstream_empty", customEmptyHint, "")
					return
				}
				if r.Context().Err() != nil {
					st.status = 499
					st.outcome = reqlog.OutcomeInterrupted
					return
				}
				st.status = http.StatusBadGateway
				st.outcome = reqlog.OutcomeHTTPError
				setChatStatError(st, "custom_upstream_error", perr.Error())
				chatErr(w, proto, http.StatusBadGateway, "custom_upstream_error", perr.Error(), "")
				return
			}
		}
		setSSEHeaders(w)
		var u custom.Usage
		var err error
		switch {
		case p.Protocol == custom.ProtocolChat && proto == protoChat:
			var fl http.Flusher
			if f, ok := w.(http.Flusher); ok {
				fl = f
			}
			// chat 上游 + chat 客户端：补 reasoning_content 但保留 reasoning
			// （不破坏官方用 reasoning 的上游），并兜底补 finish_reason。
			u, err = custom.RelaySSE(w, fl, br, true, true, false)
		case p.Protocol == custom.ProtocolChat && proto == protoResponses:
			rw := upstream.NewResponsesWriter(w, nil)
			// ResponsesWriter 自己按白名单解析帧：必须改名成 reasoning_content，
			// 否则思考帧被它整个丢弃。
			u, err = custom.RelaySSE(rw, rw, br, true, true, true)
		case p.Protocol == custom.ProtocolResponses && proto == protoChat:
			u, err = custom.ResponsesStreamToChat(w, br, full)
		default: // responses 入站 + responses 上游：原样透传
			var fl http.Flusher
			if f, ok := w.(http.Flusher); ok {
				fl = f
			}
			// Responses 事件流没有 [DONE] 约定，不补；也不做 chat 字段归一。
			u, err = custom.RelaySSE(w, fl, br, false, false, false)
		}
		if err != nil {
			// 头已发出，只能记观测（日志状态收敛到 502，与空流/解析失败同口径）。
			st.status = http.StatusBadGateway
			st.outcome = reqlog.OutcomeStreamError
			setChatStatError(st, "custom_stream_error", err.Error())
		}
		h.recordCustomUsage(st, p.Name, full, u, started)
		return
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, customMaxBody))
	if err != nil {
		st.status = http.StatusBadGateway
		st.outcome = reqlog.OutcomeStreamError
		setChatStatError(st, "custom_read_error", err.Error())
		chatErr(w, proto, http.StatusBadGateway, "custom_upstream_error", err.Error(), "")
		return
	}
	if len(raw) == 0 && (p.Features.EmptyGuard == nil || *p.Features.EmptyGuard) {
		st.status = http.StatusBadGateway
		st.outcome = reqlog.OutcomeHTTPError
		setChatStatError(st, "custom_upstream_empty", customEmptyHint)
		chatErr(w, proto, http.StatusBadGateway, "custom_upstream_empty", customEmptyHint, "")
		return
	}
	u, _ := custom.UsageFromJSON(raw)
	h.recordCustomUsage(st, p.Name, full, u, started)

	w.Header().Set("Content-Type", "application/json")
	switch {
	case p.Protocol == custom.ProtocolChat && proto == protoChat:
		// 直通；顺手把 model 改回完整名，客户端核对更直观。
		if obj := jsonObject(raw); obj != nil {
			obj["model"] = full
			if b, merr := json.Marshal(obj); merr == nil {
				raw = b
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	case p.Protocol == custom.ProtocolChat && proto == protoResponses:
		obj := jsonObject(raw)
		if obj == nil {
			st.status = http.StatusBadGateway
			setChatStatError(st, "custom_upstream_error", "upstream returned non-JSON body")
			chatErr(w, proto, http.StatusBadGateway, "custom_upstream_error", "上游返回了非 JSON 响应", "")
			return
		}
		obj["model"] = full
		writeJSON(w, http.StatusOK, chatCompletionToResponse(obj))
	case p.Protocol == custom.ProtocolResponses && proto == protoChat:
		chatRaw, u2, cerr := custom.ResponsesToChat(raw, full)
		if cerr != nil {
			st.status = http.StatusBadGateway
			setChatStatError(st, "custom_upstream_error", cerr.Error())
			chatErr(w, proto, http.StatusBadGateway, "custom_upstream_error", cerr.Error(), "")
			return
		}
		h.recordCustomUsage(st, p.Name, full, u2, started)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(chatRaw)
	default: // responses → responses：原样
		if obj := jsonObject(raw); obj != nil {
			obj["model"] = full
			if b, merr := json.Marshal(obj); merr == nil {
				raw = b
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	}
}

func (h *Handler) recordCustomUsage(st *chatStat, providerName, modelName string, u custom.Usage, started time.Time) {
	if u.HasPrompt {
		st.promptTokens = u.Prompt
	}
	if u.HasCompletion {
		st.completionTokens = u.Completion
		st.toks = int(u.Completion)
	}
	if u.HasTotal {
		st.totalTokens = u.Total
	} else if u.HasPrompt || u.HasCompletion {
		st.totalTokens = u.Prompt + u.Completion
	}
	if h.cfg.Usage == nil {
		return
	}
	latency := time.Since(started).Milliseconds()
	if latency < 1 {
		latency = 1
	}
	h.cfg.Usage.Add(time.Now(), "custom", providerName, modelName, usage.Delta{
		PromptTokens:     u.Prompt,
		HasPromptTokens:  u.HasPrompt,
		CompletionTokens: u.Completion,
		HasCompletion:    u.HasCompletion,
		TotalTokens:      u.Total,
		HasTotal:         u.HasTotal,
		LatencyMs:        latency,
		HasLatency:       true,
	}, u.HasPrompt || u.HasCompletion || u.HasTotal)
}

func setSSEHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
}

func jsonObject(raw []byte) map[string]any {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return nil
	}
	return obj
}
