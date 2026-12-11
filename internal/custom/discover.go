package custom

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
)

// ListModels 拉取上游模型列表（GET {base}/models）。仅用于"发现候选"，
// 不会自动启用任何模型（未声明不路由）。
func (c *Client) ListModels(ctx context.Context, p *Provider, key *KeyConfig) ([]string, error) {
	if p == nil {
		return nil, fmt.Errorf("nil provider")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointPath(p, key, "/models"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "multi2api-custom/1.0")
	applyAuthHeaders(req, p, key)
	for k, v := range p.Headers {
		req.Header.Set(k, v)
	}
	resp, err := c.clientFor(p).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("上游 %d: %s", resp.StatusCode, ErrorBodyMessage(raw))
	}
	var obj struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("解析模型列表失败: %w", err)
	}
	out := make([]string, 0, len(obj.Data))
	seen := map[string]bool{}
	for _, m := range obj.Data {
		if m.ID == "" || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		out = append(out, m.ID)
	}
	sort.Strings(out)
	return out, nil
}
