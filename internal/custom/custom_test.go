package custom

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNormalizeDefaults(t *testing.T) {
	norm, err := Normalize([]Provider{{
		BaseURL: "http://127.0.0.1:11434/v1/chat/completions/",
		Models:  []ModelConfig{{ID: "qwen3:32b"}},
	}})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	p := norm[0]
	if p.Protocol != ProtocolChat {
		t.Fatalf("protocol = %q", p.Protocol)
	}
	if p.Kind != "local" {
		t.Fatalf("kind = %q", p.Kind)
	}
	if p.Auth.Type != "none" {
		t.Fatalf("auth.type = %q", p.Auth.Type)
	}
	if p.Timeout.Header != "300s" || p.Timeout.Idle != "300s" {
		t.Fatalf("timeouts = %+v", p.Timeout)
	}
	if p.Limits.MaxInFlight != 2 {
		t.Fatalf("max_in_flight = %d", p.Limits.MaxInFlight)
	}
	if p.BaseURL != "http://127.0.0.1:11434/v1" {
		t.Fatalf("base_url = %q", p.BaseURL)
	}
	if p.Name != "127.0.0.1:11434" {
		t.Fatalf("name = %q", p.Name)
	}
	if p.Models[0].Name != "qwen3:32b" {
		t.Fatalf("model name = %q", p.Models[0].Name)
	}
}

func TestNormalizeDuplicateModelName(t *testing.T) {
	_, err := Normalize([]Provider{
		{BaseURL: "https://a.example.com/v1", Models: []ModelConfig{{Name: "glm", ID: "glm-4.6"}}},
		{BaseURL: "https://b.example.com/v1", Models: []ModelConfig{{Name: "glm", ID: "glm-4.6"}}},
	})
	if err == nil || !strings.Contains(err.Error(), "已被连接") {
		t.Fatalf("expected duplicate name error, got %v", err)
	}
}

func TestNormalizeResponsesStyleConstraint(t *testing.T) {
	_, err := Normalize([]Provider{{
		BaseURL:  "https://a.example.com/v1",
		Protocol: ProtocolResponses,
		Features: FeaturesConfig{EffortStyle: EffortThinkingObject},
		Models:   []ModelConfig{{ID: "m"}},
	}})
	if err == nil {
		t.Fatal("responses + thinking_object should fail")
	}
	if _, err := Normalize([]Provider{{
		BaseURL:  "https://a.example.com/v1",
		Protocol: ProtocolResponses,
		Features: FeaturesConfig{EffortStyle: EffortReasoning},
		Models:   []ModelConfig{{ID: "m", Efforts: []string{"low", "high"}, DefaultEffort: "high"}},
	}}); err != nil {
		t.Fatalf("responses + reasoning should pass: %v", err)
	}
}

func TestApplyChatEffortThinkingObject(t *testing.T) {
	obj := map[string]any{"reasoning_effort": "high"}
	ApplyChatEffort(obj, EffortThinkingObject, []string{"low", "medium"}, "")
	if th := mapOf(obj["thinking"]); th == nil || th["type"] != "enabled" {
		t.Fatalf("thinking = %#v", obj["thinking"])
	}
	if obj["reasoning_effort"] != "medium" {
		t.Fatalf("downgraded effort = %v", obj["reasoning_effort"])
	}
	off := map[string]any{"reasoning_effort": "off"}
	ApplyChatEffort(off, EffortThinkingObject, []string{"low", "medium"}, "")
	if th := mapOf(off["thinking"]); th == nil || th["type"] != "disabled" {
		t.Fatalf("off thinking = %#v", off["thinking"])
	}
	if _, ok := off["reasoning_effort"]; ok {
		t.Fatal("off should remove reasoning_effort")
	}
}

func TestApplyChatEffortNoneStrips(t *testing.T) {
	obj := map[string]any{"reasoning_effort": "high", "thinking": map[string]any{"type": "enabled"}}
	ApplyChatEffort(obj, EffortNone, nil, "")
	if _, ok := obj["reasoning_effort"]; ok {
		t.Fatal("reasoning_effort not stripped")
	}
	if _, ok := obj["thinking"]; ok {
		t.Fatal("thinking not stripped")
	}
}

func TestChatToResponses(t *testing.T) {
	body := []byte(`{
	  "model":"custom:x","stream":true,"max_tokens":256,"temperature":0.2,
	  "messages":[
	    {"role":"system","content":"be brief"},
	    {"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"http://img/1.png"}}]},
	    {"role":"assistant","content":"ok","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]},
	    {"role":"tool","tool_call_id":"call_1","content":"done"}
	  ],
	  "tools":[{"type":"function","function":{"name":"f","description":"d","parameters":{"type":"object"}}}],
	  "reasoning_effort":"high"
	}`)
	raw, err := ChatToResponses(body, "up-1", EffortReasoning, []string{"low", "high"}, "high")
	if err != nil {
		t.Fatalf("ChatToResponses: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out["model"] != "up-1" || out["max_output_tokens"] != float64(256) || out["stream"] != true {
		t.Fatalf("top fields: %#v", out)
	}
	if out["instructions"] != "be brief" {
		t.Fatalf("instructions = %v", out["instructions"])
	}
	if r := mapOf(out["reasoning"]); r == nil || r["effort"] != "high" {
		t.Fatalf("reasoning = %#v", out["reasoning"])
	}
	input := listOf(out["input"])
	if len(input) != 4 {
		t.Fatalf("input len = %d", len(input))
	}
	if typ := strOf(mapOf(input[0])["type"]); typ != "message" {
		t.Fatalf("input0 type = %s", typ)
	}
	if typ := strOf(mapOf(input[2])["type"]); typ != "function_call" {
		t.Fatalf("input2 type = %s", typ)
	}
	if typ := strOf(mapOf(input[3])["type"]); typ != "function_call_output" {
		t.Fatalf("input3 type = %s", typ)
	}
	tools := listOf(out["tools"])
	if len(tools) != 1 || mapOf(tools[0])["name"] != "f" {
		t.Fatalf("tools = %#v", out["tools"])
	}
	if _, ok := out["max_tokens"]; ok {
		t.Fatal("max_tokens should not survive")
	}
}

func TestResponsesToChat(t *testing.T) {
	raw := []byte(`{
	  "id":"resp_1","created_at":100,"status":"completed",
	  "output":[
	    {"type":"reasoning","summary":[{"type":"summary_text","text":"think"}]},
	    {"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]},
	    {"type":"function_call","call_id":"call_9","name":"f","arguments":"{}"}
	  ],
	  "usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}
	}`)
	out, u, err := ResponsesToChat(raw, "custom:x")
	if err != nil {
		t.Fatalf("ResponsesToChat: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatal(err)
	}
	choice := mapOf(listOf(obj["choices"])[0])
	msg := mapOf(choice["message"])
	if msg["content"] != "hello" || msg["reasoning_content"] != "think" {
		t.Fatalf("message = %#v", msg)
	}
	tc := listOf(msg["tool_calls"])
	if len(tc) != 1 || mapOf(tc[0])["id"] != "call_9" {
		t.Fatalf("tool_calls = %#v", msg["tool_calls"])
	}
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("finish = %v", choice["finish_reason"])
	}
	if u.Prompt != 10 || u.Completion != 5 || u.Total != 15 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestResponsesStreamToChat(t *testing.T) {
	stream := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","response":{"id":"resp_1","created_at":100}}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","delta":"hel"}`,
		``,
		`data: {"type":"response.output_text.delta","delta":"lo"}`,
		``,
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`,
		``,
	}, "\n")
	rec := httptest.NewRecorder()
	u, err := ResponsesStreamToChat(rec, strings.NewReader(stream), "custom:x")
	if err != nil {
		t.Fatalf("ResponsesStreamToChat: %v", err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"content":"hel"`) || !strings.Contains(body, `"content":"lo"`) {
		t.Fatalf("missing deltas: %s", body)
	}
	if strings.Count(body, "data: [DONE]") != 1 {
		t.Fatalf("done frames: %d", strings.Count(body, "data: [DONE]"))
	}
	if !strings.Contains(body, `"total_tokens":3`) {
		t.Fatalf("usage missing: %s", body)
	}
	if u.Total != 3 || !u.HasTotal {
		t.Fatalf("usage = %+v", u)
	}
}

func TestRelaySSEUsage(t *testing.T) {
	in := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4,\"total_tokens\":7}}\n\n" +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	u, err := RelaySSE(rec, rec, strings.NewReader(in), true, false, false)
	if err != nil {
		t.Fatalf("RelaySSE: %v", err)
	}
	if u.Prompt != 3 || u.Completion != 4 || u.Total != 7 {
		t.Fatalf("usage = %+v", u)
	}
	if !strings.Contains(rec.Body.String(), `"content":"hi"`) {
		t.Fatalf("relay lost content: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Fatal("missing DONE")
	}
}

func TestRegistryLookupAndDisabled(t *testing.T) {
	off := false
	reg, err := NewRegistry([]Provider{
		{BaseURL: "https://a.example.com/v1", Models: []ModelConfig{{Name: "a", ID: "m"}}},
		{BaseURL: "https://b.example.com/v1", Enabled: &off, Models: []ModelConfig{{Name: "b", ID: "m"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	snap := reg.Snapshot()
	if _, _, ok := snap.Lookup("a"); !ok {
		t.Fatal("a not found")
	}
	if _, _, ok := snap.Lookup("b"); ok {
		t.Fatal("disabled provider should not register models")
	}
	if got := len(snap.Models()); got != 1 {
		t.Fatalf("models = %d", got)
	}
}

func TestNormalizeDeterministicID(t *testing.T) {
	mk := func() []Provider {
		return []Provider{{
			BaseURL: "http://127.0.0.1:11434/v1",
			Models:  []ModelConfig{{Name: "m", ID: "m"}},
		}}
	}
	a, err := Normalize(mk())
	if err != nil {
		t.Fatal(err)
	}
	b, err := Normalize(mk())
	if err != nil {
		t.Fatal(err)
	}
	if a[0].ID == "" || a[0].ID != b[0].ID {
		t.Fatalf("id not deterministic: %q vs %q", a[0].ID, b[0].ID)
	}
}

func TestResponsesStreamToolCalls(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_2"}}`,
		``,
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"f"}}`,
		``,
		`data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"a\""}`,
		``,
		`data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":":1}"}`,
		``,
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`,
		``,
	}, "\n")
	rec := httptest.NewRecorder()
	if _, err := ResponsesStreamToChat(rec, strings.NewReader(stream), "custom:x"); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"id":"call_1"`) {
		t.Fatalf("missing call id: %s", body)
	}
	if !strings.Contains(body, `"arguments":"{\"a\""`) {
		t.Fatalf("missing arg delta: %s", body)
	}
	if !strings.Contains(body, `"finish_reason":"tool_calls"`) {
		t.Fatalf("finish reason: %s", body)
	}
}

func TestClientTLSConfig(t *testing.T) {
	skip := &Client{}
	base := Provider{ID: "tls", Timeout: TimeoutConfig{Header: "120s"}}
	noSkip := skip.clientFor(&base)
	if tr, ok := noSkip.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("default should verify TLS")
	}
	base.TLSSkipVerify = true
	withSkip := skip.clientFor(&base)
	tr, ok := withSkip.Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil || !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatalf("TLSSkipVerify not applied: %#v", withSkip.Transport)
	}
}

func TestRelaySSENormalizesReasoningAndFinish(t *testing.T) {
	// 复现 qwen3.5 上游：思考用非标准 delta.reasoning，finish_reason 落在 reasoning 帧上。
	in := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"think\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	if _, err := RelaySSE(rec, rec, strings.NewReader(in), true, true, false); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"reasoning_content":"think"`) {
		t.Fatalf("reasoning_content missing: %s", body)
	}
	// chat→chat 采用增补而非改名：保留 reasoning，避免破坏官方使用该字段的上游。
	if !strings.Contains(body, `"reasoning":"think"`) {
		t.Fatalf("reasoning should be preserved for chat clients: %s", body)
	}
	if !strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("finish_reason missing: %s", body)
	}
}

func TestRelaySSEAddsFinishWhenMissing(t *testing.T) {
	// 上游直接断流：无 finish_reason、无 [DONE]。
	in := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n"
	rec := httptest.NewRecorder()
	if _, err := RelaySSE(rec, rec, strings.NewReader(in), true, true, false); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("fallback finish missing: %s", body)
	}
	if strings.Count(body, "data: [DONE]") != 1 {
		t.Fatalf("DONE count: %d body=%s", strings.Count(body, "data: [DONE]"), body)
	}
}

func TestApplyChatEffortDisableThinking(t *testing.T) {
	obj := map[string]any{"reasoning_effort": "high", "thinking": map[string]any{"type": "enabled"}}
	ApplyChatEffort(obj, EffortDisableThinking, []string{"high"}, "high")
	ctk := mapOf(obj["chat_template_kwargs"])
	if ctk == nil || ctk["enable_thinking"] != false {
		t.Fatalf("enable_thinking not false: %#v", obj["chat_template_kwargs"])
	}
	if _, ok := obj["reasoning_effort"]; ok {
		t.Fatal("reasoning_effort should be removed")
	}
	if _, ok := obj["thinking"]; ok {
		t.Fatal("thinking should be removed")
	}
}

func TestNormalizeFeaturesDisableThinkingBothProtocols(t *testing.T) {
	for _, proto := range []Protocol{ProtocolChat, ProtocolResponses} {
		p := &Provider{
			Protocol: proto,
			Auth:     AuthConfig{Type: "none"},
			Models:   []ModelConfig{{Name: "m", ID: "m"}},
			Features: FeaturesConfig{EffortStyle: EffortDisableThinking},
		}
		if err := normalizeFeatures(p); err != nil {
			t.Fatalf("protocol %s: %v", proto, err)
		}
	}
}

func TestNormalizeContentParts(t *testing.T) {
	p := &Provider{Protocol: ProtocolChat, Auth: AuthConfig{Type: "none"}}
	m := &ModelConfig{ID: "up"}
	body := []byte(`{"model":"custom:x","messages":[
	  {"role":"user","content":[{"type":"input_text","text":"1+2=？"}]},
	  {"role":"assistant","content":[{"type":"output_text","text":"hi"}]},
	  {"role":"user","content":"plain string"}
	]}`)
	raw, err := BuildBody(p, m, body, false)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	json.Unmarshal(raw, &out)
	msgs := listOf(out["messages"])
	if typ := strOf(mapOf(listOf(mapOf(msgs[0])["content"])[0])["type"]); typ != "text" {
		t.Fatalf("input_text not normalized: %s", typ)
	}
	if typ := strOf(mapOf(listOf(mapOf(msgs[1])["content"])[0])["type"]); typ != "text" {
		t.Fatalf("output_text not normalized: %s", typ)
	}
	if s, ok := mapOf(msgs[2])["content"].(string); !ok || s != "plain string" {
		t.Fatalf("string content damaged: %#v", mapOf(msgs[2])["content"])
	}
}

func TestNormalizeContentPartsImage(t *testing.T) {
	p := &Provider{Protocol: ProtocolChat, Auth: AuthConfig{Type: "none"}}
	m := &ModelConfig{ID: "up"}
	body := []byte(`{"model":"custom:x","messages":[
	  {"role":"user","content":[
	    {"type":"input_text","text":"看图"},
	    {"type":"input_image","image_url":"https://e/x.png","detail":"high"},
	    {"type":"input_image","file_id":"file-1"}
	  ]}
	]}`)
	raw, err := BuildBody(p, m, body, false)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	json.Unmarshal(raw, &out)
	parts := listOf(mapOf(listOf(out["messages"])[0])["content"])
	img := mapOf(parts[1])
	if strOf(img["type"]) != "image_url" {
		t.Fatalf("type = %v", img["type"])
	}
	inner, ok := img["image_url"].(map[string]any)
	if !ok || inner["url"] != "https://e/x.png" || inner["detail"] != "high" {
		t.Fatalf("image_url not translated to object: %#v", img["image_url"])
	}
	// file_id 形态无法直译：保持原样，不做半转换。
	f := mapOf(parts[2])
	if strOf(f["type"]) != "input_image" || f["file_id"] != "file-1" {
		t.Fatalf("file_id part should be left untouched: %#v", f)
	}
}

func TestRelaySSERenameReasoningForWhitelist(t *testing.T) {
	in := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"think\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	if _, err := RelaySSE(rec, rec, strings.NewReader(in), true, true, true); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if strings.Contains(body, `"reasoning":"think"`) {
		t.Fatalf("rename mode should drop reasoning: %s", body)
	}
	if !strings.Contains(body, `"reasoning_content":"think"`) {
		t.Fatalf("reasoning_content missing: %s", body)
	}
}
