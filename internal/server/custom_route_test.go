package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/custom"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// customTestHandler 构造一个只含自定义连接的 handler（池为空）。
func customTestHandler(t *testing.T, protocol custom.Protocol, upstreamURL string) *Handler {
	t.Helper()
	reg, err := custom.NewRegistry([]custom.Provider{{
		Name:     "test",
		BaseURL:  upstreamURL + "/v1",
		Protocol: protocol,
		Models:   []custom.ModelConfig{{Name: "m", ID: "up-1"}},
	}})
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	return NewHandler(Config{
		Upstream:     upstream.New(),
		Custom:       reg,
		CustomState:  custom.NewRuntimeState(""),
		CustomClient: custom.NewClient(),
	})
}

func doChat(t *testing.T, h *Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestCustomChatPassthroughNonStream(t *testing.T) {
	var gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		gotModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"up-1","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	}))
	defer srv.Close()

	h := customTestHandler(t, custom.ProtocolChat, srv.URL)
	rec := doChat(t, h, "/v1/chat/completions", `{"model":"custom:m","messages":[{"role":"user","content":"hello"}]}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if gotModel != "up-1" {
		t.Fatalf("upstream model = %q", gotModel)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["model"] != "custom:m" {
		t.Fatalf("response model = %v", out["model"])
	}
	if !strings.Contains(rec.Body.String(), `"content":"hi"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestCustomChatStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"he\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"llo\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"total_tokens\":3}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	h := customTestHandler(t, custom.ProtocolChat, srv.URL)
	rec := doChat(t, h, "/v1/chat/completions", `{"model":"custom:m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"content":"he"`) || !strings.Contains(body, `"content":"llo"`) {
		t.Fatalf("stream body = %s", body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("missing DONE: %s", body)
	}
}

func TestCustomResponsesUpstreamFromChat(t *testing.T) {
	var gotReq map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("path = %s", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotReq)
		fmt.Fprint(w, `{"id":"resp_1","object":"response","status":"completed","model":"up-1","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}`)
	}))
	defer srv.Close()

	h := customTestHandler(t, custom.ProtocolResponses, srv.URL)
	rec := doChat(t, h, "/v1/chat/completions", `{"model":"custom:m","messages":[{"role":"user","content":"hi"}],"max_tokens":64}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if gotReq["model"] != "up-1" {
		t.Fatalf("upstream model = %v", gotReq["model"])
	}
	if gotReq["max_output_tokens"] != float64(64) {
		t.Fatalf("max_output_tokens = %v", gotReq["max_output_tokens"])
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["object"] != "chat.completion" {
		t.Fatalf("object = %v", out["object"])
	}
	if !strings.Contains(rec.Body.String(), `"content":"hello"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestCustomResponsesStreamToChat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"he\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"llo\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":2,\"total_tokens\":3}}}\n\n")
	}))
	defer srv.Close()

	h := customTestHandler(t, custom.ProtocolResponses, srv.URL)
	rec := doChat(t, h, "/v1/chat/completions", `{"model":"custom:m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := rec.Body.String()
	if !strings.Contains(body, `"content":"he"`) || !strings.Contains(body, `"content":"llo"`) {
		t.Fatalf("body = %s", body)
	}
	if !strings.Contains(body, `"total_tokens":3`) {
		t.Fatalf("usage missing: %s", body)
	}
}

func TestCustomUnknownModel(t *testing.T) {
	h := customTestHandler(t, custom.ProtocolChat, "http://127.0.0.1:1")
	rec := doChat(t, h, "/v1/chat/completions", `{"model":"custom:nope","messages":[]}`)
	if rec.Code != 400 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "model_unavailable") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestCustomResponsesPassthrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("path = %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"id":"resp_2","object":"response","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":0,"total_tokens":1}}`)
	}))
	defer srv.Close()
	h := customTestHandler(t, custom.ProtocolResponses, srv.URL)
	rec := doChat(t, h, "/v1/responses", `{"model":"custom:m","input":"hi"}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"object":"response"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestCustomKeyRotationOn429(t *testing.T) {
	seen := make([]string, 0, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		seen = append(seen, auth)
		if auth == "Bearer bad" {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		fmt.Fprint(w, `{"id":"c1","object":"chat.completion","model":"up-1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	reg, err := custom.NewRegistry([]custom.Provider{{
		Name:    "rot",
		BaseURL: srv.URL + "/v1",
		Auth: custom.AuthConfig{Type: "bearer", Keys: []custom.KeyConfig{
			{ID: "k1", Value: "bad"}, {ID: "k2", Value: "good"},
		}},
		Models: []custom.ModelConfig{{Name: "m", ID: "up-1"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	state := custom.NewRuntimeState("")
	h := NewHandler(Config{
		Upstream:     upstream.New(),
		Custom:       reg,
		CustomState:  state,
		CustomClient: custom.NewClient(),
	})
	rec := doChat(t, h, "/v1/chat/completions", `{"model":"custom:m","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if len(seen) != 2 || seen[0] != "Bearer bad" || seen[1] != "Bearer good" {
		t.Fatalf("seen = %v", seen)
	}
	st := state.Status(reg.Snapshot().Providers()[0].ID)
	if ks := st.Keys["k1"]; !ks.Cooling(time.Now()) {
		t.Fatalf("k1 should be cooling: %+v", ks)
	}
}

func TestCustomSingleKey429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(429)
		fmt.Fprint(w, `{"error":{"message":"rate limited"}}`)
	}))
	defer srv.Close()
	reg, err := custom.NewRegistry([]custom.Provider{{
		Name:    "one",
		BaseURL: srv.URL + "/v1",
		Auth:    custom.AuthConfig{Type: "bearer", Keys: []custom.KeyConfig{{ID: "k1", Value: "x"}}},
		Models:  []custom.ModelConfig{{Name: "m", ID: "up-1"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Config{Upstream: upstream.New(), Custom: reg, CustomState: custom.NewRuntimeState(""), CustomClient: custom.NewClient()})
	rec := doChat(t, h, "/v1/chat/completions", `{"model":"custom:m","messages":[]}`)
	if rec.Code != 429 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "custom_rate_limited") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestCustomResponsesInboundChatUpstreamStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	h := customTestHandler(t, custom.ProtocolChat, srv.URL)
	rec := doChat(t, h, "/v1/responses", `{"model":"custom:m","input":"hi","stream":true}`)
	body := rec.Body.String()
	if !strings.Contains(body, "response.output_text.delta") {
		t.Fatalf("missing responses event: %s", body)
	}
}

func TestCustomResponsesUpstreamStreamNoDone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
	}))
	defer srv.Close()
	h := customTestHandler(t, custom.ProtocolResponses, srv.URL)
	rec := doChat(t, h, "/v1/responses", `{"model":"custom:m","input":"hi","stream":true}`)
	body := rec.Body.String()
	if !strings.Contains(body, "response.output_text.delta") {
		t.Fatalf("missing raw event: %s", body)
	}
	if strings.Contains(body, "[DONE]") {
		t.Fatalf("responses passthrough must not append DONE: %s", body)
	}
}

// 上游 200 + 空响应体（真实上游在 prompt+max_tokens 超合并预算时会这样）：
// 网关必须报 custom_upstream_empty，而不是把空流透传给客户端。
func TestCustomEmptyUpstreamNonStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	h := customTestHandler(t, custom.ProtocolChat, srv.URL)
	rec := doChat(t, h, "/v1/chat/completions",
		`{"model":"custom:m","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "custom_upstream_empty") {
		t.Fatalf("body missing custom_upstream_empty: %s", rec.Body.String())
	}
}

func TestCustomEmptyUpstreamStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	h := customTestHandler(t, custom.ProtocolChat, srv.URL)
	rec := doChat(t, h, "/v1/chat/completions",
		`{"model":"custom:m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "custom_upstream_empty") {
		t.Fatalf("body missing custom_upstream_empty: %s", rec.Body.String())
	}
}

// empty_guard=false：恢复旧行为，空流不拦截（供"上游先回 200 再慢吐字节"的场景）。
func TestCustomEmptyUpstreamGuardDisabled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	off := false
	reg, err := custom.NewRegistry([]custom.Provider{{
		Name:     "test",
		BaseURL:  srv.URL + "/v1",
		Protocol: custom.ProtocolChat,
		Features: custom.FeaturesConfig{EmptyGuard: &off},
		Models:   []custom.ModelConfig{{Name: "m", ID: "up-1"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Config{
		Upstream:     upstream.New(),
		Custom:       reg,
		CustomState:  custom.NewRuntimeState(""),
		CustomClient: custom.NewClient(),
	})
	rec := doChat(t, h, "/v1/chat/completions",
		`{"model":"custom:m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("guard disabled should pass through, got %d body=%s", rec.Code, rec.Body.String())
	}
}
