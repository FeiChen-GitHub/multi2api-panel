package upstream

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// TestChatHeadersAlwaysSendConversationTrio 回归 issue #190：国际端点（global）收紧
// 通道校验后，缺 X-Conversation-ID 的聊天请求会 400 / 11128（conversation id
// missing）。即使调用方没给会话 ID（零值 ChatMeta），三元组也必须齐全，
// 且兜底 ID 是 32 位 hex。CN 区已对齐官方精简头（不发会话头族），故用 global 账号测。
func TestChatHeadersAlwaysSendConversationTrio(t *testing.T) {
	c := &Client{}
	req, err := http.NewRequest(http.MethodPost, "https://example.com/v2/chat/completions", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.ChatHeaders(req, globalTestAuth(), "", ChatMeta{})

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
	c.ChatHeaders(req2, globalTestAuth(), "", ChatMeta{})
	if req.Header.Get("X-Conversation-ID") == req2.Header.Get("X-Conversation-ID") {
		t.Error("fallback X-Conversation-ID should be fresh per request")
	}
}

// TestChatHeadersPreservesConversationID 入站带来的会话 ID 优先透传，不被兜底覆盖（global）。
func TestChatHeadersPreservesConversationID(t *testing.T) {
	c := &Client{}
	req, _ := http.NewRequest(http.MethodPost, "https://example.com/v2/chat/completions", nil)
	const conv = "0123456789abcdef0123456789abcdef"
	c.ChatHeaders(req, globalTestAuth(), "", ChatMeta{ConversationID: conv})
	if got := req.Header.Get("X-Conversation-ID"); got != conv {
		t.Errorf("X-Conversation-ID = %q, want supplied %q", got, conv)
	}
}

// testAuth 返回最小的 CN 账号（ChatHeaders 会读 UID/凭证，nil 会解引用）。
func testAuth() *auth.Auth {
	return &auth.Auth{UID: "u1", AccessToken: "at"}
}

// globalTestAuth 返回最小的 global 账号（domain 命中 .workbuddy.ai → IsGlobal()=true）。
// 会话头族 / 身份头族 / X-IDE-* 只在 global 区注入，相关回归测试需用此账号。
func globalTestAuth() *auth.Auth {
	return &auth.Auth{UID: "u1", AccessToken: "at", Domain: "www.workbuddy.ai"}
}

// TestOfficialCNChatHeaders CN 区 chat 出站必须严格对齐官方桌面端精简头集合（PR279）：
// 只发 authorization/user-agent/x-domain/x-product/x-request-id/x-user-id
// + content-type/accept。多带官方不发的头会导致「首次 200、随后 401」（会话被吊销）。
func TestOfficialCNChatHeaders(t *testing.T) {
	c := &Client{}
	a := &auth.Auth{UID: "u1", AccessToken: "at", Domain: "www.workbuddy.cn"}
	req, _ := http.NewRequest(http.MethodPost, "https://www.workbuddy.cn/v2/chat/completions", nil)
	c.ChatHeaders(req, a, "1.2.3.4", ChatMeta{ConversationID: "0123456789abcdef0123456789abcdef"})

	get := func(k string) string { return req.Header.Get(k) }
	if got := get("Authorization"); got != "Bearer at" {
		t.Errorf("Authorization = %q, want Bearer at", got)
	}
	if got := get("X-Domain"); got != "www.workbuddy.cn" {
		t.Errorf("X-Domain = %q, want www.workbuddy.cn (官方固定值)", got)
	}
	if got := get("X-Product"); got != "SaaS" {
		t.Errorf("X-Product = %q, want SaaS", got)
	}
	if got := get("X-User-Id"); got != "u1" {
		t.Errorf("X-User-Id = %q, want u1", got)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(get("X-Request-ID")) {
		t.Errorf("X-Request-ID = %q, want 32 hex", get("X-Request-ID"))
	}
	// UA 对齐官方桌面端 5.8.3（PR #279 / 84afd97）：旧 5.5.4/2.137.1 与官方精简头
	// 组合不一致，仍会被边缘网关判为「非真实客户端」并吊销会话。
	if got := get("User-Agent"); got != "WorkBuddy/5.8.3 WorkBuddy/5.8.3 CLI/2.161.0" {
		t.Errorf("User-Agent = %q, want official desktop 5.8.3/2.161.0", got)
	}
	// 官方 CN 不发的头一律不得出现（多带会被判非真实客户端 → 会话吊销）。
	for _, h := range []string{
		"X-Conversation-ID", "X-Conversation-Request-ID", "X-Conversation-Message-ID",
		"X-Auth-Method", "X-Id-Source", "X-Userinfo",
		"X-IDE-Name", "X-IDE-Type", "X-IDE-Version", "X-Agent-Purpose",
		"X-Machine-ID", "X-Session-ID", "X-Device-Token",
		"Origin", "Referer", "X-Requested-With", "Accept-Language",
		"X-CodeBuddy-Request", "X-Enterprise-Id", "X-No-Enterprise-Id",
		"X-Forwarded-For", "X-Real-IP", "X-Client-IP",
		"X-B3-TraceId", "X-B3-SpanId", "X-Trace-ID", "X-Root-Request-ID",
		"X-Refresh-Token",
	} {
		if got := get(h); got != "" {
			t.Errorf("CN chat 不应携带 %s = %q", h, got)
		}
	}
}

// TestChatHeadersIdentityHeaders 对齐官方 runIdentityHeaders：global 区企业切换账号的
// X-Auth-Method / X-Id-Source / X-Userinfo(base64) 必须注入，缺这些头会让上游
// 网关层把企业会话判为 401 invalid_token。同时验证 X-Userinfo 解码后的字段。
// CN 区已对齐官方精简头（不发身份头族），故用 global 账号测。
func TestChatHeadersIdentityHeaders(t *testing.T) {
	c := &Client{}
	a := &auth.Auth{
		UID:          "u1",
		AccessToken:  "at",
		Domain:       "www.workbuddy.ai",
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

// TestChatHeadersIdentityHeadersOmitted global 区纯个人号（无企业/身份元数据）
// 不注入 X-Userinfo，避免发空身份声明（对齐官方条件 + 零回归）。
func TestChatHeadersIdentityHeadersOmitted(t *testing.T) {
	c := &Client{}
	req, _ := http.NewRequest(http.MethodPost, "https://example.com/v2/chat/completions", nil)
	c.ChatHeaders(req, globalTestAuth(), "", ChatMeta{})
	for _, h := range []string{"X-Auth-Method", "X-Id-Source", "X-Userinfo"} {
		if got := req.Header.Get(h); got != "" {
			t.Errorf("%s = %q, want omitted for personal account", h, got)
		}
	}
}

// TestCNChatBaseMatchesOfficialDesktop 对齐 PR #279（84afd97）：CN chat 默认 host
// 必须是 https://www.workbuddy.cn（与 officialCNChatHeaders 的 X-Domain 一致），
// 而 CLI 上报/差旅域 ChatBaseCN 仍为 copilot.tencent.com，避免误伤非 chat 接口。
// 仅注入 ChatBaseCN 的自定义构造（大量单测 mock）则回落 ChatBaseCN，保持兼容。
func TestCNChatBaseMatchesOfficialDesktop(t *testing.T) {
	c := New()
	a := &auth.Auth{UID: "u1", AccessToken: "at", Domain: "www.workbuddy.cn"}
	if got := c.chatBase(a); got != "https://www.workbuddy.cn" {
		t.Errorf("CN chat base = %q, want https://www.workbuddy.cn", got)
	}
	if got := c.ChatBaseCN; got != "https://copilot.tencent.com" {
		t.Errorf("CLI-domain ChatBaseCN = %q, want https://copilot.tencent.com", got)
	}
	if paths := c.chatPaths(a); len(paths) != 1 || paths[0] != "/v2/chat/completions" {
		t.Errorf("CN chat paths = %v, want [/v2/chat/completions]", paths)
	}
	fallback := &Client{ChatBaseCN: "https://mock.example"}
	if got := fallback.chatBase(a); got != "https://mock.example" {
		t.Errorf("custom ChatBaseCN fallback = %q, want https://mock.example", got)
	}
	// 显式装配 cn.chat_base（哪怕等于默认 CLI 域）必须被完全尊重。
	explicit := &Client{ChatBaseCN: defaultChatBaseCNCLI, ChatBaseCNChat: defaultChatBaseCNCLI}
	if got := explicit.chatBase(a); got != defaultChatBaseCNCLI {
		t.Errorf("explicit cn.chat_base = %q, want %q", got, defaultChatBaseCNCLI)
	}
	// cn.chat_base 显式切到 www.workbuddy.cn 时，refresh 端点仍留在 CLI/登录域，
	// 否则刷新请求形态偏移会触发边缘风控吊销会话。
	configured := &Client{ChatBaseCN: defaultChatBaseCNCLI, ChatBaseCNChat: "https://www.workbuddy.cn"}
	if got := configured.refreshBase(a); got != defaultChatBaseCNCLI {
		t.Errorf("CN refresh base = %q, want %q", got, defaultChatBaseCNCLI)
	}
}
