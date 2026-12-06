# PII 模型

[English](../en/pii-model.md) | **简体中文**

内建规则覆盖密钥、邮箱、手机号等结构化内容。如需识别人名、地址、机构名等非结构化 PII，可启用内嵌 `astrlink-guard`（约 39 MB int8 BERT；CPU、macOS CoreML、Windows/Linux Intel NPU Level Zero）或远程 HTTP NER 服务。CPU 推理对长文本有延迟（受 `wait_ms` 限制），按需开启。

## 参数（`model.*`）

| 字段 | 默认值 | 适用 | 说明 |
| --- | --- | --- | --- |
| `enabled` | `false` | 通用 | 启用 NER 识别。 |
| `provider` | `astrlink-guard` | 通用 | `astrlink-guard`（本地）或 `http`（远程）。 |
| `min_score` | `0.8` | 通用 | 置信度阈值，范围 `[0.5, 1.0)`。 |
| `strict` | `false` | 通用 | `false`：未就绪/超时保留已扫片段并回退规则；`true`：权重缺失或损坏返回 HTTP `503`（不触发上游凭据冷却）。 |
| `wait_ms` | `2000` / `15000` | 通用 | 单次请求推理等待上限（毫秒；非严格 `2000`，严格 `15000`）。 |
| `auto_download` | `true` | 本地 | 启动后后台异步下载权重，不阻塞请求。 |
| `name` | `astrlink-guard` | 本地 | 本地模型名（仅支持 `astrlink-guard`）。 |
| `dir` | 平台缓存目录 | 本地 | 权重目录（见下方解析顺序）。 |
| `mirror` | `""` | 本地 | 自定义 HuggingFace 镜像（覆盖默认 `huggingface.co` → `hf-mirror.com`）。 |
| `endpoint` | `""` | HTTP | 远程 NER `http(s)` 地址（`provider: http` 启用时必填）。 |
| `format` | `generic` | HTTP | 协议格式：`generic` 或 `presidio`。 |
| `language` | `en` | HTTP | 传给 Presidio 的 `language` 参数。 |
| `headers` | `{}` | HTTP | 附加请求头（如 `Authorization`）。 |

## 本地模型（`astrlink-guard`）

```yaml
model:
  enabled: true
```

自动下载支持 `HTTP_PROXY`/`HTTPS_PROXY`、断点续传和 SHA-256 校验。

### 目录解析顺序

1. `model.dir`
2. `CPA_REDUCTANT_MODEL_DIR`
3. 平台默认缓存：Linux `$XDG_CACHE_HOME/cpa-reductant/models/astrlink-guard`（默认 `~/.cache/...`）、macOS `~/Library/Caches/cpa-reductant/models/astrlink-guard`、Windows `%LocalAppData%\cpa-reductant\models\astrlink-guard`。

`systemd` 或无 `HOME` 的容器环境中应显式指定 `model.dir` 或 `CPA_REDUCTANT_MODEL_DIR`。

### 离线部署

从 [QuantumNous/astrlink-guard](https://huggingface.co/QuantumNous/astrlink-guard/tree/main/int8)（或 [hf-mirror.com](https://hf-mirror.com/QuantumNous/astrlink-guard/tree/main/int8)）下载 `int8/` 下的 `model_int8.onnx`、`model_int8.onnx_data`、`tokenizer.json` 放入 `dir`，并设 `auto_download: false`。锁定的 revision 可从 `GET /v0/management/cpa-reductant/status` 的 `model.revision` 读取：

```sh
MODEL_DIR="/path/to/astrlink-guard"
REV="main" # 或替换为 /v0/management/cpa-reductant/status 中的 model.revision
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

### 缓存与降级

- 文本按 4 KB 分块，结合内存 LRU 与磁盘缓存（`<dir>/found-<rev>.bin`，仅存哈希与字节偏移）。
- Unix 下目录可写时生成预转置缓存 `<dir>/model_int8.onnx.prep`（约 22 MB）并以只读 `mmap` 加载（只读目录或 Windows 自动回退堆内存）。
- `strict: true` 下连续超时会临时将单次等待上限收紧至 `2000ms`，待推理恢复后解除。

## 远程 HTTP NER（`provider: http`）

沿用相同的 4 KB 分块、内存 LRU、`wait_ms` 上限与 `strict` 降级逻辑：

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

- `generic`：`POST {"text": "..."}` → `{"spans": [{"start": 0, "end": 4, "label": "private_person", "score": 0.95}]}`（UTF-8 字节偏移；兼容顶层数组与 `results`）。
- `presidio`：`POST {"text": "...", "language": "...", "score_threshold": 0.8}` → `[{"start": 0, "end": 4, "entity_type": "PERSON", "score": 0.95}]`（字符偏移自动换算为 UTF-8 字节偏移）。
