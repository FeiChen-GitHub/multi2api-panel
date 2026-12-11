// custom.go 面板「自定义模型」CRUD：连接列表、保存、删除、测试连接、拉取模型。
//
// 落盘走 main 注入的 SaveCustom（复用 config.json 的校验/原子写/热应用），
// 本文件只做 HTTP 编排、密钥掩码与运行态拼装。
package panel

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/custom"
)

// maskKey 把密钥打码成 ••••xxxx；保存时该形态视为"未修改"。
func maskKey(v string) string {
	if v == "" {
		return ""
	}
	if len(v) <= 4 {
		return "••••"
	}
	return "••••" + v[len(v)-4:]
}

// isMasked 判断是否为掩码值。
func isMasked(v string) bool { return strings.HasPrefix(v, "••••") }

// providerView 面板列表项：配置 + 运行态 + 掩码密钥。
func (p *Panel) providerView(prov custom.Provider) map[string]any {
	keys := make([]map[string]any, 0, len(prov.Auth.Keys))
	for _, k := range prov.Auth.Keys {
		keys = append(keys, map[string]any{
			"id":        k.ID,
			"label":     k.Label,
			"value":     maskKey(k.Value),
			"has_value": k.Value != "" || k.ValueEnv != "",
			"value_env": k.ValueEnv,
		})
	}
	models := make([]any, 0, len(prov.Models))
	for _, m := range prov.Models {
		// 返回完整模型对象（context/efforts/tags 等）：前端编辑时按名称回填并保留，
		// 避免"只改个名字"把已声明的能力字段洗掉。
		models = append(models, m)
	}
	view := map[string]any{
		"id":              prov.ID,
		"name":            prov.Name,
		"base_url":        prov.BaseURL,
		"protocol":        string(prov.Protocol),
		"kind":            prov.Kind,
		"tls_skip_verify": prov.TLSSkipVerify,
		"enabled":         prov.EnabledNow(),
		"auth_type":       prov.Auth.Type,
		"keys":            keys,
		"models":          models,
		"timeout":         prov.Timeout,
		"limits":          prov.Limits,
		"retry":           prov.Retry,
		"features":        prov.Features,
		"proxy":           prov.Proxy,
		"query":           prov.Query,
		"headers":         prov.Headers,
		"prompt":          prov.Prompt,
		"discover":        prov.Discover,
	}
	if p.cfg.CustomState != nil {
		st := p.cfg.CustomState.Status(prov.ID)
		keyStates := map[string]any{}
		for id, ks := range st.Keys {
			keyStates[id] = map[string]any{
				"cooldown_until": ks.CooldownUntil,
				"cooling":        ks.Cooling(time.Now()),
				"fail_streak":    ks.FailStreak,
				"last_ok":        ks.LastOK,
				"last_err":       ks.LastErr,
			}
		}
		view["key_status"] = keyStates
		if st.LastTest != nil {
			view["last_test"] = st.LastTest
		}
		if st.Discovered != nil {
			view["discovered"] = st.Discovered
		}
	}
	return view
}

func (p *Panel) customList() []custom.Provider {
	if p.cfg.CustomProviders == nil {
		return nil
	}
	return p.cfg.CustomProviders()
}

// customModelEntries 把自定义模型拼成面板模型表条目（与 panelModelEntry 同字段口径）。
// 只在注册表有连接时返回；能力字段三态：未声明（nil）省略，不写 false。
func (p *Panel) customModelEntries() []map[string]any {
	if p.cfg.Custom == nil {
		return nil
	}
	snap := p.cfg.Custom.Snapshot()
	if snap == nil {
		return nil
	}
	listed := snap.Models()
	out := make([]map[string]any, 0, len(listed))
	for _, m := range listed {
		entry := map[string]any{
			"id":           custom.FullName(m.Name),
			"provider":     "custom",
			"realm":        "custom",
			"name":         m.Name,
			"upstream_id":  m.UpstreamID,
			"protocol":     string(m.Protocol),
			"source":       "custom",
			// 自定义模型在面板统一归到一个「自定义」来源：不按连接拆选项，
			// 也不暴露连接名 / IP:端口。
			"source_key":   "custom",
			"source_label": "自定义",
			"is_custom":    true,
		}
		if m.ContextLength > 0 {
			entry["context_length"] = m.ContextLength
		}
		if m.MaxOutputTokens > 0 {
			entry["max_output_tokens"] = m.MaxOutputTokens
		}
		if m.SupportsToolCall != nil {
			entry["supports_tool_call"] = *m.SupportsToolCall
		}
		if m.SupportsImages != nil {
			entry["supports_images"] = *m.SupportsImages
		}
		if m.SupportsReasoning != nil {
			entry["supports_reasoning"] = *m.SupportsReasoning
		}
		if m.CanDisableThinking {
			entry["can_disable_thinking"] = true
		}
		if len(m.Efforts) > 0 {
			entry["supported_efforts"] = m.Efforts
		}
		if m.DefaultEffort != "" {
			entry["default_effort"] = m.DefaultEffort
		}
		if len(m.Tags) > 0 {
			entry["tags"] = m.Tags
		}
		if p.cfg.CustomState != nil {
			if st := p.cfg.CustomState.Status(m.ProviderID); st.LastTest != nil {
				entry["last_test"] = st.LastTest
			}
		}
		out = append(out, entry)
	}
	return out
}

// customProviders GET /panel/api/custom/providers
func (p *Panel) customProviders(w http.ResponseWriter, r *http.Request) {
	if p.cfg.CustomProviders == nil {
		writeErr(w, http.StatusNotImplemented, "custom api not available")
		return
	}
	provs := p.customList()
	out := make([]map[string]any, 0, len(provs))
	for _, prov := range provs {
		out = append(out, p.providerView(prov))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "providers": out})
}

// decodeProvider 解析请求体（单个 provider）。
func decodeProvider(r *http.Request) (custom.Provider, error) {
	var prov custom.Provider
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return prov, err
	}
	if err := json.Unmarshal(raw, &prov); err != nil {
		return prov, err
	}
	return prov, nil
}

// preserveMaskedKeys 把提交里"••••"形态的密钥替换回旧值；新 key（无旧值）报错。
func preserveMaskedKeys(prov *custom.Provider, old *custom.Provider) {
	for i := range prov.Auth.Keys {
		k := &prov.Auth.Keys[i]
		if !isMasked(k.Value) {
			continue
		}
		restored := ""
		if old != nil {
			for _, ok := range old.Auth.Keys {
				if ok.ID == k.ID {
					restored = ok.Value
					break
				}
			}
		}
		k.Value = restored
	}
}

func (p *Panel) saveCustomProviders(w http.ResponseWriter, provs []custom.Provider) {
	if p.cfg.SaveCustom == nil {
		writeErr(w, http.StatusNotImplemented, "custom save not available")
		return
	}
	restart, err := p.cfg.SaveCustom(provs)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if restart == nil {
		restart = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restart_required": restart})
}

// customSave POST /panel/api/custom/providers（新建）
func (p *Panel) customSave(w http.ResponseWriter, r *http.Request) {
	prov, err := decodeProvider(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "parse provider: "+err.Error())
		return
	}
	provs := append([]custom.Provider{}, p.customList()...)
	provs = append(provs, prov)
	p.saveCustomProviders(w, provs)
}

// customUpdate PUT /panel/api/custom/providers/{id}
func (p *Panel) customUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	prov, err := decodeProvider(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "parse provider: "+err.Error())
		return
	}
	provs := append([]custom.Provider{}, p.customList()...)
	found := false
	for i := range provs {
		if provs[i].ID != id {
			continue
		}
		found = true
		prov.ID = id
		preserveMaskedKeys(&prov, &provs[i])
		provs[i] = prov
		break
	}
	if !found {
		writeErr(w, http.StatusNotFound, "provider not found")
		return
	}
	p.saveCustomProviders(w, provs)
}

// customDelete DELETE /panel/api/custom/providers/{id}
func (p *Panel) customDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	provs := append([]custom.Provider{}, p.customList()...)
	out := make([]custom.Provider, 0, len(provs))
	found := false
	for _, prov := range provs {
		if prov.ID == id {
			found = true
			continue
		}
		out = append(out, prov)
	}
	if !found {
		writeErr(w, http.StatusNotFound, "provider not found")
		return
	}
	if p.cfg.CustomState != nil {
		p.cfg.CustomState.DropProvider(id)
	}
	p.saveCustomProviders(w, out)
}

func (p *Panel) findProvider(id string) *custom.Provider {
	for _, prov := range p.customList() {
		if prov.ID == id {
			c := prov
			return &c
		}
	}
	return nil
}

// customTest POST /panel/api/custom/providers/{id}/test
//
// 发一次最小请求（max tokens=1）验证连通性；结果写运行态，不进 usage/reqlog。
func (p *Panel) customTest(w http.ResponseWriter, r *http.Request) {
	if p.cfg.CustomState == nil || p.cfg.CustomClient == nil {
		writeErr(w, http.StatusNotImplemented, "custom api not available")
		return
	}
	prov := p.findProvider(r.PathValue("id"))
	if prov == nil {
		writeErr(w, http.StatusNotFound, "provider not found")
		return
	}
	if len(prov.Models) == 0 {
		writeErr(w, http.StatusBadRequest, "该连接没有模型")
		return
	}
	key := p.cfg.CustomState.PickKey(prov, "", time.Now())
	if prov.Auth.Type != "none" && key == nil {
		writeErr(w, http.StatusBadGateway, "没有可用密钥（未配置或全部冷却）")
		return
	}
	modelID := prov.Models[0].ID
	var body []byte
	if prov.Protocol == custom.ProtocolResponses {
		body = []byte(`{"model":"` + modelID + `","input":[{"role":"user","content":[{"type":"input_text","text":"ping"}]}],"max_output_tokens":1,"stream":false}`)
	} else {
		body = []byte(`{"model":"` + modelID + `","messages":[{"role":"user","content":"ping"}],"max_tokens":1,"stream":false}`)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	start := time.Now()
	resp, err := p.cfg.CustomClient.Do(ctx, prov, key, body, false)
	latency := time.Since(start).Milliseconds()
	res := &custom.TestResult{At: time.Now(), LatencyMS: latency}
	if key != nil {
		res.KeyID = key.ID
	}
	if err != nil {
		res.Err = err.Error()
		p.cfg.CustomState.SetTestResult(prov.ID, res)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": res.Err, "latency_ms": latency})
		return
	}
	raw := custom.ReadErrorBody(resp)
	if resp.StatusCode >= 400 {
		res.Err = custom.ErrorBodyMessage(raw)
		p.cfg.CustomState.SetTestResult(prov.ID, res)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "status": resp.StatusCode, "error": res.Err, "latency_ms": latency})
		return
	}
	res.OK = true
	if len(raw) > 0 {
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			res.Sample = sampleText(obj)
		}
	}
	p.cfg.CustomState.SetTestResult(prov.ID, res)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "latency_ms": latency, "sample": res.Sample})
}

func sampleText(obj map[string]any) string {
	if s, ok := obj["output_text"].(string); ok {
		return s
	}
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if c, ok := choices[0].(map[string]any); ok {
			if m, ok := c["message"].(map[string]any); ok {
				if s, ok := m["content"].(string); ok {
					return s
				}
			}
		}
	}
	if out, ok := obj["output"].([]any); ok && len(out) > 0 {
		if item, ok := out[0].(map[string]any); ok {
			if content, ok := item["content"].([]any); ok && len(content) > 0 {
				if part, ok := content[0].(map[string]any); ok {
					if s, ok := part["text"].(string); ok {
						return s
					}
				}
			}
		}
	}
	return ""
}

// customDiscover POST /panel/api/custom/providers/{id}/discover
// 拉上游模型列表（只返回，不自动启用；用户勾选后再保存）。
func (p *Panel) customDiscover(w http.ResponseWriter, r *http.Request) {
	if p.cfg.CustomClient == nil {
		writeErr(w, http.StatusNotImplemented, "custom api not available")
		return
	}
	prov := p.findProvider(r.PathValue("id"))
	if prov == nil {
		writeErr(w, http.StatusNotFound, "provider not found")
		return
	}
	var key *custom.KeyConfig
	if p.cfg.CustomState != nil {
		key = p.cfg.CustomState.PickKey(prov, "", time.Now())
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	models, err := p.cfg.CustomClient.ListModels(ctx, prov, key)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if p.cfg.CustomState != nil {
		p.cfg.CustomState.SetDiscovered(prov.ID, models, time.Now())
	}
	existing := map[string]bool{}
	for _, m := range prov.Models {
		existing[m.ID] = true
	}
	newOnes := make([]string, 0, len(models))
	for _, id := range models {
		if !existing[id] {
			newOnes = append(newOnes, id)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "models": models, "new": newOnes})
} // 更新/保存后前端重新拉列表即可。
