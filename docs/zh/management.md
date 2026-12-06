# 管理面板与接口

[English](../en/management.md) | **简体中文**

## Web 面板

- **CPA 控制台入口**：在 `management.html` 左侧「插件」选择 **CPA Reductant**，或直接访问 `/v0/resource/plugins/cpa-reductant/ui`，使用 `management.secret-key` 登录（仅存于当前标签页 `sessionStorage`）。
- **服务端渲染看板**：携带认证头直接请求 `GET /v0/management/cpa-reductant/ui`。

功能：

- **状态与事件**：查看生效策略、计数、平均/P95 耗时、协议/模型分布与无明文审计事件。
- **预览**：对纯文本或 JSON（`mode: "json"`）试跑脱敏，可指定 `model`/`protocol` 或临时 `override`，不改计数也不写映射。
- **调试抓包**：内存记录请求/响应对照（默认 5 分钟过期，最长 30 分钟），支持高亮、JSON 导出与复制 `allow` 片段。
- **本地模型**：查看 `astrlink-guard` 权重状态与路径，触发或重试下载。

拦截、降级与下载事件同时写入 CPA 宿主日志。

## HTTP 接口

需通过 `Authorization: Bearer <key>` 或 `X-Management-Key: <key>` 传入 `management.secret-key`。

| 接口 | 用途 | 查询参数 / JSON 请求体 |
| --- | --- | --- |
| `GET /v0/management/cpa-reductant/ui` | 服务端渲染 HTML 看板 | `?refresh=5`、`?events=N`、`?action=...`、`?lang=en\|zh` |
| `GET /v0/management/cpa-reductant/status` | 状态与统计快照 | `?format=html\|json`、`?events=N`、`?action=mask\|warn\|block\|restore\|passthrough\|error`、`?lang=en\|zh` |
| `GET /v0/management/cpa-reductant/metrics` | Prometheus 指标（`0.0.4`） | — |
| `POST /v0/management/cpa-reductant/preview` | 只读预览脱敏 | `{"text": "...", "mode": "text\|json", "protocol": "...", "model": "...", "override": {...}}` |
| `GET /v0/management/cpa-reductant/debug/capture` | 查询抓包记录 | `?id=`、`?limit=`、`?protocol=`、`?model=` |
| `POST /v0/management/cpa-reductant/debug/capture` | 开关抓包或调整参数 | `{"enabled": true, "ttl_seconds": 300, "max_entries": 30, "clear": false}` |
| `DELETE /v0/management/cpa-reductant/debug/capture` | 清空抓包记录 | — |
| `POST /v0/management/cpa-reductant/model/download` | 触发或重试本地模型下载 | `{"mirror": "..."}`（可选） |
