# config.json 逐字段说明

`config.json` 不支持注释，本文即注释。缺省值指 `config.example.json` 的取值。

## prompt

| 字段 | 缺省 | 说明 |
|---|---|---|
| `prompt.mode` | `passthrough` | 系统提示词模式。`passthrough` = 透传客户端原始 system（降级重试时切中性提示词）；`custom` = 网关自有提示词**替换**客户端 system/developer；`append` = 客户端 system 保留，网关提示词**追加**在其后（既有消息逐字不动） |
| `prompt.file` | 空 | 自定义提示词文件路径。空 = 内置默认（`internal/prompt/defaultprompt.md`，约 2KB）。路径非空但不可读 → **启动报错**（fail fast，不静默回落内置默认） |
| `prompt.persona_enabled` | `false` | 人格层总开关。缺省关闭保证既有部署零影响；开启后 `prompt.persona` 必须非空，否则**启动报错** |
| `prompt.persona` | 空 | 人格名或文件路径。内置名 `haiou` 读仓库内 `internal/prompt/personas/haiou.md`；其它字符串按文件路径读（如 `internal/prompt/personas/coffee.md`），支持外挂自定义人格。文件不可读 / 内容为空 → **启动报错** |
| `prompt.persona_mode` | `append` | 人格注入方式。`append` = 保留客户端 system，人格插在其后（缺省，工具约定与项目规范不被抹掉）；`replace` = 人格**覆盖**客户端所有 system/developer。非法值 → **启动报错** |

## 人格层生效规则

- 人格开启后接管注入内容，`prompt.mode` 只管工程提示词层，两者解耦。
- 降级期（上游内容拦截后）人格让位给 Degraded 中性提示词，同一次重试生效。
- 加载策略：磁盘优先、`//go:embed` 兜底（`internal/prompt/persona.go`）。源码运行 / 非 trimpath 构建改 md 重启即生效；trimpath 发布产物（含 Docker）需设 `WB2A_PERSONAS_DIR` 或重编译。
- Docker：镜像已带 `/app/personas` 并预设 `WB2A_PERSONAS_DIR=/app/personas`，挂载 `./internal/prompt/personas:/app/personas` 可直接在宿主机编辑。
- 启动日志打印实际来源：`[config] persona "..." loaded from disk (N bytes, mode=..., latch=on/off)`。磁盘版与 embed 快照分叉时这是唯一排查线索；`latch` 标记门锁是否装载。

## 人格门锁（persona latch）

人格 md 同目录下放一个**同名 `.json`**（如 `coffee.md` → `coffee.json`），即可启用门锁：

- 用户在最后一条消息里**整句**（去首尾空白后）等于某个激活词时，网关直接返回 `reply` 全文，**不打上游、不占账号、不进模型**。
- 判定在代码层完成（`internal/prompt/persona_latch.go`），是字节级确定返回，不依赖模型模仿。
- 无同名 json → 门锁不装载，人格其余部分照常工作（不报错）。
- json 损坏 / `reply` 为空 / `words` 为空 → **启动报错**（fail fast，不静默失效）。

```json
{
  "latch": {
    "words": ["冷咖啡", "cold coffee"],
    "match": "whole_trimmed",
    "reply": "激活页正文，逐字返回"
  }
}
```

`match` 目前仅支持 `whole_trimmed`（可省略）：去首尾空白后整句相等才命中，多一个字不命中。

## 内置人格文件

| 文件 | 用途 |
|---|---|
| `internal/prompt/personas/haiou.md` | 海鸥人格（内置名 `haiou`，约 9KB） |
| `internal/prompt/personas/coffee.md` + `coffee.json` | 破甲工作流人格（约 4KB，六域路由 + 门锁 json），建议配 `persona_mode=replace` |

均为纯文本，随时可改，改完重启进程生效（同上加载策略）。`coffee.md` 是内置文件但**不是内置名**，需按路径引用：`"persona": "internal/prompt/personas/coffee.md"`。

## custom_providers（自定义模型接入）

与账号池完全独立：没有签到、积分、realm；每个连接只有 base_url + 密钥 + 协议 + 模型清单。
面板「模型与档位 → + 自定义模型」保存后**立即生效**（原子写本文件 + 重建内存注册表），不需要重启。

| 字段 | 缺省 | 说明 |
|---|---|---|
| `id` | 自动 | 内部主键（确定性哈希）；一般不用手填 |
| `name` | host | 连接显示名，仅用于面板/日志，不参与路由 |
| `base_url` | 必填 | 到 `/v1` 等价前缀为止；自动去掉尾斜杠与误粘的 `/chat/completions`、`/responses`。允许内网/回环（本地模型） |
| `protocol` | `chat` | `chat`（Chat Completions）或 `responses`（OpenAI Responses） |
| `kind` | 自动 | `local`（host 回环/私网）/`cloud`；决定超时与并发默认值 |
| `auth.type` | 自动 | `none`（无 key）/`bearer`/`header`/`query` |
| `auth.keys[].value` | 空 | 密钥明文；也可用 `value_env` 引用环境变量 |
| `models[].name` | = id | **模型名称：全局唯一**，对外名 `custom:<name>`；重名保存报错，需手动改 |
| `models[].id` | 必填 | 上游真实模型名（可以重复、可含冒号如 `qwen3:32b`） |
| `models[].efforts` / `default_effort` | 空 | 声明思考档位（`off/minimal/low/medium/high/xhigh/max`）；空 = 不声明、网关不改写 |
| `features.effort_style` | `none` | chat：`none`/`reasoning_effort`/`thinking_object`/`enable_thinking`；responses 仅 `none`/`reasoning` |
| `timeout.header` / `idle` | 按 kind | 首字节 / 流中空闲上限（本地默认 300s，云端 120s/180s） |
| `limits.max_in_flight` | 按 kind | 每连接并发（本地默认 2，云端 4） |

示例：

```json
"custom_providers": [
  {
    "name": "ollama",
    "base_url": "http://127.0.0.1:11434/v1",
    "protocol": "chat",
    "auth": { "type": "none" },
    "models": [
      { "name": "qwen3-32b", "id": "qwen3:32b", "context_length": 32768 }
    ]
  },
  {
    "name": "open.bigmodel.cn",
    "base_url": "https://…/v1",
    "protocol": "chat",
    "auth": { "type": "bearer", "keys": [{ "id": "k1", "value": "sk-…" }] },
    "features": { "effort_style": "thinking_object" },
    "models": [
      { "name": "glm-4.6", "id": "glm-4.6", "efforts": ["low", "medium", "high"], "default_effort": "medium" }
    ]
  }
]
```

- 客户端调用：`"model": "custom:<name>"`（例如 `custom:glm-4.6`）。裸名仍是 400。
- **未声明不路由**：没登记的模型名一律 400 `model_unavailable`，不会透传。
- `protocol=responses` 时，网关自动完成 chat↔responses 双向转换（入站 chat 与 Responses 两种客户端都可直连）。
- 隐藏：`models.hidden` 写 `"custom:<name>"` 即精确隐藏。
- 面板与配置回显中的密钥只显示末 4 位（`••••abcd`）；保存时该形态视为"未修改"。
