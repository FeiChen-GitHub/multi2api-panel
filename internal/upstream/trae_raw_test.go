package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// raw_chat v2 真实 SSE 片段（含 id: 行、metadata/timing_cost/extra_info）。
const traeRawSSEFixture = `id: 3966903607
event: metadata
data: {"model":"","session_id":"a695fca6-3a0b-43fd-a003-0234937e3129"}

id: 3966903608
event: timing_cost
data: {"name":"llm_raw_chat_v2","preprocess_timing":60}

id: 3966903609
event: output
data: {"response":"","reasoning_content":"The user said hi","tool_calls":null,"multimodal_contents":null,"phase":null}

id: 3966903610
event: output
data: {"response":"OK","reasoning_content":null,"tool_calls":null,"multimodal_contents":null,"phase":null}

id: 3966903611
event: extra_info
data: {"model":"ep-20261030191603-rl8fd","version":1,"input_token":51}

id: 3966903612
event: token_usage
data: {"prompt_tokens":15,"completion_tokens":2,"total_tokens":17,"reasoning_tokens":15}

id: 3966903613
event: done
data: {"finish_reason":"stop"}

`

func TestTraeRawParseCatalogPriorityAndFilters(t *testing.T) {
	raw := `{"function_configs":[
		{"function":"solo_work_lite","config_info_list":[
			{"config_name":"glm-5.3","usage":"chat_completion","config_switch":true,
			 "model_detail_list":[{"model_name":"glm-5.3__dev","max_tokens":32000}]},
			{"config_name":"disabled","usage":"chat_completion","config_switch":false,
			 "model_detail_list":[{"model_name":"disabled__dev"}]},
			{"config_name":"no_dev","usage":"chat_completion","config_switch":true,
			 "model_detail_list":[{"max_tokens":1000}]}
		]},
		{"function":"solo_agent","config_info_list":[
			{"config_name":"glm-5.3","usage":"chat_completion","config_switch":true,
			 "model_detail_list":[{"model_name":"glm-5.3__dev"}]}
		]},
		{"function":"chat","config_info_list":[
			{"config_name":"only_bad_channel","usage":"chat_completion","config_switch":true,
			 "model_detail_list":[{"model_name":"only_bad_channel__dev"}]}
		]}
	]}`
	routes, err := traeRawParseCatalog([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := routes["glm-5.3"]; got.Function != "solo_agent" || got.ModelName != "glm-5.3__dev" {
		t.Fatalf("priority route = %+v, want solo_agent/glm-5.3__dev", got)
	}
	for _, bad := range []string{"disabled", "no_dev", "only_bad_channel"} {
		if _, ok := routes[bad]; ok {
			t.Errorf("filtered-out model %q leaked", bad)
		}
	}
}

func TestTraeRawChatHeaders(t *testing.T) {
	a := &auth.Auth{UID: "1360566216837739", AccessToken: "jwt", DeviceID: "7719796695698925", MachineID: "45413fcd543c382dc6290dbfc9e78d26"}
	req, _ := http.NewRequest(http.MethodPost, "https://example.com", nil)
	traeRawChatHeaders(req, a, "solo_agent")
	for k, want := range map[string]string{
		"X-Ide-Version":      "3.4.28",
		"X-Ide-Version-Code": "20261130",
		"X-App-Version-Code": "20261130",
		"X-Plugin-Channel":   "desktop",
		"X-App-Function":     "solo_agent",
		"X-Ide-Function":     "solo_agent",
		"X-Device-Id":        traeChatDeviceID(a),
		"X-Machine-Id":       traeChatMachineID(a),
		"User-Agent":         "Trae/" + traeIdeVersion,
	} {
		if got := req.Header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if req.Header.Get("X-Request-Id") == "" || req.Header.Get("X-Custom-Trace-Id") == "" ||
		!strings.HasPrefix(req.Header.Get("X-Flow-Traceparent"), "04-") {
		t.Fatalf("missing trace headers: %+v", req.Header)
	}
}

func TestTraePrepareRawBodyUsesCatalog(t *testing.T) {
	catalog := `{"function_configs":[{"function":"solo_coder","config_info_list":[
		{"config_name":"Doubao-Seed-Code","usage":"chat_completion","config_switch":true,
		 "model_detail_list":[{"model_name":"Doubao-Seed-Code__dev"}]}
	]}]}`
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == TraeEpBatchModels {
			calls++
			w.Write([]byte(catalog))
			return
		}
		w.Write([]byte("event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"))
	}))
	defer srv.Close()
	c := newTestTraeClient(srv)
	a := &auth.Auth{UID: "u-catalog", AccessToken: "jwt"}
	TraeInvalidateRawCatalog(a)

	body, channel := c.TraePrepareRawBody(context.Background(), a,
		[]byte(`{"model":"Doubao-Seed-Code","messages":[{"role":"user","content":"hi"}]}`))
	if channel != "solo_coder" {
		t.Fatalf("channel = %q, want solo_coder", channel)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got["function"] != "solo_coder" || got["model_name"] != "Doubao-Seed-Code__dev" ||
		got["config_source"] != float64(1) || got["session_id"] == "" || got["conversation_id"] == "" {
		t.Fatalf("raw body = %s", body)
	}
	if calls != 1 {
		t.Fatalf("catalog fetch calls = %d, want 1 (cached)", calls)
	}
	// Auto 伪模型回落到真实默认模型。
	autoBody, _ := c.TraePrepareRawBody(context.Background(), a, []byte(`{"model":"Auto","messages":[]}`))
	if !strings.Contains(string(autoBody), `"config_name":"glm-5.3"`) && !strings.Contains(string(autoBody), `"model_name":"`) {
		t.Fatalf("Auto body = %s", autoBody)
	}
}

func TestTraeRawSSEAggregateIgnoresNewEvents(t *testing.T) {
	got, err := TraeAggregate(strings.NewReader(traeRawSSEFixture), "glm-5.3")
	if err != nil {
		t.Fatalf("TraeAggregate: %v", err)
	}
	choices := got["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "OK" {
		t.Fatalf("content = %v, want OK", msg["content"])
	}
	if msg["reasoning_content"] != "The user said hi" {
		t.Fatalf("reasoning = %v", msg["reasoning_content"])
	}
	if got["usage"] == nil {
		t.Fatal("usage missing")
	}
}

func TestTraeStreamError4011IsNotRateLimit(t *testing.T) {
	e := &TraeStreamError{Code: 4011, Msg: "exceeded the rate limit"}
	if e.Kind() != ErrChannelRefused {
		t.Fatalf("4011 kind = %v, want ErrChannelRefused", e.Kind())
	}
	if k := TraeClassify(200, `{"code":4011,"message":"rate limit"}`); k != ErrChannelRefused {
		t.Fatalf("TraeClassify(200, 4011) = %v, want ErrChannelRefused", k)
	}
	if k := TraeClassify(429, `{"code":4011,"message":"rate limit"}`); k != ErrSoftRate {
		t.Fatalf("TraeClassify(429, 4011) = %v, want ErrSoftRate", k)
	}
}

// 确保 trae_sse.go 的流式归一化也能消费 raw_chat v2 新事件序列。
func TestTraeRawSSEStreamConvert(t *testing.T) {
	rec := httptest.NewRecorder()
	err := TraeStreamToOpenAI(rec, strings.NewReader(traeRawSSEFixture), "glm-5.3", func(se *TraeStreamError) {
		t.Fatalf("unexpected stream error: %v", se)
	})
	if err != nil {
		t.Fatalf("TraeStreamToOpenAI: %v", err)
	}
	out := rec.Body.String()
	if !strings.Contains(out, `"OK"`) || !strings.Contains(out, `"The user said hi"`) {
		t.Fatalf("converted SSE missing content/reasoning: %s", out)
	}
}
