package custom

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Usage 上游回传的 token 统计（协议无关）。
type Usage struct {
	Prompt        int64
	Completion    int64
	Total         int64
	HasPrompt     bool
	HasCompletion bool
	HasTotal      bool
}

// Merge 后续帧带 usage 时覆盖（多数上游只在末帧给）。
func (u *Usage) Merge(o Usage) {
	if o.HasPrompt {
		u.Prompt, u.HasPrompt = o.Prompt, true
	}
	if o.HasCompletion {
		u.Completion, u.HasCompletion = o.Completion, true
	}
	if o.HasTotal {
		u.Total, u.HasTotal = o.Total, true
	}
}

// Complete 补齐缺失字段（prompt+completion 可得 total）。
func (u *Usage) Complete() {
	if !u.HasTotal && (u.HasPrompt || u.HasCompletion) {
		u.Total, u.HasTotal = u.Prompt+u.Completion, true
	}
}

// UsageFromMap 从 chat 或 responses 形状的 usage 对象提取。
func UsageFromMap(m map[string]any) (Usage, bool) {
	if len(m) == 0 {
		return Usage{}, false
	}
	var u Usage
	if v, ok := num(m["prompt_tokens"]); ok {
		u.Prompt, u.HasPrompt = v, true
	} else if v, ok := num(m["input_tokens"]); ok {
		u.Prompt, u.HasPrompt = v, true
	}
	if v, ok := num(m["completion_tokens"]); ok {
		u.Completion, u.HasCompletion = v, true
	} else if v, ok := num(m["output_tokens"]); ok {
		u.Completion, u.HasCompletion = v, true
	}
	if v, ok := num(m["total_tokens"]); ok {
		u.Total, u.HasTotal = v, true
	}
	u.Complete()
	return u, u.HasPrompt || u.HasCompletion || u.HasTotal
}

func num(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}

func strOf(v any) string {
	s, _ := v.(string)
	return s
}

func mapOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func listOf(v any) []any {
	l, _ := v.([]any)
	return l
}

// ApplyChatEffort 按风格调整 chat 请求体的思考字段（就地修改）。
//
// 语义（docs §7）：
//   - none：删除 reasoning_effort / reasoning / thinking / chat_template_kwargs；
//   - reasoning_effort：把客户端档位透传（按声明降级）；off 且支持 minimal → minimal；
//   - thinking_object：off → thinking:{type:disabled}；有档位 → thinking:{type:enabled}+档位；
//   - enable_thinking：off → chat_template_kwargs.enable_thinking=false；有档位 → true。
//
// 客户端没给档位时除 off 分支外不改写（由厂商默认决定）。
func ApplyChatEffort(obj map[string]any, style string, efforts []string, defaultEffort string) {
	requested := ""
	effortKey := ""
	if v, ok := obj["reasoning_effort"]; ok {
		effortKey = "reasoning_effort"
		requested = strings.ToLower(strings.TrimSpace(strOf(v)))
	} else if v, ok := obj["reasoningEffort"]; ok {
		effortKey = "reasoningEffort"
		requested = strings.ToLower(strings.TrimSpace(strOf(v)))
	}
	if effortKey != "" && requested != "" && requested != "off" {
		requested = downgradeEffort(requested, efforts, defaultEffort)
	}

	switch style {
	case EffortDisableThinking:
		// 强制关闭思考：qwen3.5 等思考/正文共享预算，思考吃光 max_tokens 会导致
		// completed 但无正文（Codex 报 "completed response with no content"）。
		ctk := mapOf(obj["chat_template_kwargs"])
		if ctk == nil {
			ctk = map[string]any{}
		}
		ctk["enable_thinking"] = false
		obj["chat_template_kwargs"] = ctk
		// 同时清掉可能开启思考的字段，避免互相矛盾。
		delete(obj, "reasoning_effort")
		delete(obj, "reasoningEffort")
		delete(obj, "thinking")
		return
	case EffortNone:
		delete(obj, "reasoning_effort")
		delete(obj, "reasoningEffort")
		delete(obj, "thinking")
		delete(obj, "chat_template_kwargs")
		return
	case EffortReasoningEffort:
		if requested == "" {
			return
		}
		if requested == "off" {
			if contains(efforts, "minimal") {
				obj[effortKey] = "minimal"
			} else {
				delete(obj, effortKey)
			}
			return
		}
		obj[effortKey] = requested
	case EffortThinkingObject:
		if requested == "" {
			return
		}
		if requested == "off" {
			obj["thinking"] = map[string]any{"type": "disabled"}
			delete(obj, "reasoning_effort")
			delete(obj, "reasoningEffort")
			return
		}
		obj["thinking"] = map[string]any{"type": "enabled"}
		obj[effortKey] = requested
	case EffortEnableThinking:
		if requested == "" {
			return
		}
		ctk := mapOf(obj["chat_template_kwargs"])
		if ctk == nil {
			ctk = map[string]any{}
		}
		ctk["enable_thinking"] = requested != "off"
		obj["chat_template_kwargs"] = ctk
	}
}

// ApplyResponsesEffort 按风格调整 responses 请求体的 reasoning 字段（就地修改）。
func ApplyResponsesEffort(obj map[string]any, style string, efforts []string, defaultEffort string) {
	switch style {
	case EffortNone, EffortDisableThinking:
		// disable_thinking 在 Responses 协议下同样体现为"不请求 reasoning"。
		delete(obj, "reasoning")
		delete(obj, "reasoning_effort")
		delete(obj, "reasoningEffort")
	case EffortReasoning:
		requested := ""
		if v, ok := obj["reasoning_effort"]; ok {
			requested = strings.ToLower(strings.TrimSpace(strOf(v)))
		}
		if requested != "" && requested != "off" {
			requested = downgradeEffort(requested, efforts, defaultEffort)
		}
		if requested == "" || requested == "off" {
			delete(obj, "reasoning")
			return
		}
		obj["reasoning"] = map[string]any{"effort": requested}
	}
}

// downgradeEffort 把请求档位降到声明集合内的最高不超过档；都更高则取最低。
// 集合为空或档位未知时原样返回。
func downgradeEffort(requested string, efforts []string, defaultEffort string) string {
	if len(efforts) == 0 {
		return requested
	}
	reqRank, ok := effortRankOK(requested)
	if !ok {
		return requested
	}
	best, bestRank := "", -1
	lowest, lowestRank := "", 99
	for _, e := range efforts {
		r, ok := effortRankOK(e)
		if !ok {
			continue
		}
		if r < lowestRank {
			lowest, lowestRank = e, r
		}
		if r <= reqRank && r > bestRank {
			best, bestRank = e, r
		}
	}
	if best != "" {
		return best
	}
	if lowest != "" {
		return lowest
	}
	return requested
}

func effortRankOK(e string) (int, bool) {
	switch e {
	case "off":
		return 0, true
	case "minimal":
		return 1, true
	case "low":
		return 2, true
	case "medium":
		return 3, true
	case "high":
		return 4, true
	case "xhigh":
		return 5, true
	case "max":
		return 6, true
	}
	return 0, false
}

// ChatToResponses 把 chat 形状的请求体转成 Responses 请求体。
//
// modelID 是上游真实模型名；style/efforts/defaultEffort 用于 reasoning 映射。
// 未知/不支持的 chat 字段（presence_penalty 等）直接丢弃——严格上游会 400。
func ChatToResponses(body []byte, modelID, style string, efforts []string, defaultEffort string) ([]byte, error) {
	var in map[string]any
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("invalid chat body: %w", err)
	}
	ApplyResponsesEffort(in, style, efforts, defaultEffort)

	out := map[string]any{}
	if modelID != "" {
		out["model"] = modelID
	}
	if v, ok := in["stream"]; ok {
		out["stream"] = v
	}
	for _, k := range []string{"temperature", "top_p", "parallel_tool_calls", "metadata", "store", "truncation", "include"} {
		if v, ok := in[k]; ok && v != nil {
			out[k] = v
		}
	}
	// reasoning 由 ApplyResponsesEffort 写入 in；必须显式搬过来（否则档位丢失）。
	if v, ok := in["reasoning"]; ok && v != nil {
		out["reasoning"] = v
	}
	// max tokens 映射。
	if v, ok := in["max_output_tokens"]; ok {
		out["max_output_tokens"] = v
	} else if v, ok := in["max_completion_tokens"]; ok {
		out["max_output_tokens"] = v
	} else if v, ok := in["max_tokens"]; ok {
		out["max_output_tokens"] = v
	}

	instructions, input := chatMessagesToResponsesInput(listOf(in["messages"]))
	if instructions != "" {
		out["instructions"] = instructions
	}
	out["input"] = input

	if tools := chatToolsToResponses(in["tools"]); tools != nil {
		out["tools"] = tools
	}
	if tc, ok := in["tool_choice"]; ok && tc != nil {
		out["tool_choice"] = chatToolChoiceToResponses(tc)
	}
	return json.Marshal(out)
}

func chatMessagesToResponsesInput(msgs []any) (string, []any) {
	var instructions []string
	input := make([]any, 0, len(msgs))
	for _, raw := range msgs {
		m := mapOf(raw)
		if m == nil {
			continue
		}
		role := strOf(m["role"])
		switch role {
		case "system", "developer":
			if txt := contentText(m["content"]); strings.TrimSpace(txt) != "" {
				instructions = append(instructions, txt)
			}
		case "user":
			input = append(input, map[string]any{
				"type":    "message",
				"role":    "user",
				"content": userContentToResponses(m["content"]),
			})
		case "assistant":
			if txt := contentText(m["content"]); strings.TrimSpace(txt) != "" {
				input = append(input, map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []any{map[string]any{
						"type": "output_text", "text": txt, "annotations": []any{},
					}},
				})
			}
			for _, tcRaw := range listOf(m["tool_calls"]) {
				tc := mapOf(tcRaw)
				if tc == nil {
					continue
				}
				fn := mapOf(tc["function"])
				callID := strOf(tc["id"])
				if callID == "" {
					callID = "call_" + strOf(tc["index"])
				}
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   callID,
					"name":      strOf(fn["name"]),
					"arguments": strOf(fn["arguments"]),
				})
			}
		case "tool":
			callID := strOf(m["tool_call_id"])
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": callID,
				"output":  contentText(m["content"]),
			})
		}
	}
	return strings.Join(instructions, "\n\n"), input
}

// userContentToResponses 把 chat 的 content（字符串或 parts）转成 Responses parts。
func userContentToResponses(content any) []any {
	if s, ok := content.(string); ok {
		return []any{map[string]any{"type": "input_text", "text": s}}
	}
	parts := listOf(content)
	out := make([]any, 0, len(parts))
	for _, raw := range parts {
		p := mapOf(raw)
		if p == nil {
			continue
		}
		switch strOf(p["type"]) {
		case "text", "input_text":
			out = append(out, map[string]any{"type": "input_text", "text": strOf(p["text"])})
		case "image_url", "input_image":
			url := ""
			if v, ok := p["image_url"].(string); ok {
				url = v
			} else if im := mapOf(p["image_url"]); im != nil {
				url = strOf(im["url"])
			}
			if url != "" {
				out = append(out, map[string]any{"type": "input_image", "image_url": url})
			}
		}
	}
	if len(out) == 0 {
		out = append(out, map[string]any{"type": "input_text", "text": ""})
	}
	return out
}

// contentText 把 chat content（字符串或 parts）拍平成纯文本。
func contentText(content any) string {
	if s, ok := content.(string); ok {
		return s
	}
	var b strings.Builder
	for _, raw := range listOf(content) {
		p := mapOf(raw)
		if p == nil {
			continue
		}
		if t := strOf(p["text"]); t != "" {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(t)
		}
	}
	return b.String()
}

func chatToolsToResponses(v any) []any {
	list := listOf(v)
	if len(list) == 0 {
		return nil
	}
	out := make([]any, 0, len(list))
	for _, raw := range list {
		t := mapOf(raw)
		if t == nil {
			continue
		}
		fn := mapOf(t["function"])
		if fn == nil {
			continue
		}
		item := map[string]any{
			"type":        "function",
			"name":        strOf(fn["name"]),
			"description": strOf(fn["description"]),
			"parameters":  fn["parameters"],
		}
		if s, ok := fn["strict"]; ok {
			item["strict"] = s
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func chatToolChoiceToResponses(v any) any {
	if s, ok := v.(string); ok {
		return s
	}
	m := mapOf(v)
	if m == nil {
		return v
	}
	if fn := mapOf(m["function"]); fn != nil {
		return map[string]any{"type": "function", "name": strOf(fn["name"])}
	}
	return v
}

// UsageFromJSON 从整段响应 JSON 的顶层 usage 提取（chat 与 responses 同形）。
func UsageFromJSON(raw []byte) (Usage, bool) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return Usage{}, false
	}
	if u, ok := UsageFromMap(mapOf(obj["usage"])); ok {
		return u, true
	}
	if resp := mapOf(obj["response"]); resp != nil {
		return UsageFromMap(mapOf(resp["usage"]))
	}
	return Usage{}, false
}

// ResponsesToChat 把非流式 Responses 响应转成 chat.completion。
// modelName 是客户端请求的完整名（custom:xxx），写回响应便于客户端核对。
func ResponsesToChat(raw []byte, modelName string) ([]byte, Usage, error) {
	var in map[string]any
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, Usage{}, fmt.Errorf("invalid responses body: %w", err)
	}
	id := strOf(in["id"])
	if id == "" {
		id = "resp_unknown"
	}
	created := int64(0)
	if v, ok := num(in["created_at"]); ok {
		created = v
	}
	if created == 0 {
		created = time.Now().Unix()
	}
	model := modelName
	if model == "" {
		model = strOf(in["model"])
	}

	content := strings.Builder{}
	reasoning := strings.Builder{}
	toolCalls := make([]any, 0)
	hasFunc := false
	for _, rawItem := range listOf(in["output"]) {
		item := mapOf(rawItem)
		if item == nil {
			continue
		}
		switch strOf(item["type"]) {
		case "message":
			for _, c := range listOf(item["content"]) {
				part := mapOf(c)
				if part == nil {
					continue
				}
				if strOf(part["type"]) == "output_text" {
					content.WriteString(strOf(part["text"]))
				}
			}
		case "function_call":
			hasFunc = true
			callID := strOf(item["call_id"])
			if callID == "" {
				callID = strOf(item["id"])
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":   callID,
				"type": "function",
				"function": map[string]any{
					"name":      strOf(item["name"]),
					"arguments": strOf(item["arguments"]),
				},
			})
		case "reasoning":
			for _, s := range listOf(item["summary"]) {
				if part := mapOf(s); part != nil {
					reasoning.WriteString(strOf(part["text"]))
				}
			}
		}
	}

	msg := map[string]any{"role": "assistant", "content": content.String()}
	if reasoning.Len() > 0 {
		msg["reasoning_content"] = reasoning.String()
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
		if content.Len() == 0 {
			msg["content"] = nil
		}
	}
	finish := "stop"
	if hasFunc {
		finish = "tool_calls"
	} else if strOf(in["status"]) == "incomplete" {
		finish = "length"
	}

	usage, _ := UsageFromMap(mapOf(in["usage"]))
	out := map[string]any{
		"id":      "chatcmpl-" + strings.TrimPrefix(id, "resp_"),
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       msg,
			"finish_reason": finish,
		}},
	}
	if u := usageToChatMap(usage); u != nil {
		out["usage"] = u
	}
	raw, err := json.Marshal(out)
	return raw, usage, err
}

func usageToChatMap(u Usage) map[string]any {
	if !u.HasPrompt && !u.HasCompletion && !u.HasTotal {
		return nil
	}
	u.Complete()
	return map[string]any{
		"prompt_tokens":     u.Prompt,
		"completion_tokens": u.Completion,
		"total_tokens":      u.Total,
	}
}
