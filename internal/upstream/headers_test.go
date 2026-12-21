package upstream

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// TestChatHeadersAlwaysSendConversationTrio 回归 issue #190：国际端点收紧通道
// 校验后，缺 X-Conversation-ID 的聊天请求会 400 / 11128（conversation id
// missing）。即使调用方没给会话 ID（零值 ChatMeta），三元组也必须齐全，
// 且兜底 ID 是 32 位 hex。
func TestChatHeadersAlwaysSendConversationTrio(t *testing.T) {
	c := &Client{}
	req, err := http.NewRequest(http.MethodPost, "https://example.com/v2/chat/completions", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.ChatHeaders(req, testAuth(), "", ChatMeta{})

	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for _, h := range []string{
		"X-Conversation-ID",
		"X-Conversation-Request-ID",
		"X-Conversation-Message-ID",
	} {
		v := req.Header.Get(h)
		if v == "" {
			t.Fatalf("%s missing (通道校验会拒绝缺少会话三元组的请求)", h)
		}
		if !hex32.MatchString(v) {
			t.Errorf("%s = %q, want 32 hex", h, v)
		}
	}

	// 兜底会话 ID 每次请求新生成（不是常量），且与 request/message ID 不冲突。
	req2, _ := http.NewRequest(http.MethodPost, "https://example.com/v2/chat/completions", nil)
	c.ChatHeaders(req2, testAuth(), "", ChatMeta{})
	if req.Header.Get("X-Conversation-ID") == req2.Header.Get("X-Conversation-ID") {
		t.Error("fallback X-Conversation-ID should be fresh per request")
	}
}

// TestChatHeadersPreservesConversationID 入站带来的会话 ID 优先透传，不被兜底覆盖。
func TestChatHeadersPreservesConversationID(t *testing.T) {
	c := &Client{}
	req, _ := http.NewRequest(http.MethodPost, "https://example.com/v2/chat/completions", nil)
	const conv = "0123456789abcdef0123456789abcdef"
	c.ChatHeaders(req, testAuth(), "", ChatMeta{ConversationID: conv})
	if got := req.Header.Get("X-Conversation-ID"); got != conv {
		t.Errorf("X-Conversation-ID = %q, want supplied %q", got, conv)
	}
}

// testAuth 返回最小的 CN 账号（ChatHeaders 会读 UID/凭证，nil 会解引用）。
func testAuth() *auth.Auth {
	return &auth.Auth{UID: "u1", AccessToken: "at"}
}

// TestChatHeadersIdentityHeaders 对齐官方 runIdentityHeaders：企业切换账号的
// X-Auth-Method / X-Id-Source / X-Userinfo(base64) 必须注入，缺这些头会让上游
// 网关层把企业会话判为 401 invalid_token。同时验证 X-Userinfo 解码后的字段。
func TestChatHeadersIdentityHeaders(t *testing.T) {
	c := &Client{}
	a := &auth.Auth{
		UID:          "u1",
		AccessToken:  "at",
		EnterpriseID: "ent-1",
		Method:       "enterprise_switch",
		IDSource:     "wecom",
	}
	req, _ := http.NewRequest(http.MethodPost, "https://example.com/v2/chat/completions", nil)
	c.ChatHeaders(req, a, "", ChatMeta{})

	if got := req.Header.Get("X-Auth-Method"); got != "enterprise_switch" {
		t.Errorf("X-Auth-Method = %q, want enterprise_switch", got)
	}
	if got := req.Header.Get("X-Id-Source"); got != "wecom" {
		t.Errorf("X-Id-Source = %q, want wecom", got)
	}
	ui := req.Header.Get("X-Userinfo")
	if ui == "" {
		t.Fatal("X-Userinfo missing")
	}
	raw, err := base64.StdEncoding.DecodeString(ui)
	if err != nil {
		t.Fatalf("X-Userinfo not base64: %v", err)
	}
	var info struct {
		UIN         string `json:"uin"`
		OwnerUIN    string `json:"owner_uin"`
		IDSource    string `json:"id_source"`
		TokenSource string `json:"token_source"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("X-Userinfo not JSON: %v (%s)", err, raw)
	}
	if info.UIN != "u1" || info.OwnerUIN != "ent-1" || info.IDSource != "wecom" || info.TokenSource != "enterprise_switch" {
		t.Errorf("X-Userinfo payload = %+v", info)
	}
}

// TestChatHeadersIdentityHeadersOmitted 纯个人号（无企业/身份元数据）不注入
// X-Userinfo，避免发空身份声明（对齐官方条件 + 零回归）。
func TestChatHeadersIdentityHeadersOmitted(t *testing.T) {
	c := &Client{}
	req, _ := http.NewRequest(http.MethodPost, "https://example.com/v2/chat/completions", nil)
	c.ChatHeaders(req, testAuth(), "", ChatMeta{})
	for _, h := range []string{"X-Auth-Method", "X-Id-Source", "X-Userinfo"} {
		if got := req.Header.Get(h); got != "" {
			t.Errorf("%s = %q, want omitted for personal account", h, got)
		}
	}
}
