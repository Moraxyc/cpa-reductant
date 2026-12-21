# 配置参考

[English](../en/configuration.md) | **简体中文**

配置位于 CPA `config.yaml` 的 `plugins.configs.cpa-reductant` 下。

## 参数说明

### 路由

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `models` | `[]` | 上游模型 ID 或通配符（`*` 含 `/`、`?`）；留空匹配全部。 |
| `exclude_models` | `[]` | 跳过的模型 ID 或通配符，优先级高于 `models`。 |
| `protocols` | `[]` | 生效协议列表；留空匹配全部受支持协议。 |

`protocols` 别名：`anthropic` → `claude`；`chat-completions`、`chat_completions`、`openai-chat-completions`、`openai_chat_completions` → `openai`；`decisions`、`openai_decisions` → `openai-decisions`；`responses`、`openai-responses`、`openai_responses` → `openai-response`。

### 检测与动作

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `secrets` | `true` | 内建密钥检测（API Key、私钥、Token、密码）。 |
| `personal` | `true` | 内建个人隐私检测。 |
| `kinds` | `{}` | 按类别覆写个人隐私开关。默认开：`ssn`、`passport`、`iban`、`birthday`、`mac`、`serial`；默认关：`home`、`userhost`、`ip`、`bucket`、`uscc`。 |
| `words` | `[]` | 字面量敏感词，优先级高于 `allow`。 |
| `words_any_case` | `false` | `words` 忽略大小写匹配。 |
| `words_whole` | `false` | `words` 仅按词边界匹配。 |
| `allow` | `[]` | 明文放行列表（精确值或大小写不敏感的 `*` 通配符）。 |
| `rules` | `[]` | 最多 32 条自定义规则：`{kind, prefix}` 或 `{kind, regex}`（二选一）。 |
| `actions` | `{}` | 按类别指定动作（`KIND: mask \| warn \| block`），`block` 返回 HTTP `400`。 |
| `block_terms` | `false` | 等价于 `actions.TERM: block`（显式 `actions.TERM` 优先）。 |
| `shape` | `false` | 使用保形伪造值替代 `{{KIND_...}}` 占位符。 |

- 在 `personal: true` 时配置 `kinds: {uscc: true}` 可脱敏统一社会信用代码，包括工具参数中的 `unified_social_credit_code`。管理页展示基础策略启用的类别，模型策略可单独覆写。
- `home`、`userhost`、`ip`、`bucket` 默认关闭，避免编程场景误伤本地路径和常见地址。
- `allow` 的 `*` 通配符至少需 4 个非 `*` 字符，仅作用于个人隐私、网络名称及模型/关键词线索命中的 `SECRET`（不放行 API Key、加密钱包、`rules` 或 `words`）。

### 状态、隔离与告警

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `key_path` | `""` | 持久化 32 字节 HMAC 密钥及 `<key_path>.sent` 记忆文件（仅哈希与偏移，不含明文，避免重启后 Prompt Cache 失效）。环境变量回退：`CPA_REDUCTANT_KEY_PATH`。 |
| `scope_isolation` | `false` | 在有界 LRU/TTL 表中按 CPA `CallerScope` 隔离占位符还原。 |
| `scope_ttl_seconds` | `86400` | 单作用域占位符跟踪 TTL（秒）。 |
| `alerts.webhook_url` | `""` | 通过有界异步队列发送无明文 `FilterEvent` JSON（队列满时丢弃，不阻塞请求）。 |
| `alerts.events` | `[block]` | 上报事件类型：`block`、`warn`、`error`。 |
| `alerts.timeout_ms` | `5000` | Webhook 超时时间（毫秒）。 |
| `alerts.headers` | `{}` | Webhook 附加请求头。 |

- 首次脱敏发生后，热重载不会切换 `key_path`，修改需重启 CPA。

### PII 模型（`model`）

默认关闭（`model.enabled: false`）。本地 `astrlink-guard` 与远程 HTTP/Presidio 配置见 [PII 模型](pii-model.md)。

### 分级策略（`policies`）

按声明顺序叠加所有匹配 `models`、`exclude_models`、`protocols` 的条目：

- 布尔项（`secrets`、`personal`、`words_any_case`、`words_whole`、`shape`、`block_terms`）与 `model.{enabled,min_score,strict,wait_ms}` 显式设置时覆写基础值。
- `kinds`、`actions` 按键合并（设为 `mask` 可取消基础的 `warn` 或 `block`）。
- `words`、`rules`、`allow` 追加到基础列表之后。

## 配置示例

```yaml
plugins:
  enabled: true
  dir: plugins
  configs:
    cpa-reductant:
      enabled: true
      exclude_models: ["local-*"]
      words: [internal-codename]
      allow: [ops@example.org]
      rules:
        - kind: TICKET
          regex: 'JIRA-\d{4,}'
      actions:
        PRIVATE_KEY: block
      key_path: /var/lib/cpa/reductant.key
      scope_isolation: true
      alerts:
        webhook_url: https://hooks.example.internal/cpa-alerts
        events: [block, warn]
      policies:
        - name: strict-claude
          models: ["claude-*"]
          exclude_models: ["claude-haiku-*"]
          protocols: [claude]
          block_terms: true
          model:
            enabled: true
            min_score: 0.75
```

## 支持的协议

除特别注明外均支持 JSON 与流式 SSE：

- `claude`：`/v1/messages`、`/v1/messages/count_tokens`
- `openai`：`/v1/chat/completions`、`/v1/completions`
- `openai-decisions`：`/v1/decisions`（仅 JSON）
- `openai-response`：`/v1/responses`、`/v1/responses/compact`、`/backend-api/codex/responses`（客户端支持 WebSocket，上游转发走 HTTP）
- `gemini`：`/v1beta/models/*:generateContent`、`:streamGenerateContent`、`:countTokens`
- `interactions`：`/v1beta/interactions`（`model` 与 `agent`）
- `openai-image`、`openai-speech`（二进制音频透传）、`openai-video`
- `codex`、`antigravity`

## 限制

- 进程内推理（`astrlink-guard`）支持 CPU、macOS CoreML 及 Windows/Linux Intel NPU（Level Zero）；GPU 或独立服务请用 `model.provider: http`。
- CPA Home 模式支持非流式请求（走原生 interceptor）；流式请求与 `/v1/alpha/search` 暂不支持（CPA 宿主限制）。
- `scope_isolation: false` 时还原状态在进程内共享；插件卸载或路由失败时 CPA 回退原生上游转发。
