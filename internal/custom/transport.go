package custom

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client 自定义上游的出站 HTTP 客户端。按连接参数缓存 Transport（复用连接池），
// 配置变更时按签名生成新条目（旧条目自然淘汰，量级等于配置编辑次数）。
type Client struct {
	mu      sync.Mutex
	clients map[string]*http.Client
}

// NewClient 构建出站客户端。
func NewClient() *Client { return &Client{clients: map[string]*http.Client{}} }

func (c *Client) clientFor(p *Provider) *http.Client {
	key := p.ID + "|" + p.Proxy + "|" + p.Timeout.Header + "|" + strconv.FormatBool(p.TLSSkipVerify)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.clients == nil {
		c.clients = map[string]*http.Client{}
	}
	if cl, ok := c.clients[key]; ok {
		return cl
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: p.Timeout.HeaderDuration(),
	}
	if p.TLSSkipVerify {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // #nosec G402 — 用户显式为自签名上游开启
	}
	if p.Proxy != "" {
		if u, err := url.Parse(p.Proxy); err == nil && u.Host != "" {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	cl := &http.Client{
		Transport: tr,
		// 不跟随重定向：302 到别的 host 会把 Authorization 带出去。
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	c.clients[key] = cl
	return cl
}

// endpoint 返回出站 URL（含固定 query 与鉴权 query）。
func endpoint(p *Provider, key *KeyConfig) string {
	path := "/chat/completions"
	if p.Protocol == ProtocolResponses {
		path = "/responses"
	}
	return endpointPath(p, key, path)
}

func endpointPath(p *Provider, key *KeyConfig, path string) string {
	base := strings.TrimRight(p.BaseURL, "/")
	q := url.Values{}
	for k, v := range p.Query {
		q.Set(k, v)
	}
	if p.Auth.Type == "query" && key != nil {
		if val, err := key.KeyValue(); err == nil && val != "" {
			name := p.Auth.QueryParam
			if name == "" {
				name = "api_key"
			}
			q.Set(name, val)
		}
	}
	u := base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// Do 发送一次出站请求。stream 仅影响 Accept 头。
//
// 返回的 resp.Body 已包一层空闲看门狗：超过 p.Timeout.Idle 没有新字节会取消
// 请求（防上游半死不断流把客户端吊死）。
func (c *Client) Do(ctx context.Context, p *Provider, key *KeyConfig, body []byte, stream bool) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint(p, key), bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("User-Agent", "multi2api-custom/1.0")
	applyAuthHeaders(req, p, key)
	for k, v := range p.Headers {
		req.Header.Set(k, v)
	}

	resp, err := c.clientFor(p).Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.Body == nil {
		cancel()
		return resp, nil
	}
	idle := p.Timeout.IdleDuration()
	if idle <= 0 {
		idle = 180 * time.Second
	}
	resp.Body = newIdleBody(resp.Body, cancel, idle)
	return resp, nil
}

// applyAuthHeaders 按连接配置注入鉴权头（query 型在 endpoint 里处理）。
func applyAuthHeaders(req *http.Request, p *Provider, key *KeyConfig) {
	if key == nil {
		return
	}
	val, err := key.KeyValue()
	if err != nil || val == "" {
		return
	}
	switch p.Auth.Type {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+val)
	case "header":
		name := p.Auth.Header
		if name == "" {
			name = "Authorization"
		}
		req.Header.Set(name, val)
	}
}

// ReadErrorBody 读取错误响应体（上限 1 MiB），并保证 Close。
func ReadErrorBody(resp *http.Response) []byte {
	if resp == nil || resp.Body == nil {
		return nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return raw
}

// idleBody 空闲看门狗：每次成功读到字节就重置计时器；超时取消请求上下文。
type idleBody struct {
	rc     io.ReadCloser
	cancel context.CancelFunc
	idle   time.Duration
	timer  *time.Timer
	once   sync.Once
}

func newIdleBody(rc io.ReadCloser, cancel context.CancelFunc, idle time.Duration) *idleBody {
	b := &idleBody{rc: rc, cancel: cancel, idle: idle}
	b.timer = time.AfterFunc(idle, cancel)
	return b
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.timer.Reset(b.idle)
	}
	if err != nil {
		b.timer.Stop()
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.once.Do(func() {
		b.timer.Stop()
		b.cancel()
	})
	return b.rc.Close()
}

// RetryAfter 解析 Retry-After 头（秒或 HTTP 日期），失败返回 0。
func RetryAfter(h http.Header) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		// 常见厂商限流头兜底。
		for _, name := range []string{"x-ratelimit-reset-requests", "x-ratelimit-reset-tokens"} {
			if raw := strings.TrimSpace(h.Get(name)); raw != "" {
				if d, err := time.ParseDuration(normalizeRateReset(raw)); err == nil {
					return d
				}
			}
		}
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// normalizeRateReset 把 "1m30s" / "30s" / "120ms" 这类厂商写法转成可解析形式；
// 已是 Go duration 形态则原样返回。
func normalizeRateReset(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return raw
	}
	if _, err := time.ParseDuration(raw); err == nil {
		return raw
	}
	return raw + "s"
}

// CooldownFor 按状态码与重试头决定该 key 的冷却时长。
func CooldownFor(status int, retryAfter time.Duration, failStreak int) time.Duration {
	switch {
	case status == 401 || status == 403:
		return 24 * time.Hour
	case status == 429:
		if retryAfter > 0 {
			if retryAfter > 30*time.Minute {
				return 30 * time.Minute
			}
			return retryAfter
		}
		base := 60 * time.Second
		if failStreak > 0 {
			base <<= minInt(failStreak, 5)
		}
		if base > 30*time.Minute {
			base = 30 * time.Minute
		}
		return base
	case status == 404:
		return 5 * time.Minute
	case status >= 500:
		base := 30 * time.Second
		if failStreak > 0 {
			base *= time.Duration(minInt(failStreak+1, 10))
		}
		if base > 5*time.Minute {
			base = 5 * time.Minute
		}
		return base
	}
	return 0
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ErrorBodyMessage 把非 JSON 错误体包成可读的单行摘要（面板/日志用）。
func ErrorBodyMessage(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return ""
	}
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
