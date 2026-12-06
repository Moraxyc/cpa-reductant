# CPA Reductant

[English](../../README.md) | **简体中文**

[CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)（CPA）的可逆脱敏插件。请求发往上游大模型前替换密钥、个人隐私和自定义敏感词，在 JSON 与流式 SSE 响应中还原原文。

```text
客户端 ──▶ CLIProxyAPI + cpa-reductant（脱敏 / 告警 / 拦截）──▶ 上游模型
客户端 ◀── CLIProxyAPI + cpa-reductant（还原，JSON & SSE）◀── 上游模型
```

## 特性

- 请求出站替换为确定性 HMAC 占位符（或保形伪造值），JSON 与 SSE 响应自动还原。
- 内建密钥与个人隐私规则、自定义词表/前缀/正则规则，以及可选 NER（本地 `astrlink-guard` 或远程 HTTP/Presidio）。
- 支持按模型/协议分级策略、`CallerScope` 租户隔离、异步 Webhook 告警、Prometheus `/metrics`，以及带预览和抓包的管理面板。

## 安装与启用

### 预编译产物

从 [Releases](https://github.com/Moraxyc/cpa-reductant/releases/latest) 下载 `cpa-reductant_<version>_<os>_<arch>.zip`（`linux`/`darwin`/`windows` × `amd64`/`arm64`，校验和见 [checksums.txt](https://github.com/Moraxyc/cpa-reductant/releases/latest/download/checksums.txt)），将 `.so` / `.dylib` / `.dll` 放到 CPA 的 `plugins.dir`。

### Nix

使用 `packages.<system>.cpa-reductant` 或 `overlays.default`（`pkgs.cpa-reductant`），动态库位于 `$out/lib/cliproxyapi/plugins/<os>/<arch>/cpa-reductant.<ext>`。

### 在 `config.yaml` 中启用

```yaml
plugins:
  enabled: true
  dir: plugins
  configs:
    cpa-reductant:
      enabled: true
```

启动或重载 CPA 即可生效，默认对所有受支持模型和协议启用内建密钥与个人隐私规则。

## 文档

- [配置参考](configuration.md) — 参数表、`policies`、规则、支持协议与限制
- [PII 模型](pii-model.md) — 本地 `astrlink-guard` 与远程 HTTP/Presidio NER
- [管理面板与接口](management.md) — Web 面板、预览、调试抓包、`/metrics` 与 HTTP 接口
- [开发指南](development.md) — 目录结构、构建、测试、CI 与上游升级

## 致谢

- [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) — 插件 ABI 宿主与多协议代理
- [Magpie](https://github.com/yetone/magpie) — 可逆脱敏（`redact`）与模型封装（`guard`）
- [AstrLink Guard](https://huggingface.co/QuantumNous/astrlink-guard) — 本地 int8 PII 识别模型

## 许可证

[MIT](../../LICENSE)
