package upstream

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// TestCatalogCNHeadersAndDiag 吸收 TraeWorkAssistant 80aa03aa / 37f3d30b：
//  1. CN 模型目录与 CN chat 同源，复用官方精简 8 头（仅 Accept 改为 application/json），
//     不携带 CommonHeaders 的 Origin/Referer/X-IDE-* / 设备头，避免触发会话吊销风控；
//  2. 目录非 200 时错误里附脱敏出站身份（uid 前缀+长度、region、domain、base），
//     uid 完整值绝不落日志，疑似本地池键（wb-）显式标注，401 无需抓包即可归因。
func TestCatalogCNHeadersAndDiag(t *testing.T) {
	const realUID = "729e4cf4-cf98-411e-bbc3-9141d6e9c6a6"
	var gotHeader http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/console/enterprises/personal/models" {
			gotHeader = r.Header.Clone()
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`<html><title>401 Authorization Required</title></html>`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"data":{"models":[]}}`))
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), ChatBaseCNChat: srv.URL, ChatBaseCN: srv.URL}
	a := &auth.Auth{UID: realUID, AccessToken: "at", Domain: "www.workbuddy.cn"}
	_, err := c.fetchEnterpriseModels(a)
	if err == nil {
		t.Fatal("expected error on 401")
	}
	if gotHeader == nil {
		t.Fatal("catalog request not received")
	}
	wantHeaders := []string{
		"Content-Type", "Accept", "User-Agent", "Authorization",
		"X-Domain", "X-Product", "X-Request-ID", "X-User-Id",
	}
	// Go http.Transport 会自动补 Accept-Encoding: gzip，排除该自动头后应严格等于 8 个。
	explicit := gotHeader.Clone()
	explicit.Del("Accept-Encoding")
	if len(explicit) != len(wantHeaders) {
		t.Errorf("CN catalog explicit header count = %d (%v), want exactly %d", len(explicit), explicit, len(wantHeaders))
	}
	for _, h := range wantHeaders {
		if gotHeader.Get(h) == "" {
			t.Errorf("missing header %s", h)
		}
	}
	if got := gotHeader.Get("Accept"); got != "application/json" {
		t.Errorf("Accept = %q, want application/json", got)
	}
	if got := gotHeader.Get("X-User-Id"); got != realUID {
		t.Errorf("X-User-Id = %q, want real uid %q", got, realUID)
	}
	if got := gotHeader.Get("X-Domain"); got != "www.workbuddy.cn" {
		t.Errorf("X-Domain = %q, want www.workbuddy.cn", got)
	}
	for _, forbidden := range []string{"Origin", "Referer", "X-CodeBuddy-Request", "X-Machine-ID", "X-Session-ID", "X-Requested-With"} {
		if gotHeader.Get(forbidden) != "" {
			t.Errorf("forbidden CN header %s = %q", forbidden, gotHeader.Get(forbidden))
		}
	}
	msg := err.Error()
	if !strings.Contains(msg, "[出站: uid=729e4cf4…(len=36) region=cn domain=www.workbuddy.cn") {
		t.Errorf("diagnostic missing sanitized identity: %q", msg)
	}
	if strings.Contains(msg, realUID) {
		t.Errorf("diagnostic leaked full uid: %q", msg)
	}
}

func TestModelsErrorDiagPoolKey(t *testing.T) {
	msg := modelsErrorDiag(&auth.Auth{UID: "wb-cbec8f8cdb81"}, "https://www.workbuddy.cn")
	if !strings.Contains(msg, "疑似本地池键") {
		t.Errorf("pool-key annotation missing: %q", msg)
	}
	if !strings.Contains(msg, "region=cn") || !strings.Contains(msg, "domain=<空>") {
		t.Errorf("region/domain hint missing: %q", msg)
	}
	// v3/config 非 200 同样带诊断（UA 敏感的既有头集合保持不动）。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":401}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), ChatBaseCNChat: srv.URL}
	_, err := c.fetchV3ConfigModelMap(&auth.Auth{UID: "wb-cbec8f8cdb81", AccessToken: "at"}, "")
	if err == nil || !strings.Contains(err.Error(), "[出站: uid=wb-cbec8f8cdb81(疑似本地池键") {
		t.Errorf("v3/config diagnostic missing: %v", err)
	}
}
