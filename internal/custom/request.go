package custom

import (
	"encoding/json"
	"fmt"
)

// normalizeContentParts 把 messages[].content 数组里的 Responses 风格 part
// 归一成 chat/completions 认识的形态。只做能精确对应、语义等价的两类转换，
// 其余 part（含 Responses 专有的 file_id 图片引用）一律原样保留，不做半转换：
//   - input_text / output_text → text（chat 的正文 part 只有 text）
//   - input_image（image_url 为字符串）→ image_url（image_url 为对象）
func normalizeContentParts(obj map[string]any) {
	for _, raw := range listOf(obj["messages"]) {
		m := mapOf(raw)
		if m == nil {
			continue
		}
		parts, ok := m["content"].([]any)
		if !ok {
			continue
		}
		for _, pr := range parts {
			p := mapOf(pr)
			if p == nil {
				continue
			}
			switch strOf(p["type"]) {
			case "input_text", "output_text":
				p["type"] = "text"
			case "input_image":
				// Responses: {"type":"input_image","image_url":"https://…","detail":"high"}
				// chat:      {"type":"image_url","image_url":{"url":"https://…","detail":"high"}}
				// 只在 image_url 是字符串时转换；file_id 等形态无法直译，保持原样。
				if s, ok := p["image_url"].(string); ok && s != "" {
					img := map[string]any{"url": s}
					if d, ok := p["detail"].(string); ok && d != "" {
						img["detail"] = d
						delete(p, "detail")
					}
					p["type"] = "image_url"
					p["image_url"] = img
				}
			}
		}
	}
}

// FullName 对外完整模型名。
func FullName(name string) string { return "custom:" + name }

// BuildBody 把入站 chat 形状请求体改写成上游请求体：
//   - chat 协议：model 改写为上游 ID + 思考字段按风格适配 + 可选 stream_options；
//   - responses 协议：整体转换为 Responses 请求（ChatToResponses）。
func BuildBody(p *Provider, m *ModelConfig, body []byte, stream bool) ([]byte, error) {
	if p == nil || m == nil {
		return nil, fmt.Errorf("custom: nil provider/model")
	}
	if p.Protocol == ProtocolResponses {
		return ChatToResponses(body, m.ID, p.Features.EffortStyle, m.Efforts, m.DefaultEffort)
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, fmt.Errorf("invalid request body: %w", err)
	}
	obj["model"] = m.ID
	// 兼容 DSH/Codex 把 Responses 风格的 content parts（input_text/output_text）
	// 发到 chat 端点的情况：上游 chat/completions 只认 text/image_url，
	// input_text 会被 qwen3.5 等上游静默吞成 200 空响应（客户端报 no content）。
	normalizeContentParts(obj)
	ApplyChatEffort(obj, p.Features.EffortStyle, m.Efforts, m.DefaultEffort)
	if stream && (p.Features.SendStreamOptions == nil || *p.Features.SendStreamOptions) {
		so := mapOf(obj["stream_options"])
		if so == nil {
			so = map[string]any{}
		}
		so["include_usage"] = true
		obj["stream_options"] = so
	}
	return json.Marshal(obj)
}
