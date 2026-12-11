package panel

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/custom"
)

type customTestEnv struct {
	p     *Panel
	provs []custom.Provider
}

func newCustomTestEnv(t *testing.T) *customTestEnv {
	t.Helper()
	env := &customTestEnv{}
	env.p = New(Config{
		Version: "test",
		APIKey:  "test-key",
		CustomProviders: func() []custom.Provider {
			return env.provs
		},
		SaveCustom: func(list []custom.Provider) ([]string, error) {
			norm, err := custom.Normalize(list)
			if err != nil {
				return nil, err
			}
			env.provs = norm
			return nil, nil
		},
		CustomState: custom.NewRuntimeState(""),
	})
	return env
}

func (e *customTestEnv) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.p.ServeHTTP(rec, req)
	return rec
}

func TestCustomProviderCreateMasksKey(t *testing.T) {
	env := newCustomTestEnv(t)
	body := `{"name":"t","base_url":"https://api.example.com/v1","protocol":"chat",
	  "auth":{"type":"bearer","keys":[{"id":"k1","value":"sk-123456"}]},
	  "models":[{"name":"glm-4.6","id":"glm-4.6"}]}`
	rec := env.do(t, "POST", "/panel/api/custom/providers", body)
	if rec.Code != 200 {
		t.Fatalf("create status = %d body=%s", rec.Code, rec.Body.String())
	}
	if len(env.provs) != 1 || env.provs[0].Auth.Keys[0].Value != "sk-123456" {
		t.Fatalf("saved = %+v", env.provs)
	}
	rec = env.do(t, "GET", "/panel/api/custom/providers", "")
	got := rec.Body.String()
	if strings.Contains(got, "sk-123456") || !strings.Contains(got, "••••3456") {
		t.Fatalf("GET leaked or missed mask: %s", got)
	}
}

func TestCustomProviderUpdateKeepsMaskedKey(t *testing.T) {
	env := newCustomTestEnv(t)
	body := `{"name":"t","base_url":"https://api.example.com/v1","protocol":"chat",
	  "auth":{"type":"bearer","keys":[{"id":"k1","value":"sk-abcdef"}]},
	  "models":[{"name":"glm-4.6","id":"glm-4.6"}]}`
	if rec := env.do(t, "POST", "/panel/api/custom/providers", body); rec.Code != 200 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	id := env.provs[0].ID
	put := `{"id":"` + id + `","name":"t","base_url":"https://api.example.com/v1","protocol":"chat",
	  "auth":{"type":"bearer","keys":[{"id":"k1","value":"••••cdef"}]},
	  "models":[{"name":"glm-4.7","id":"glm-4.7"}]}`
	if rec := env.do(t, "PUT", "/panel/api/custom/providers/"+id, put); rec.Code != 200 {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if env.provs[0].Auth.Keys[0].Value != "sk-abcdef" {
		t.Fatalf("masked key not restored: %+v", env.provs[0].Auth.Keys)
	}
	if env.provs[0].Models[0].Name != "glm-4.7" {
		t.Fatalf("models = %+v", env.provs[0].Models)
	}
}

func TestCustomProviderDuplicateNameRejected(t *testing.T) {
	env := newCustomTestEnv(t)
	body := `{"name":"t","base_url":"https://api.example.com/v1","protocol":"chat",
	  "auth":{"type":"none"},"models":[{"name":"glm","id":"glm-4.6"}]}`
	if rec := env.do(t, "POST", "/panel/api/custom/providers", body); rec.Code != 200 {
		t.Fatalf("first create: %d %s", rec.Code, rec.Body.String())
	}
	dup := `{"name":"t2","base_url":"https://api2.example.com/v1","protocol":"chat",
	  "auth":{"type":"none"},"models":[{"name":"glm","id":"glm-4.6"}]}`
	rec := env.do(t, "POST", "/panel/api/custom/providers", dup)
	if rec.Code != 400 {
		t.Fatalf("duplicate should be 400, got %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "已被连接") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestCustomModelEntries(t *testing.T) {
	env := newCustomTestEnv(t)
	body := `{"name":"t","base_url":"https://api.example.com/v1","protocol":"responses",
	  "auth":{"type":"none"},"models":[{"name":"glm","id":"glm-4.6","context_length":128000,"supports_tool_call":true}]}`
	if rec := env.do(t, "POST", "/panel/api/custom/providers", body); rec.Code != 200 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	reg, err := custom.NewRegistry(env.provs)
	if err != nil {
		t.Fatal(err)
	}
	env.p.cfg.Custom = reg
	entries := env.p.customModelEntries()
	if len(entries) != 1 {
		t.Fatalf("entries = %d", len(entries))
	}
	if entries[0]["id"] != "custom:glm" || entries[0]["provider"] != "custom" {
		t.Fatalf("entry = %#v", entries[0])
	}
	if entries[0]["protocol"] != "responses" {
		t.Fatalf("protocol = %v", entries[0]["protocol"])
	}
	raw, _ := json.Marshal(entries[0])
	if !strings.Contains(string(raw), `"supports_tool_call":true`) {
		t.Fatalf("entry json = %s", raw)
	}
}
