# 自定义模型接入（本地模型 / 厂商 Coding 套装）设计方案 · v5

> 状态：**M1 已实现**（2026-12-07；设计稿 v5 + 实现回写）
> 实现落点：`internal/custom`（config/registry/state/transport/stream/protocol_chat/discover/request）、`internal/server/custom_route.go`、`internal/panel/custom.go`、面板 `index.html`/`app.js`（卡片 + 四字段弹窗 + 动态来源筛选）；测试 `internal/custom/custom_test.go`、`internal/server/custom_route_test.go`、`cmd/server/custom_config_test.go`、`internal/panel/custom_test.go`。
> v5 锁定：
> ① 不做 Anthropic；
> ② 页面保存**立即生效**；
> ③ 只填 **API 地址 / API Key / API 协议 / 模型名称 + 模型 ID**；
> ④ 不做计价；
> ⑤ 未声明模型不路由；
> ⑥ **API 协议支持两种上游形态**：OpenAI Chat Completions 与 OpenAI Responses；
> ⑦ 对外路由 `custom:<模型名称>`；模型名称唯一（重名报错、用户手动改），模型 ID 允许重复，出站发模型 ID。

---

## 0. 一句话结论

新增第三条路由类（wb / trae / **custom**），独立包 `internal/custom`，不复用账号池。用户填 API 地址、Key、协议、模型名称与模型 ID，保存当场生效。对外模型名是 **`custom:<模型名称>`**（名称全局唯一，重名保存直接报错让你改）；上游收到的永远是**模型 ID**。上游协议两种：Chat Completions 直通；Responses 需要一层双向转换（chat→responses 请求、responses→chat 响应），矩阵见 §6。

---

## 1. 需求与边界

### 1.1 两类来源

| 类别 | 典型 | 默认参数 |
|---|---|---|
| 本地模型 | Ollama `127.0.0.1:11434/v1`、LM Studio `:1234/v1`、vLLM `:8000/v1` | host 回环/私网 → local：首字节 300s、并发 1~2、可无鉴权 |
| 厂商 coding 套餐 | GLM / Kimi / MiniMax / Qwen 等；部分只开放 Responses 形态 | 公网 host → cloud：首字节 120s、并发 4、Bearer |

### 1.2 明确不做

- 不做 Anthropic 兼容上游。
- 不做计价 / 余额 / 积分（倍率列恒 `—`）。
- 不做未声明模型的透传（未登记 → 400 `model_unavailable`）。
- 不做跨 provider 自动降级；不做 OAuth 型上游；不做签到 / 模型锁 / 积分保底。
- 不做 Responses 的 `previous_response_id` / `store` 语义（网关无状态，入站已拒绝；出站固定不带）。

---

## 2. 现状与约束（代码事实）

```
/v1/chat/completions ─┐
                      ├─ chatCore(body 已是 chat 形状, proto)
/v1/responses ────────┘
        ├─ resolveModelDetail → provider / realm / bare
        ├─ clientFor(provider) → Dispatcher(wb, trae)
        ├─ pool.Pick…
        └─ ChatClient.ChatStream(auth) → 上游 SSE → StreamHint 归一化 → 客户端
```

- `responsesCompletions` 先把 Responses 请求转成 chat（`responsesRequestToChat`），再进 `chatCore`，所以**出站永远是 chat 形状**。
- 现有响应侧转换器只覆盖一个方向：
  - 流式：`upstream.ResponsesWriter`（chat SSE → Responses 事件）；
  - 非流：`chatCompletionToResponse`（chat JSON → response 对象）。
- **反方向没有代码**：chat 请求 → Responses 请求、Responses 响应 → chat 响应，都需要新写（§6.3）。
- `resolveModelDetail`：provider 硬枚举，其余 400；realm 只认 cn/global。
- `normalizeFrame` 有损（剥厂商私有 delta），自定义流不能走 `StreamHint`。
- `auth.Auth` / `pool.Entry` 是"账号"，不是"连接"。

---

## 3. 方案选型

| | A. 扩账号池 | B. 独立 custom 通道（采用） | C. 外挂反代 |
|---|---|---|---|
| 代价 | 账号语义污染 / 假账号 / state 脏数据 | ~1200 行（含协议转换） | 多一层运维 |
| 风险 | 高 | 中（独立路径） | 无价值 |

```
                         ┌──────────────── internal/custom ─────────────────┐
  /v1/models ────────────│ registry(snapshot) → 连接 + 模型（名称/ID）      │
  chat / responses ──────│   ├─ route(custom:<name>) → 连接 + 模型 ID        │
                         │   ├─ keyring.Pick(session) → key + 冷却           │
                         │   ├─ protocol adapter（chat ↔ responses）         │
                         │   └─ transport(Do / Stream relay / usage 观测)    │
                         └───────────────┬───────────────────────────────────┘
                                         │
    server.chatCore: resolveModelDetail ─┴─> if custom → serveCustom(...)
                                             else → 现有路径（不改）
```

---

## 4. 模型身份与路由

### 4.1 两个名字：模型名称（路由）与模型 ID（上游）

- **模型名称**：全局唯一，用于对外路由与面板展示；对外完整名 **`custom:<模型名称>`**。
- **模型 ID**：发给上游的真实模型名；允许重复（两家都卖 `glm-4.6` 时，两条记录的 ID 都是 `glm-4.6`，名称分别是 `glm-4.6` 与 `glm-4.6-智谱` 之类，由你填）。
- 面板表格与 `/v1/models` 都以 `custom:<模型名称>` 为 id；副行显示 `ID: <模型 ID>`。
- 默认把"模型 ID"预填进"模型名称"，你只要在重名时改名称即可。

### 4.2 重名 = 报错，不自动改名

- 保存时若模型名称已存在 → **400 `duplicate_model_name`**，返回占用它的连接名；前端把该输入框标红并提示"模型名称已被 <连接> 使用，请修改"。
- 不做自动加 `-2` 的静默改名（你明确要求手动改）。
- 同一连接内名称也唯一；模型 ID 可重复（例如同一个上游模型暴露两个名称）。

### 4.3 解析算法

```
resolve(model):
  1) 首段是内置 provider（wb / workbuddy / trae）→ 现有逻辑（含 realm 段）
  2) 首段是 custom → realm = "custom"；名称 = `custom:` 之后的整串
       - 命中 registry → 路由到该连接；出站 model = 模型 ID
       - 未命中       → 400 model_unavailable
  3) 其它首段 / 无冒号 → 400 invalid_request（裸名仍然不路由）
```

- custom 分支**不做 realm 段剥离**：`custom:qwen3:32b` 的名称就是 `qwen3:32b`；`custom:cn:foo` 查的是 `cn:foo`，不会静默命中 `foo`。
- 内置前缀永远优先，`wb:glm-5.2`、`trae:cn:x` 零变化。

### 4.4 校验

- 模型名称：非空、去首尾空白后 ≤ 96 字符、不含换行/制表符、**全局唯一**、不得以 `cn:` / `global:` 开头（避免被当 realm）。
- 模型 ID：非空、不含换行；允许重复、允许含冒号与空格。
- `custom` 加入 provider 保留字（`wb` / `workbuddy` / `trae` / `custom`）。
- 连接显示名（默认 host）不参与路由，可重名。

### 4.5 与既有机制的交界

| 机制 | 行为 |
|---|---|
| `models.hidden` | 键为完整 id（`custom:<名称>`）：`resolveModelDetail` 对 custom 返回 realm=`custom` + bare=整串，handler 现有 `realm+":"+bare` 判定原样命中；`NormalizeHiddenModels` 对 `custom:` 前缀保留原样 |
| 会话粘性 | 不绑定（无 AccountKey）；custom 内部按会话键哈希做 key 亲和 |
| 用量 / 日志 | `uid` = 连接显示名，`model` = `custom:<名称>`，`realm` = `custom`；无 credit |
| 模型锁 / 徽标 | 不参与锁池；徽标来自最近测试/最近真实请求 |
| 配置页保存 | 深合并，不提交 `custom_providers` 时原样保留 |

---

## 5. 数据模型

### 5.1 配置（`config.json`）

```jsonc
"custom_providers": [
  {
    "id": "c_7f3a…",                          // 内部主键（自动）
    "name": "open.bigmodel.cn",               // 连接显示名：默认 host，可改
    "base_url": "https://api.example.com/v1",
    "protocol": "chat",                       // chat | responses
    "kind": "cloud",                          // 自动：local / cloud
    "auth": {
      "type": "bearer",                       // 无 key → none；高级可改 header/query
      "keys": [ { "id": "k1", "label": "", "value": "sk-…" } ]
    },
    "query": {}, "headers": {}, "proxy": "",  // 高级，可选
    "timeout": { "header": "120s", "idle": "180s" },  // local 300s
    "limits":  { "max_in_flight": 4, "rpm": 0 },
    "retry":   { "max_attempts": 2 },
    "prompt":  { "mode": "passthrough" },
    "features": {
      "markup_repair": false,                 // WB 专属，默认关
      "effort_style": "none",                 // 见 §7（chat: 四种；responses: none|reasoning）
      "send_stream_options": true             // 仅 chat 协议有效
    },
    "discover": { "refresh": "6h" },
    "models": [
      {
        "name": "glm-4.6",                    // ← 模型名称：唯一，路由用
        "id": "glm-4.6",                      // ← 模型 ID：上游真实名，可重复
        "context_length": 200000,             // 可选
        "max_output_tokens": 0,
        "supports_tool_call": null,           // 三态：true/false/未知
        "supports_images": null,
        "supports_reasoning": null,
        "can_disable_thinking": false,
        "efforts": [],                        // 空 = 不声明、不改写
        "default_effort": "",
        "tags": []
      }
    ],
    "enabled": true
  }
]
```

- 没有 `alias`、`pricing`、`allow_unlisted`。
- `auth.keys` 为空 = 无鉴权。
- `kind` / `timeout` / `limits` 按 host 自动预填。

### 5.2 运行态（`data/custom_state.json`）

```jsonc
{ "version": 1,
  "providers": {
    "c_7f3a…": {
      "keys": { "k1": { "fp": "ab12…", "cooldown_until": "…", "fail_streak": 2,
                        "last_ok": "…", "last_err": "429 quota" } },
      "last_test": { "at": "…", "ok": true, "latency_ms": 640, "sample": "pong" },
      "discovered": { "at": "…", "models": ["glm-4.6"] }
    }
  } }
```

`key.fp` = key 哈希前 8 字节（换 key 自动清冷却）。原子写 + 节流；损坏即重建。

### 5.3 校验（启动 + 保存）

- 连接：`base_url` http/https、无 query/fragment、自动去尾斜杠与误粘的 `/chat/completions`、`/responses`；允许内网/回环（UI 标注）。
- `protocol ∈ {chat, responses}`；其它值 → "暂不支持"。
- `auth.type != none` 时至少一把非空 key。
- 模型：`models` 非空；名称全局唯一；ID 非空；`efforts ⊆ {off,minimal,low,medium,high,xhigh,max}`；`default_effort ∈ efforts`。
- 任一连接非法 → 保存 400、启动报错（fail fast）。

---

## 6. 出站：协议矩阵与转换

### 6.1 矩阵

| 入站 \ 上游 | `protocol=chat` | `protocol=responses` |
|---|---|---|
| `POST /v1/chat/completions` | **直通**（body 已是 chat）+ 字节透传 + 观测 | **转换**：chat 请求 → responses 请求；responses 响应 → chat 响应（流/非流） |
| `POST /v1/responses` | 现有链路不变（`responsesRequestToChat` → chat 出站 → `ResponsesWriter`/`chatCompletionToResponse`） | 请求仍要 **chat→responses**（入站已被 `chatCore` 转成 chat 形状）；响应**原样透传**（Responses 事件流） |

直通路径只做两件事：`model` 改写为模型 ID、旁路累计 usage；不改厂商字节。

### 6.2 chat 协议出站

- `POST {base}/chat/completions`；`stream_options:{include_usage:true}`（可关）。
- 请求体除 `model` 外原样保留。
- 响应：流式字节透传 + 旁路观测；非流式读全量取 usage。
- 客户端是 `/v1/responses` 时沿用现有 `ResponsesWriter`。

### 6.3 responses 协议出站（新增转换器）

**A. chat 请求 → Responses 请求**（`ChatToResponses`）

| chat 字段 | Responses 字段 |
|---|---|
| `model` | `model`（改写为模型 ID） |
| `messages[system/developer]` | `instructions`（多段用 `\n\n` 拼接） |
| `messages[user]` 文本 | `input[]` `{type:"message", role:"user", content:[{type:"input_text"}]}` |
| `messages[user]` 图片 | `content:[{type:"input_image", image_url}]` |
| `messages[assistant]` 文本 | `{type:"message", role:"assistant", content:[{type:"output_text"}]}` |
| `messages[assistant].tool_calls` | `{type:"function_call", call_id, name, arguments}` |
| `messages[tool]` | `{type:"function_call_output", call_id, output}` |
| `tools` | 同名结构（`type/name/description/parameters`） |
| `tool_choice` | 枚举直传；对象 → `{type:"function", name}` |
| `max_tokens` / `max_completion_tokens` | `max_output_tokens` |
| `temperature` / `top_p` / `parallel_tool_calls` | 同名 |
| `reasoning_effort` | `reasoning:{effort}`（按 §7 风格） |
| `stream` | `stream` |
| `stream_options` / `presence_penalty` / `frequency_penalty` / `logit_bias` / `seed` | **丢弃**（Responses 无此字段，避免严格上游 400；debug 日志记一条） |

**B. Responses 响应 → chat 响应**（非流，`ResponsesToChat`）

- `output[]`：`message.output_text` → `choices[0].message.content`；`function_call` → `tool_calls[{id, type:"function", function:{name, arguments}}]`；`reasoning` → `message.reasoning_content`（有文本时）。
- `status=incomplete` → `finish_reason=length`；有 function_call → `tool_calls`；否则 `stop`。
- `usage.input_tokens/output_tokens/total_tokens` → `prompt_tokens/completion_tokens/total_tokens`；`input_tokens_details.cached_tokens` → `prompt_tokens_details.cached_tokens`。

**C. Responses 流 → chat SSE**（`ResponsesStreamToChat`）

| Responses 事件 | chat chunk |
|---|---|
| `response.created` | 首帧 `{delta:{role:"assistant"}}` |
| `response.output_text.delta` | `delta.content` |
| `response.reasoning_summary_text.delta` / `response.reasoning_text.delta` | `delta.reasoning_content` |
| `response.output_item.added`（function_call） | `delta.tool_calls[{index, id, type, function:{name, arguments:""}}]` |
| `response.function_call_arguments.delta` | `delta.tool_calls[{index, function:{arguments}}]` |
| `response.completed` | `finish_reason`（tool_calls/stop）+ `usage` |
| `response.failed` / `error` | error 帧（原文 + 分类） |

- 帧解析同时兼容 `event:` 行与纯 `data:`；`[DONE]` 缺省兜底。
- tool_call 索引按 `output_index` 映射；缺 `output_item.added` 的厂商流按首个 arguments.delta 补建（风险项，见 §17）。

### 6.4 流式观测（两条协议共用）

- 按 `\n\n` 分帧，逐帧写出（chat 直通时原样；responses→chat 时写翻译后的 chat 帧）。
- 旁路解析 usage、content/reasoning/tool_calls 出现情况、error 帧。
- 客户端断连即停，不重试、不记上游失败。

### 6.5 超时与并发

| 参数 | local | cloud |
|---|---|---|
| `timeout.header` | 300s（冷加载） | 120s |
| `timeout.idle` | 300s | 180s |
| `max_in_flight` | 1~2 | 4 |

`upstream.monitorBody` 未导出——新增导出包装 `upstream.MonitorBody`。

---

## 7. 档位（effort）适配

### 7.1 chat 协议：四种风格

| `effort_style` | off | 其它档 |
|---|---|---|
| `none`（默认） | 删 `reasoning_effort`/`thinking` | 删除（不发未知字段） |
| `reasoning_effort` | `minimal`（支持时）否则删 | 原值透传 |
| `thinking_object` | `thinking:{type:"disabled"}` + 删 effort | `thinking:{type:"enabled"}` + effort |
| `enable_thinking` | `chat_template_kwargs:{enable_thinking:false}` | `…{true}` |

### 7.2 responses 协议

- 只开放两种：`none`（不带 `reasoning`）与 `reasoning`（`reasoning:{effort:<档>}`）。
- 选了 chat 专属风格（`thinking_object` / `enable_thinking`）而协议是 responses → 保存时报错（配置自相矛盾，不静默降级）。

### 7.3 声明与降级

- `efforts` 为空 = 未声明：面板显示"未声明"，请求不改写。
- 声明了但请求档不在集合内：取 ≤ 请求档的最高支持档；都更高取最低；打 INFO。
- 客户端没传档位：不注入默认档。

### 7.4 `/v1/models` 条目

```json
{"id":"custom:glm-4.6","object":"model","created":1753600000,"owned_by":"custom",
 "name":"glm-4.6","context_length":200000,
 "supports_tool_call":true,"supports_reasoning":true,
 "reasoning_supported_efforts":["low","medium","high"],
 "reasoning_default_effort":"medium",
 "provider":"custom","realm":"custom",
 "source":"custom","source_key":"c_7f3a","source_label":"open.bigmodel.cn",
 "upstream_id":"glm-4.6","protocol":"chat"}
```

---

## 8. 多 key 与健康

- 每连接 `keys[]`，每把独立状态（冷却、连败、最后成功/错误）。
- 选择：会话亲和（`hash(sessionKey) % n`）优先；否则轮询可用；全冷却取最早解锁（不跨连接）。
- 单 key 退化直连。

| 上游 | 动作 |
|---|---|
| 401/403 | 该 key 冷却 24h 或至手动编辑；全死 → 503 `custom_keys_exhausted` |
| 429 | `Retry-After` → 常见重置头 → 软冷却指数退避（封顶 30m）；换 key 重试一次 |
| 400/422 | 不换 key、不重试，原文透传；不罚 key |
| 404 | 不重试，`model_unavailable` |
| 5xx/网络/超时 | 短冷却 30s（指数到 5m），换 key 一次；仍失败 503 `custom_upstream_error` |
| 流内 error 帧 | 旁路识别，流结束后按 429/403 处置；已发字节不回滚 |

---

## 9. 模型发现与测试

- 发现（可选按钮）：`GET {base}/models` → 勾选"加入"后才声明；**加入时自动填名称=ID**，重名让你改。
- 测试：保存后异步跑一次（20s 超时）；按协议选择 `chat/completions` 或 `responses` + `max_output_tokens:1`。不进 usage/reqlog。

---

## 10. 面板设计

### 10.1 布局

```
┌ 模型与档位 ────────────────────────────────────────────────┐
│ [重新获取] [+ 添加自定义模型]                              │
│ ┌ 自定义（有数据才显示） ────────────────────────────────┐ │
│ │ 127.0.0.1:11434   本地 · chat · 2 个模型     ● 可用     │ │
│ │ open.bigmodel.cn  GLM 套餐 · responses · 3 个模型       │ │
│ │                        [测试] [刷新] [编辑] [停用] [删]  │ │
│ └─────────────────────────────────────────────────────────┘ │
│ [搜索] [来源▾ 动态] [能力▾] [档位▾] [价格▾] [排序▾]  重置  │
│ 模型表（wb / trae / 自定义 同表）                           │
└─────────────────────────────────────────────────────────────┘
```

- 倍率列自定义恒 `—`；价格筛选只服务 WB 促销。
- 来源筛选动态生成（`source_key`/`source_label`）。
- 可用性：最近测试/最近请求，无证据 → "待验证"。

### 10.2 添加弹窗

```
[API 地址]  https://…/v1        (自动去尾斜杠与误粘的 /chat/completions、/responses)
[API Key ]  sk-…                (本地模型可留空；多把 key 在"高级")
[API 协议]  OpenAI Chat Completions ▾ / OpenAI Responses ▾
[模型]      名称            模型 ID
            glm-4.6         glm-4.6          [删除]
            glm-4.6-智谱     glm-4.6          [删除]     ← 名称重复时行内标红
            [+ 添加一行] [拉取上游模型]
                          [取消] [保存并启用]
▸ 高级：多 key、附加头、代理、超时、并发、档位风格、模型能力
```

- 每个模型一行两个输入：**名称**（默认预填 ID）与 **ID**。
- 名称重复：保存前前端实时查重并标红；提交时后端仍校验，返回 400 `duplicate_model_name`，前端定位到该行。
- 保存成功提示："`custom:glm-4.6` 已可用"（复制按钮）。
- M1 弹窗只编辑 名称/ID/地址/Key/协议；模型能力与档位字段（context/efforts/tags 等）当前通过 config.json 编辑，面板编辑时**按名称回填原样保留**，不会被洗掉；表单化留到 M2。
- 重名不自动改名——必须你手动改。

### 10.3 编辑 / 删除 / 停用

- 编辑 key/模型即时生效；改名称即时生效（旧完整名立即失效，二次确认）。
- 删除二次确认，列出将失效的模型。
- 停用：模型从 `/v1/models` 与表格消失，请求 503 `provider_disabled`。

### 10.4 其他视图

| 视图 | 处理 |
|---|---|
| 账号池 | 不出现自定义连接；页脚提示去「模型与档位」 |
| 用量 | 按模型出现 `custom:<名称>`；按域出现 `custom` 桶；无积分 |
| 运行日志 | 账号列 = 连接显示名；模型列 = `custom:<名称>`；协议列可加 |
| 配置页 | 不塞表单；只加说明 + 跳转 |

---

## 11. 面板 API 与"立即生效"链路

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/panel/api/custom/providers` | 列表（key 掩码 + 健康 + 模型 + 最近测试） |
| POST | `/panel/api/custom/providers` | 新建；名称重复 → 400 `duplicate_model_name` |
| PUT | `/panel/api/custom/providers/{id}` | 更新（key 可保留原值；改名同样查重） |
| DELETE | `/panel/api/custom/providers/{id}` | 删除 + 清 state |
| POST | `/panel/api/custom/providers/{id}/test` | 测试（可选 `?key=`） |
| POST | `/panel/api/custom/providers/{id}/discover` | 拉列表（只返回，不落盘） |
| POST | `/panel/api/custom/providers/{id}/models` | 增/改模型（查重） |
| GET | `/panel/api/custom/templates` | 静态模板（可选） |

写入链路：

```
POST → 读旧 config.json → 合并 custom_providers（数组整体替换）
     → ParseConfig 校验（含名称唯一性） → 原子写（tmp+rename，EBUSY 就地兜底）
     → 重建 registry（atomic.Pointer 快照） → {ok:true, restart_required:[]}
```

- 自定义条目不进 WB/Trae 模型缓存，`/v1/models` 与面板直接读 registry → 保存后下一次请求立即生效。
- 请求入口取一次快照：流中改配置不影响本次请求。
- `GET /panel/api/config` 必须对 `auth.keys[].value` 打码；保存时"掩码值"视为未修改。

---

## 12. 实现清单

| 文件 | 改动 | 风险 |
|---|---|---|
| `internal/custom/*`（新） | registry / route / keyring / state / client / relay / effort / classify / discover / test | 低（新增） |
| `internal/custom/proto_chat_to_responses.go`（新） | chat 请求 → Responses 请求 | 中 |
| `internal/custom/proto_responses_to_chat.go`（新） | Responses 流/非流 → chat 流/非流 | **高**（事件映射多、厂商差异大） |
| `internal/server/resolve_model.go` | `providerAlias` 增加 `custom`；custom 跳过 realm 剥离 | 中 |
| `internal/server/handler.go` | resolve 后分流 `serveCustom`；`modelList` 追加；hidden 精确匹配 | 中 |
| `internal/server/custom_route.go`（新） | 自定义请求全路径（协议矩阵、用量/日志） | 中 |
| `internal/panel/panel.go` | models 合并自定义条目（无账号不再 503）；新路由 | 低 |
| `internal/panel/custom.go`（新） | CRUD + 掩码 + 名称查重 + 测试/发现 | 低 |
| `cmd/server/config.go` | `CustomProviders` + 校验 | 低 |
| `cmd/server/main.go` | registry 构建/注入、saveConfig 热应用、state 路径、GET 打码 | 中 |
| `internal/livecfg` | `NormalizeHiddenModels` 对 `custom:` 保留原样 | 低 |
| `internal/panel/index.html` / `app.js` | 卡片、弹窗（名称+ID 行）、动态来源、行渲染、`mdProbeOf` 精确 id | 中 |
| `internal/upstream/client.go` | 仅导出 `MonitorBody` | 低 |
| `README.md` / `docs/config-guide.md` / `config.example.json` | 章节 + 空数组 | 低 |

不改：`pool/*`、`thinking.go`、`sanitize.go`、`effort_catalog.go`、Trae 相关、`scheduler`。

---

## 13. 安全

- 密钥与 `api_key` 同级（config.json 0o600）；支持 `value_env`。
- GET 只回掩码；配置页回显同样掩码；前端不把完整 key 写进 DOM。
- 日志不出现 Authorization / key；错误 body 截断 200 字符。
- 不跟随重定向；内网地址允许但标注；`prompt.mode=passthrough`。

---

## 13.1 上游静默空响应（已实测的上游缺陷）

某些自建 chat 上游（实测 `172.16.141.30:5030` 的 qwen3.5-35b 通道）在两种情况下
**返回 HTTP 200 + 空响应体**，不报错、不给原因：

1. **合并预算超限**：`prompt_tokens + max_tokens > 133120`（≈ 131072 上下文 + 2048 余量）。
   实测：20k 字中文 system 下 `max_completion_tokens=113000`（和 133000）正常，
   `113500`（和 133500）返回 0 字节；67 个工具 + `max=128000` 空、`max=32000` 正常。
   注意这是**与 max_tokens 的关系**，不是工具数量上限：工具/历史变多只是把 prompt 推高，
   看起来像"工具超过 N 个就失败"。
2. **chat 端点收到 Responses 专用 content part**：`messages[].content` 里
   `{"type":"input_text"}` 即使 `max_tokens=1000` 也返回 0 字节；`{"type":"text"}` 与字符串正常。

网关侧处置：

- **入站归一**：`custom.BuildBody` 的 `normalizeContentParts` 把 `input_text`/`output_text` → `text`，
  并把字符串形态的 `input_image`（`image_url` 为字符串）转成 chat 的
  `{"type":"image_url","image_url":{"url":…,"detail":…}}`；`file_id` 等无法精确对应的形状
  **原样保留**，不做半转换（半转换会产出畸形 part，反而破坏支持图片的上游）；
- **空响应拦截**：上游 200 但流/体一个字节都没有时，网关返回
  502 `custom_upstream_empty`（附可操作提示），不再把空流透传给客户端等 `finish_reason`；
  只有"干净 EOF 且零字节"才判空，超时/取消仍按 `custom_stream_error` / 499 处理；
  该拦截按 provider 可关：`features.empty_guard: false`；
- **思考字段兼容**：chat→chat 只**增补** `reasoning_content`、保留上游原有的 `delta.reasoning`
  （OpenRouter 等官方使用 `reasoning`，改名会让这类客户端丢思考）；只有
  chat→responses 的 `ResponsesWriter` 白名单需要 `reasoning_content` 时才改名；
- 预算类空响应无法在网关内精确计算（tokenizer 与上游不同），由客户端声明
  `maxTokens` / `contextWindow` 控制；排障时先调低客户端的 `max_tokens`。

---

## 14. 兼容与迁移

- 未配置 `custom_providers` → 零变化：未知模型仍 400，`/v1/models` 不变。
- `custom` 成为新的保留 provider 前缀；裸名与其它未知前缀仍是 400。
- `state.json` 不新增字段；自定义运行态独立文件，可删。
- 面板 `loadModels` 改为"自定义优先、上游尽力"：无 wb/trae 账号也能用。
- 前端 `mdProbeOf` 先精确 id 再退化后缀。

---

## 15. 测试与验收

### 单元

- 路由：`wb:x` / `trae:cn:x` / `custom:glm-4.6` / `custom:qwen3:32b` / `custom:未登记` → 400 / 裸名 → 400 / `custom:` 空名 → 400。
- 名称查重：同连接内重复、跨连接重复 → 400；改名冲突同样 400。
- 名称/ID 分离：`custom:glm-4.6-智谱` 出站 `model` = `glm-4.6`。
- chat→responses 请求映射：system→instructions、tool_calls↔function_call、用户图片、max_tokens→max_output_tokens、丢弃不支持字段。
- responses→chat 响应映射（非流）：output_text / function_call / reasoning / usage / finish_reason。
- responses→chat 流：文本增量、工具参数增量、completed 的 finish_reason 与 usage、error 帧。
- 四种 effort 风格 × 两种协议（非法组合保存报错）。
- keyring：冷却选择、`fp` 变更重置、全冷却兜底。
- relay：分帧、缺 `[DONE]`、error 帧、私有字段不丢。

### 集成（httptest 假上游）

| 场景 | 期望 |
|---|---|
| 保存后立即请求（不重启） | 200，命中新连接 |
| chat 入站 / chat 上游 | 直通，字节一致 |
| responses 入站 / responses 上游 | 直通，字节一致 |
| chat 入站 / responses 上游 | 请求转换正确；流式翻译成 chat chunk；非流式正确 |
| responses 入站 / chat 上游 | 现有链路行为不变（回归） |
| 名称重复 | 400 `duplicate_model_name`，提示占用连接 |
| 未声明名称 | 400 `model_unavailable` |
| 429 + Retry-After | 该 key 冷却、换 key 成功 |
| 400 | 原文透传、不换 key、不冷却 |
| 停用连接 | 503 `provider_disabled` |
| 无 wb/trae 账号 | `/v1/models` 仍列出，chat 正常 |
| 配置页另存 | `custom_providers` 不被清空 |

### 验收（M1）

1. 填地址/Key/协议/名称+ID 保存 → 表格与 `/v1/models` 当场出现 `custom:<名称>`。
2. chat 客户端与 Codex（Responses）分别打到两种上游，四种组合都能正常流式对话与工具调用。
3. 名称重复 → 保存被拒，输入框标红提示。
4. 改 key 立即生效；坏 key 显示冷却/失效，不影响另一把。

---

## 16. 分阶段

| 阶段 | 内容 | 估时 |
|---|---|---|
| **M1** | custom 包（chat 上游直通 + responses 上游双向转换）、名称/ID 模型、路由、面板弹窗与卡片、热生效 | 4~6 天 |
| **M2** | effort 四风格 + 协议约束、多 key 冷却持久化与健康面板、发现列表、并发/RPM | 2 天 |
| **M3** | 能力探测（tools/vision 试探）、导入/导出、连接分组 | 2~3 天 |

---

## 17. 已锁定决定

| # | 决定 |
|---|---|
| 1 | 不做 Anthropic |
| 2 | 保存立即生效：原子写 + 快照替换 + `restart_required: []` |
| 3 | 固定前缀 `custom`；路由 `custom:<模型名称>`；名称唯一（重名报错、手动改）；模型 ID 允许重复，出站发 ID |
| 4 | 不做计价 |
| 5 | 未声明模型不路由 |
| 6 | 上游协议支持 **Chat Completions** 与 **Responses**；四种入站/出站组合都要工作 |

### 风险与待确认

- **Responses 流事件差异**：部分上游不发 `output_item.added`、或把文本放在 `response.content_part.delta`；转换器需按"缺什么补什么"实现，并用真实流做金样测试。这是 M1 的主要风险。
- `tool_choice` 对象形态、图片输入在 Responses 上游的支持度因厂商而异；不支持时按上游错误透传。
- 「API 协议」两个选项之外是否还需要"自动探测"（先试 chat，404 再试 responses）？建议不做，显式选择更好排查。

---

## 18. 与 DESIGN §3.1 的关系

`provider:[realm:]model` 的段序与语义保持；内置 provider 枚举扩为 `wb`/`trae`/`custom`。custom 分支不解析 realm 段（`custom:qwen3:32b` 的名称就是 `qwen3:32b`），realm 固定 `custom`。没有裸名旁路，也没有动态 provider 字符串。
