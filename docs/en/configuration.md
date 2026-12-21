# Configuration

**English** | [简体中文](../zh/configuration.md)

Options live under `plugins.configs.cpa-reductant` in CPA's `config.yaml`.

## Options

### Routing

| Key | Default | Description |
| --- | --- | --- |
| `models` | `[]` | Upstream model IDs or globs (`*` including `/`, `?`). Empty matches all. |
| `exclude_models` | `[]` | Model IDs or globs to skip. Wins over `models`. |
| `protocols` | `[]` | Protocol filter; empty matches all supported protocols. |

`protocols` aliases: `anthropic` → `claude`; `chat-completions`, `chat_completions`, `openai-chat-completions`, `openai_chat_completions` → `openai`; `decisions`, `openai_decisions` → `openai-decisions`; `responses`, `openai-responses`, `openai_responses` → `openai-response`.

### Detection & Actions

| Key | Default | Description |
| --- | --- | --- |
| `secrets` | `true` | Built-in secret detectors (API keys, private keys, tokens, passwords). |
| `personal` | `true` | Built-in personal-data detectors. |
| `kinds` | `{}` | Per-category personal-data toggles. On by default: `ssn`, `passport`, `iban`, `birthday`, `mac`, `serial`. Off by default: `home`, `userhost`, `ip`, `bucket`, `uscc`. |
| `words` | `[]` | Literal terms to protect. Wins over `allow`. |
| `words_any_case` | `false` | Match `words` case-insensitively. |
| `words_whole` | `false` | Match `words` on word boundaries only. |
| `allow` | `[]` | Values kept in plaintext (exact or case-insensitive `*` wildcard). |
| `rules` | `[]` | Up to 32 custom rules: `{kind, prefix}` or `{kind, regex}` (not both). |
| `actions` | `{}` | Per-kind action (`KIND: mask \| warn \| block`). `block` returns HTTP `400`. |
| `block_terms` | `false` | Shorthand for `actions.TERM: block` (overridden by explicit `actions.TERM`). |
| `shape` | `false` | Use shape-preserving stand-ins instead of `{{KIND_...}}` placeholders. |

- Set `kinds: {uscc: true}` with `personal: true` to mask Chinese Unified Social Credit Codes, including `unified_social_credit_code` in tool arguments. The dashboard shows the base policy’s enabled categories; model policies can override them.
- `home`, `userhost`, `ip`, and `bucket` default to `false` to avoid masking local paths and addresses in coding sessions.
- `allow` `*` wildcards require at least 4 non-`*` characters and apply only to personal data, network names, and model/keyword `SECRET` matches (never API keys, crypto wallets, `rules`, or `words`).

### State, Isolation & Alerts

| Key | Default | Description |
| --- | --- | --- |
| `key_path` | `""` | Persists the 32-byte HMAC key and `<key_path>.sent` prompt-cache memo (hashes/spans only, no plaintext). Env fallback: `CPA_REDUCTANT_KEY_PATH`. |
| `scope_isolation` | `false` | Isolate restoration per CPA `CallerScope` in a bounded LRU/TTL table. |
| `scope_ttl_seconds` | `86400` | Retention TTL for per-scope placeholder tracking. |
| `alerts.webhook_url` | `""` | Posts zero-plaintext `FilterEvent` JSON over a bounded async queue (drops overflow). |
| `alerts.events` | `[block]` | Event types to dispatch: `block`, `warn`, `error`. |
| `alerts.timeout_ms` | `5000` | Webhook HTTP timeout in milliseconds. |
| `alerts.headers` | `{}` | Extra HTTP headers for webhook requests. |

- Changing `key_path` after the first redaction requires a CPA restart; hot-reload will not swap it.

### PII Model (`model`)

Disabled by default (`model.enabled: false`). See [PII Model](pii-model.md) for local `astrlink-guard` and remote HTTP/Presidio options.

### Policy Overrides (`policies`)

Each entry in `policies` matches on `models`, `exclude_models`, and `protocols` and applies in declaration order:

- Scalars (`secrets`, `personal`, `words_any_case`, `words_whole`, `shape`, `block_terms`) and `model.{enabled,min_score,strict,wait_ms}` replace base values when set.
- `kinds` and `actions` merge by key (`mask` clears a base `warn` or `block`).
- `words`, `rules`, and `allow` append to base lists.

## Example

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

## Supported Protocols

JSON and streaming SSE unless noted:

- `claude`: `/v1/messages`, `/v1/messages/count_tokens`
- `openai`: `/v1/chat/completions`, `/v1/completions`
- `openai-decisions`: `/v1/decisions` (JSON only)
- `openai-response`: `/v1/responses`, `/v1/responses/compact`, `/backend-api/codex/responses` (WebSocket client input supported; upstream uses HTTP)
- `gemini`: `/v1beta/models/*:generateContent`, `:streamGenerateContent`, `:countTokens`
- `interactions`: `/v1beta/interactions` (`model` and `agent`)
- `openai-image`, `openai-speech` (binary audio passes through), `openai-video`
- `codex`, `antigravity`

## Limitations

- In-process NER (`astrlink-guard`) supports CPU, macOS CoreML, and Windows/Linux Intel NPU (Level Zero); use `model.provider: http` for GPU or remote inference.
- CPA Home mode supports non-streaming requests (native interceptors); streaming requests and `/v1/alpha/search` are not supported (CPA host limitation).
- With `scope_isolation: false`, restoration state is shared across the process. On plugin unload or routing failure, CPA falls back to direct upstream routing.
