# model-rewriter

OpenAI 兼容反向代理：在转发 **Chat Completions** 与 **Responses** 请求时，按映射表重写 JSON 里的 `model` 字段。

## 用法

```bash
go build -o model-rewriter .

./model-rewriter --port=1234 --upstream=https://api.openai.com \
  "codex-auto-review:grok-4.5" "gpt-5.6-sol:grok-4.5" "input-model:output-model"
```

带默认映射（未命中精确映射时使用）：

```bash
./model-rewriter --port=8080 --upstream=http://127.0.0.1:4000 \
  "gpt-4o:claude-sonnet-4" "default:grok-4.5"
```

### 映射规则

| 情况 | 行为 |
|------|------|
| 请求 `model` 命中精确映射 `A:B` | 重写为 `B` |
| 未命中，且有 `default:B` | 重写为 `B` |
| 未命中，且无 `default` | **透传**原模型名 |

### 标志与环境变量

| 标志 | 环境变量 | 默认 | 说明 |
|------|----------|------|------|
| `--port` | `PORT` | `8080` | 监听端口 |
| `--upstream` | `UPSTREAM` | `https://api.openai.com` | 上游 OpenAI 兼容 API |

### 会改写 body 的路径（仅 POST）

- `.../chat/completions`（如 `/v1/chat/completions`）
- `.../responses`（如 `/v1/responses`）

其余请求原样反向代理（`Authorization` 等头会转发）。

### 客户端配置

```
OPENAI_BASE_URL=http://127.0.0.1:1234/v1
```

请求里仍可写逻辑模型名（如 `codex-auto-review`），代理会在转发前改成目标模型。

## 开发

```bash
go test ./...
go build -o model-rewriter .
```
