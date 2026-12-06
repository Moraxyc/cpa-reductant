# CPA Reductant

**English** | [简体中文](docs/zh/README.md)

Reversible redaction plugin for [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (CPA). Masks secrets, personal data, and custom terms on outbound LLM requests, then restores them in JSON and streaming SSE responses.

```text
Client ──▶ CLIProxyAPI + cpa-reductant (Mask / Warn / Block) ──▶ Upstream LLM
Client ◀── CLIProxyAPI + cpa-reductant (Restore, JSON & SSE) ◀── Upstream LLM
```

## Features

- Deterministic HMAC placeholders (or shape-preserving stand-ins) on requests, restored on JSON and SSE responses.
- Built-in secret and structured PII rules, custom wordlists/prefix/regex rules, and optional NER (`astrlink-guard` locally or HTTP/Presidio).
- Per-model/protocol policies, `CallerScope` tenant isolation, async webhook alerts, Prometheus `/metrics`, and a management UI with preview and debug capture.

## Installation

### Prebuilt binaries

Download `cpa-reductant_<version>_<os>_<arch>.zip` (`linux`/`darwin`/`windows` × `amd64`/`arm64`) from [Releases](https://github.com/Moraxyc/cpa-reductant/releases/latest) (SHA-256 in [checksums.txt](https://github.com/Moraxyc/cpa-reductant/releases/latest/download/checksums.txt)) and place the shared library (`.so` / `.dylib` / `.dll`) into CPA's `plugins.dir`.

### Nix

Use `packages.<system>.cpa-reductant` or `overlays.default` (`pkgs.cpa-reductant`). Output path: `$out/lib/cliproxyapi/plugins/<os>/<arch>/cpa-reductant.<ext>`.

### Enable in `config.yaml`

```yaml
plugins:
  enabled: true
  dir: plugins
  configs:
    cpa-reductant:
      enabled: true
```

Start or reload CPA. Defaults protect all supported models and protocols with built-in secret and personal-data rules.

## Documentation

- [Configuration](docs/en/configuration.md) — options, `policies`, rules, protocols, and limitations
- [PII Model](docs/en/pii-model.md) — local `astrlink-guard` and remote HTTP/Presidio NER
- [Management UI & API](docs/en/management.md) — web dashboard, preview, debug capture, `/metrics`, and HTTP endpoints
- [Development](docs/en/development.md) — layout, builds, tests, CI, and upstream upgrades

## Credits

- [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) — plugin ABI host and multi-protocol proxy
- [Magpie](https://github.com/yetone/magpie) — reversible redaction (`redact`) and model wrapper (`guard`)
- [AstrLink Guard](https://huggingface.co/QuantumNous/astrlink-guard) — local int8 PII NER model

## License

[MIT](LICENSE)
