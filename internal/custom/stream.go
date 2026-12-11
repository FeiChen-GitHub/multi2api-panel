package custom

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// RelaySSE 转发上游 SSE，旁路累计 usage。
//
// 参数：
//   - appendDone：末尾补 [DONE]（chat 客户端约定；responses 事件流传 false）。
//   - normalizeChat：做 chat 字段归一——把非标准的 delta.reasoning 映射成
//     delta.reasoning_content。qwen3.5 等思考模型用 reasoning 字段，客户端的
//     SSE 解析器只认白名单字段，会把整帧（连同 finish_reason）丢掉，表现为
//     "Stream ended without finish_reason"。normalizeChat 同时保证流尾一定有
//     finish_reason 帧。
//
// normalizeChat=false 时逐字节原样回放（含 event: 行），不改厂商字节语义。
// RelaySSE 逐帧转发上游 SSE。normalizeChat 打开时把 chat delta 做兼容归一；
// renameReasoning 进一步把 delta.reasoning 改名为 reasoning_content（只在
// ResponsesWriter 这类只认 reasoning_content 的白名单下游使用）。chat→chat
// 保持增补而非改名，避免破坏官方使用 delta.reasoning 的上游（如 OpenRouter）。
func RelaySSE(w io.Writer, fl http.Flusher, r io.Reader, appendDone, normalizeChat, renameReasoning bool) (Usage, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	var usage Usage
	sawDone, sawFinish := false, false
	firstID := ""
	data := make([]string, 0, 2)

	processFrame := func() string {
		if len(data) == 0 {
			return ""
		}
		payload := strings.Join(data, "\n")
		if payload == "" || payload == "[DONE]" {
			return ""
		}
		var obj map[string]any
		if json.Unmarshal([]byte(payload), &obj) != nil {
			return ""
		}
		if u, ok := UsageFromMap(mapOf(obj["usage"])); ok {
			usage.Merge(u)
		}
		if resp := mapOf(obj["response"]); resp != nil {
			if u, ok := UsageFromMap(mapOf(resp["usage"])); ok {
				usage.Merge(u)
			}
		}
		if !normalizeChat {
			return ""
		}
		// 记录 id 与 finish_reason（兜底补帧用）。
		if firstID == "" {
			if v, ok := obj["id"].(string); ok && v != "" {
				firstID = v
			}
		}
		for _, ci := range listOf(obj["choices"]) {
			if c, ok := ci.(map[string]any); ok {
				if fr, ok := c["finish_reason"]; ok && fr != nil && fr != "" {
					sawFinish = true
				}
			}
		}
		if normalizeChatDelta(obj, renameReasoning) {
			if raw, err := json.Marshal(obj); err == nil {
				return string(raw)
			}
		}
		return ""
	}

	for {
		line, err := br.ReadString('\n')
		if line != "" {
			t := strings.TrimRight(line, "\r\n")
			if t == "" {
				newPayload := processFrame()
				if werr := writeRawFrame(w, fl, data, newPayload); werr != nil {
					return usage, werr
				}
				data = data[:0]
			} else if strings.HasPrefix(t, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(t, "data:"))
				if payload == "[DONE]" {
					sawDone = true
				}
				data = append(data, payload)
			} else if normalizeChat {
				// 非 data 行（event:/注释）：chat 客户端不需要，直接丢弃。
			} else {
				if _, werr := io.WriteString(w, t+"\n"); werr != nil {
					return usage, werr
				}
			}
		}
		if err != nil {
			break
		}
	}
	if len(data) > 0 {
		newPayload := processFrame()
		if werr := writeRawFrame(w, fl, data, newPayload); werr != nil {
			return usage, werr
		}
	}
	if normalizeChat && !sawFinish {
		// 上游没给 finish_reason：补一帧 stop，避免客户端判"流异常结束"。
		frame := map[string]any{
			"id":      firstID,
			"object":  "chat.completion.chunk",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
		}
		if raw, err := json.Marshal(frame); err == nil {
			io.WriteString(w, "data: "+string(raw)+"\n\n")
		}
	}
	if appendDone && !sawDone {
		io.WriteString(w, "data: [DONE]\n\n")
	}
	if fl != nil {
		fl.Flush()
	}
	return usage, nil
}

// writeRawFrame 输出一帧；newPayload 非空时替换所有 data 行（chat 归一后的字节）。
func writeRawFrame(w io.Writer, fl http.Flusher, data []string, newPayload string) error {
	if newPayload != "" {
		if _, err := io.WriteString(w, "data: "+newPayload+"\n\n"); err != nil {
			return err
		}
	} else {
		for _, l := range data {
			if _, err := io.WriteString(w, "data: "+l+"\n"); err != nil {
				return err
			}
		}
		io.WriteString(w, "\n")
	}
	if fl != nil {
		fl.Flush()
	}
	return nil
}

// normalizeChatDelta 把 chat chunk 里非标准的 delta 字段归一：
//   - delta.reasoning 存在时补一份 reasoning_content（默认保留原字段，
//     兼容官方使用 reasoning 的上游与只读 reasoning_content 的客户端）；
//   - renameReasoning=true 时删掉 reasoning，只留 reasoning_content
//     （给只认 reasoning_content 的下游，如 ResponsesWriter）。
//
// 返回是否发生改动。只动 choices[].delta，保留帧里其它字段（usage/tool_calls/
// logprobs/厂商私有字段）。
func normalizeChatDelta(obj map[string]any, renameReasoning bool) bool {
	changed := false
	for _, ci := range listOf(obj["choices"]) {
		c, ok := ci.(map[string]any)
		if !ok {
			continue
		}
		d := mapOf(c["delta"])
		if d == nil {
			continue
		}
		if r, exists := d["reasoning"]; exists {
			if _, has := d["reasoning_content"]; !has {
				d["reasoning_content"] = r
				changed = true
			}
			if renameReasoning {
				delete(d, "reasoning")
				changed = true
			}
		}
	}
	return changed
}

// ResponsesStreamToChat 把 Responses 事件流翻译成 chat.completion.chunk 序列。
// model 是客户端请求的完整名（custom:xxx）。
//
// 兼容性：同时接受 JSON 内的 type 字段与 SSE 的 event: 行；不依赖
// response.output_item.added（部分上游只在 arguments.delta 里给 output_index）；
// 末尾没有空行（半帧 EOF）也会把残留 data 处理掉。
func ResponsesStreamToChat(w http.ResponseWriter, r io.Reader, model string) (Usage, error) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	fl, _ := w.(http.Flusher)

	br := bufio.NewReaderSize(r, 64*1024)
	var usage Usage
	id := "chatcmpl-custom"
	created := time.Now().Unix()
	started := false
	done := false
	nextTool := 0
	toolIdx := map[int]int{} // output_index → chat tool_calls index
	finishSent := false

	writeChunk := func(delta map[string]any, finish any, u map[string]any) error {
		obj := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			}},
			"usage": u,
		}
		raw, err := json.Marshal(obj)
		if err != nil {
			return err
		}
		if _, werr := io.WriteString(w, "data: "+string(raw)+"\n\n"); werr != nil {
			return werr
		}
		if fl != nil {
			fl.Flush()
		}
		return nil
	}
	ensureStart := func() error {
		if started {
			return nil
		}
		started = true
		return writeChunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)
	}
	finishWith := func(reason string) error {
		if finishSent {
			return nil
		}
		finishSent = true
		if err := ensureStart(); err != nil {
			return err
		}
		var u map[string]any
		if usage.HasPrompt || usage.HasCompletion || usage.HasTotal {
			u = usageToChatMap(usage)
		}
		if err := writeChunk(map[string]any{}, reason, u); err != nil {
			return err
		}
		_, werr := io.WriteString(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
		return werr
	}
	writeError := func(msg string) {
		raw, _ := json.Marshal(map[string]any{"error": map[string]any{
			"type": "api_error", "code": "custom_upstream_error", "message": msg,
		}})
		io.WriteString(w, "data: "+string(raw)+"\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		finishSent = true // 已收尾：外层不要再补 finish chunk / DONE
		if fl != nil {
			fl.Flush()
		}
	}

	// process 处理一帧；stop=true 表示流已收尾（已写 [DONE]）。
	process := func(payload, ev string) (stop bool, err error) {
		if payload == "" {
			return false, nil
		}
		if payload == "[DONE]" {
			if !finishSent {
				if ferr := finishWith(finishReason(nextTool, false)); ferr != nil {
					return true, ferr
				}
			}
			return true, nil
		}
		var obj map[string]any
		if uerr := json.Unmarshal([]byte(payload), &obj); uerr != nil {
			if ev == "error" {
				writeError(payload)
				return true, nil
			}
			return false, nil
		}
		typ := strOf(obj["type"])
		if typ == "" {
			typ = ev
		}
		switch typ {
		case "response.created", "response.in_progress":
			if resp := mapOf(obj["response"]); resp != nil {
				if rid := strOf(resp["id"]); rid != "" {
					id = "chatcmpl-" + strings.TrimPrefix(rid, "resp_")
				}
				if v, ok := num(resp["created_at"]); ok && v > 0 {
					created = v
				}
			}
			return false, ensureStart()
		case "response.output_item.added":
			item := mapOf(obj["item"])
			if item == nil || strOf(item["type"]) != "function_call" {
				return false, nil
			}
			outIdx := int(intOf(obj["output_index"]))
			ci, exists := toolIdx[outIdx]
			if !exists {
				ci = nextTool
				nextTool++
				toolIdx[outIdx] = ci
			}
			callID := strOf(item["call_id"])
			if callID == "" {
				callID = strOf(item["id"])
			}
			if serr := ensureStart(); serr != nil {
				return false, serr
			}
			serr := writeChunk(map[string]any{"tool_calls": []any{map[string]any{
				"index": ci, "id": callID, "type": "function",
				"function": map[string]any{"name": strOf(item["name"]), "arguments": ""},
			}}}, nil, nil)
			return false, serr
		case "response.function_call_arguments.delta":
			outIdx := int(intOf(obj["output_index"]))
			ci, exists := toolIdx[outIdx]
			if !exists {
				ci = nextTool
				nextTool++
				toolIdx[outIdx] = ci
			}
			if serr := ensureStart(); serr != nil {
				return false, serr
			}
			serr := writeChunk(map[string]any{"tool_calls": []any{map[string]any{
				"index":    ci,
				"function": map[string]any{"arguments": strOf(obj["delta"])},
			}}}, nil, nil)
			return false, serr
		case "response.output_text.delta":
			if serr := ensureStart(); serr != nil {
				return false, serr
			}
			return false, writeChunk(map[string]any{"content": strOf(obj["delta"])}, nil, nil)
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if serr := ensureStart(); serr != nil {
				return false, serr
			}
			return false, writeChunk(map[string]any{"reasoning_content": strOf(obj["delta"])}, nil, nil)
		case "response.completed":
			if resp := mapOf(obj["response"]); resp != nil {
				if u, ok := UsageFromMap(mapOf(resp["usage"])); ok {
					usage.Merge(u)
				}
			}
			return true, finishWith(finishReason(nextTool, false))
		case "response.failed", "response.cancelled", "error":
			msg := payload
			if resp := mapOf(obj["response"]); resp != nil {
				if e := mapOf(resp["error"]); e != nil {
					msg = strOf(e["message"])
				}
			}
			writeError(msg)
			return true, nil
		}
		return false, nil
	}

	var eventName string
	var dataLines []string
	for !done {
		line, err := br.ReadString('\n')
		if line != "" {
			t := strings.TrimRight(line, "\r\n")
			if t == "" {
				payload := strings.Join(dataLines, "\n")
				dataLines = dataLines[:0]
				ev := eventName
				eventName = ""
				stop, perr := process(payload, ev)
				if perr != nil {
					return usage, perr
				}
				if stop {
					done = true
					break
				}
				continue
			}
			if strings.HasPrefix(t, "event:") {
				eventName = strings.TrimSpace(strings.TrimPrefix(t, "event:"))
				continue
			}
			if strings.HasPrefix(t, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(t, "data:")))
				continue
			}
		}
		if err != nil {
			break
		}
	}
	// 半帧 EOF（上游没发末尾空行）：把残留 data 处理掉。
	if !done && len(dataLines) > 0 {
		stop, perr := process(strings.Join(dataLines, "\n"), eventName)
		if perr != nil {
			return usage, perr
		}
		done = stop
	}
	if !done && !finishSent {
		if ferr := finishWith(finishReason(nextTool, false)); ferr != nil {
			return usage, ferr
		}
	}
	if !finishSent {
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	}
	return usage, nil
}

func finishReason(toolCalls int, length bool) string {
	if toolCalls > 0 {
		return "tool_calls"
	}
	if length {
		return "length"
	}
	return "stop"
}

func intOf(v any) int64 {
	n, _ := num(v)
	return n
}
