package main

import (
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/custom"
)

func TestParseConfigCustomProviders(t *testing.T) {
	raw := `{"custom_providers":[{"base_url":"http://127.0.0.1:11434/v1","models":[{"name":"qwen3-32b","id":"qwen3:32b"}]}]}`
	c, err := ParseConfig([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if len(c.CustomProviders) != 1 {
		t.Fatalf("providers = %d", len(c.CustomProviders))
	}
	p := c.CustomProviders[0]
	if p.Name != "127.0.0.1:11434" || p.Kind != "local" || p.Protocol != custom.ProtocolChat {
		t.Fatalf("normalized provider = %+v", p)
	}
	if p.Timeout.Header != "300s" {
		t.Fatalf("header timeout = %q", p.Timeout.Header)
	}
	if p.Models[0].Name != "qwen3-32b" || p.Models[0].ID != "qwen3:32b" {
		t.Fatalf("model = %+v", p.Models[0])
	}
}

func TestParseConfigCustomDuplicateNameRejected(t *testing.T) {
	raw := `{"custom_providers":[
	  {"base_url":"https://a.example.com/v1","models":[{"name":"glm","id":"glm-4.6"}]},
	  {"base_url":"https://b.example.com/v1","models":[{"name":"glm","id":"glm-4.6"}]}
	]}`
	_, err := ParseConfig([]byte(raw))
	if err == nil || !strings.Contains(err.Error(), "已被连接") {
		t.Fatalf("expected duplicate name error, got %v", err)
	}
}

func TestParseConfigCustomResponsesProtocol(t *testing.T) {
	raw := `{"custom_providers":[{"base_url":"https://a.example.com/v1","protocol":"responses","auth":{"type":"bearer","keys":[{"value":"sk-x"}]},"models":[{"name":"m","id":"m"}]}]}`
	c, err := ParseConfig([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	p := c.CustomProviders[0]
	if p.Protocol != custom.ProtocolResponses {
		t.Fatalf("protocol = %q", p.Protocol)
	}
	if p.Auth.Keys[0].ID != "k1" {
		t.Fatalf("key id = %q", p.Auth.Keys[0].ID)
	}
	if p.Features.EffortStyle != custom.EffortNone {
		t.Fatalf("effort style = %q", p.Features.EffortStyle)
	}
}
