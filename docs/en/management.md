# Management UI & API

**English** | [简体中文](../zh/management.md)

## Web UI

- **CPA Console portal**: select **CPA Reductant** under **Plugins** in `management.html`, or open `/v0/resource/plugins/cpa-reductant/ui`. Sign in with `management.secret-key` (stored in current tab `sessionStorage`).
- **Direct SSR dashboard**: `GET /v0/management/cpa-reductant/ui` renders the dashboard directly with auth headers.

Capabilities:

- **Status & events**: active policy, counters, average/P95 latency, protocol/model breakdown, and recent zero-plaintext audit events.
- **Preview**: dry-run plain text or JSON payloads (`mode: "json"`) with optional `model`/`protocol` and temporary `override`. Mutates neither counters nor mappings.
- **Debug capture**: in-memory request/response diff (default TTL 5 min, max 30 min) with token highlighting, JSON export, and copyable `allow` YAML snippets.
- **Local model**: inspect `astrlink-guard` weight status/path and trigger or retry downloads.

Block, fallback, and download events are also written to CPA host logs.

## HTTP API

Requires `management.secret-key` via `Authorization: Bearer <key>` or `X-Management-Key: <key>`.

| Endpoint | Purpose | Query / JSON Body |
| --- | --- | --- |
| `GET /v0/management/cpa-reductant/ui` | Server-rendered HTML dashboard | `?refresh=5`, `?events=N`, `?action=...`, `?lang=en\|zh` |
| `GET /v0/management/cpa-reductant/status` | Status and metrics snapshot | `?format=html\|json`, `?events=N`, `?action=mask\|warn\|block\|restore\|passthrough\|error`, `?lang=en\|zh` |
| `GET /v0/management/cpa-reductant/metrics` | Prometheus metrics (`0.0.4`) | — |
| `POST /v0/management/cpa-reductant/preview` | Read-only redaction preview | `{"text": "...", "mode": "text\|json", "protocol": "...", "model": "...", "override": {...}}` |
| `GET /v0/management/cpa-reductant/debug/capture` | List or fetch captured entries | `?id=`, `?limit=`, `?protocol=`, `?model=` |
| `POST /v0/management/cpa-reductant/debug/capture` | Toggle capture or update limits | `{"enabled": true, "ttl_seconds": 300, "max_entries": 30, "clear": false}` |
| `DELETE /v0/management/cpa-reductant/debug/capture` | Clear all captured entries | — |
| `POST /v0/management/cpa-reductant/model/download` | Trigger or retry model download | `{"mirror": "..."}` (optional) |
