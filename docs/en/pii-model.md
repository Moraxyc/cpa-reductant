# PII Model

**English** | [简体中文](../zh/pii-model.md)

Built-in rules cover structured values (keys, emails, phones). Enable `model` to detect unstructured PII (names, addresses, organizations) via embedded `astrlink-guard` (~39 MB int8 BERT; CPU, macOS CoreML, Windows/Linux Intel NPU via Level Zero) or a remote HTTP NER service. Keep disabled unless needed: CPU inference adds latency bounded by `wait_ms`.

## Options (`model.*`)

| Key | Default | Scope | Description |
| --- | --- | --- | --- |
| `enabled` | `false` | All | Enable NER detection. |
| `provider` | `astrlink-guard` | All | `astrlink-guard` (local) or `http` (remote). |
| `min_score` | `0.8` | All | Confidence threshold in `[0.5, 1.0)`. |
| `strict` | `false` | All | `false`: keep scanned chunks and fall back to rules on timeout/unready; `true`: return HTTP `503` (no upstream credential cooldown) if weights are missing/invalid. |
| `wait_ms` | `2000` / `15000` | All | Per-request inference wait cap in ms (`2000` non-strict, `15000` strict). |
| `auto_download` | `true` | Local | Download weights in the background on startup without blocking requests. |
| `name` | `astrlink-guard` | Local | Local model name (`astrlink-guard` only). |
| `dir` | Platform cache | Local | Weight directory (see resolution order below). |
| `mirror` | `""` | Local | Custom HuggingFace mirror URL (replaces default `huggingface.co` → `hf-mirror.com`). |
| `endpoint` | `""` | HTTP | Remote NER `http(s)` URL (required when `provider: http` and enabled). |
| `format` | `generic` | HTTP | Wire format: `generic` or `presidio`. |
| `language` | `en` | HTTP | Presidio `language` field. |
| `headers` | `{}` | HTTP | Extra HTTP headers (e.g. `Authorization`). |

## Local Model (`astrlink-guard`)

```yaml
model:
  enabled: true
```

Auto-download supports `HTTP_PROXY`/`HTTPS_PROXY`, resume, and SHA-256 verification.

### Directory Resolution

1. `model.dir`
2. `CPA_REDUCTANT_MODEL_DIR`
3. Platform cache: `$XDG_CACHE_HOME/cpa-reductant/models/astrlink-guard` (`~/.cache/...` on Linux), `~/Library/Caches/cpa-reductant/models/astrlink-guard` (macOS), `%LocalAppData%\cpa-reductant\models\astrlink-guard` (Windows).

Set `model.dir` or `CPA_REDUCTANT_MODEL_DIR` explicitly under `systemd` or containers without `HOME`.

### Offline Setup

Fetch `model_int8.onnx`, `model_int8.onnx_data`, and `tokenizer.json` from `int8/` at [QuantumNous/astrlink-guard](https://huggingface.co/QuantumNous/astrlink-guard/tree/main/int8) (or [hf-mirror.com](https://hf-mirror.com/QuantumNous/astrlink-guard/tree/main/int8)), place them in `dir`, and set `auto_download: false`. Read the pinned revision from `model.revision` in `GET /v0/management/cpa-reductant/status`:

```sh
MODEL_DIR="/path/to/astrlink-guard"
REV="main" # Or model.revision from /v0/management/cpa-reductant/status
BASE="https://huggingface.co/QuantumNous/astrlink-guard/resolve/${REV}/int8"
mkdir -p "$MODEL_DIR"
for f in model_int8.onnx model_int8.onnx_data tokenizer.json; do
  curl -fL "$BASE/$f" -o "$MODEL_DIR/$f"
done
```

```yaml
model:
  enabled: true
  auto_download: false
  dir: /path/to/astrlink-guard
```

### Caching & Degradation

- Inputs split into 4 KB chunks backed by an in-memory LRU and on-disk cache (`<dir>/found-<rev>.bin`, hashes and byte offsets only).
- On Unix, writable model directories store a pre-transposed weight file `<dir>/model_int8.onnx.prep` (~22 MB) mapped read-only via `mmap` (falls back to heap if read-only or on Windows).
- Under `strict: true`, consecutive timeouts tighten the per-request wait cap to `2000ms` until inference recovers.

## Remote HTTP NER (`provider: http`)

Shares the same 4 KB chunking, in-memory LRU, `wait_ms` cap, and `strict` behavior:

```yaml
model:
  enabled: true
  provider: http
  format: presidio
  endpoint: http://127.0.0.1:5001/analyze
  language: en
  min_score: 0.8
  wait_ms: 2000
  headers:
    Authorization: "Bearer <token>"
```

- `generic`: `POST {"text": "..."}` → `{"spans": [{"start": 0, "end": 4, "label": "private_person", "score": 0.95}]}` (UTF-8 byte offsets; top-level array and `results` also accepted).
- `presidio`: `POST {"text": "...", "language": "...", "score_threshold": 0.8}` → `[{"start": 0, "end": 4, "entity_type": "PERSON", "score": 0.95}]` (character offsets converted to UTF-8 byte offsets).
