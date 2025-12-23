# AI API Proxy (Go)

这是一个使用 Go 语言编写的轻量级 AI API 中转程序。它可以运行在本地或跳板机上，将 OpenAI 兼容的 API 请求转发到外部服务（如火山引擎、DeepSeek、OpenAI、Gemini 等）。

## 功能特点

- **高性能**: 使用 Go 语言编写，原生支持高并发（Goroutines），适合多用户共用。
- **流式传输**: 支持 Server-Sent Events (SSE) 流式输出，打字机效果流畅。
- **多提供商支持**: 可配置多个 API 提供商，根据模型自动路由请求。
- **Gemini 原生支持**: 集成 Google Gemini SDK，支持 Gemini 模型的原生调用。
- **配置简单**: 通过环境变量或 Web UI 配置目标 API 地址和 Key。
- **兼容性**: 对外暴露 OpenAI 兼容接口 (`/v1/chat/completions`)。
- **模型映射**: 支持将客户端模型名称映射到实际后端模型，方便切换和管理。
- **管理后台**: 自带 Web UI，可在浏览器里设置目标 API、API Key、提供商和模型映射。
- **安全认证**: 自动生成管理员账号，支持会话管理和登录认证。

## 快速开始

### 1. 环境准备

确保已安装 Go 环境 (1.21+)。

### 2. 编译

```bash
go build -o aiproxy.exe main.go
```

### 3. 运行

设置环境变量并运行程序。

**Windows (PowerShell):**

```powershell
$env:TARGET_API_URL = "https://ark.cn-beijing.volces.com/api/v3/chat/completions"
$env:TARGET_API_KEY = "你的火山引擎API_KEY"
$env:PORT = "8080"

.\aiproxy.exe
```

**Linux / macOS:**

```bash
export TARGET_API_URL="https://ark.cn-beijing.volces.com/api/v3/chat/completions"
export TARGET_API_KEY="你的火山引擎API_KEY"
export PORT=8080

./aiproxy
```

## 管理后台（Web UI）

- 首次启动如果没有 `config.json`，会用环境变量初始化并生成随机管理员账号（用户名、密码会在启动日志打印）。
- 访问 `http://<host>:<port>/admin`，使用管理员账号登录。
- 可以在后台修改：
    - 目标 API 地址、API Key（全局默认配置）
    - 多个 API 提供商配置（如火山引擎、Gemini 等）
    - 模型映射（前端模型 => 实际调用模型），支持全局映射和提供商级别映射
    - 忽略 SSL 证书错误选项
- 保存后会写入 `config.json`，下次启动直接读取，无需再设置环境变量。

### 提供商配置说明

系统支持配置多个 API 提供商。当收到请求时，会按以下顺序解析：
1. 首先在所有提供商的模型映射中查找匹配的模型
2. 如果找到匹配，使用该提供商的配置（URL、API Key、映射后的模型）
3. 如果未找到，则使用全局默认配置

**URL 模板变量**: 提供商的 `target_url` 支持 `{model}` 占位符，会自动替换为映射后的模型名称，适用于 Gemini 等需要在 URL 中指定模型的 API。

### 4. 调用方法

程序启动后，你可以像调用本地 Ollama 或 OpenAI 一样调用它。

**使用 curl 测试:**

```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{
     "model": "doubao-seed-1-6-251015",
     "messages": [
        {
            "role": "user",
            "content": "你好，请介绍一下你自己"
        }
    ],
    "stream": true
}'
```

**在客户端软件中使用:**

- **Base URL**: `http://<跳板机IP>:8080/v1` (注意有些客户端需要加 `/v1`，有些直接写 `http://<跳板机IP>:8080`)
- **API Key**: 任意填写 (因为跳板机已经配置了真实的 Key) 或 留空
- **Model**: 输入你想要调用的模型 ID
  - 可以直接使用后端模型名（如 `doubao-seed-1-6-251015`）
  - 也可以使用映射的前端模型名（如 `qwen3:latest`），系统会自动映射到对应的后端模型

## 配置文件示例

`config.json` 文件结构：

```json
{
  "config": {
    "target_url": "https://ark.cn-beijing.volces.com/api/v3/chat/completions",
    "api_key": "your-api-key",
    "model_map": {
      "qwen3:latest": "deepseek-v3-2-251201"
    },
    "ignore_cert_errors": false,
    "providers": [
      {
        "id": "provider-1",
        "name": "Volcengine",
        "target_url": "https://ark.cn-beijing.volces.com/api/v3/chat/completions",
        "api_key": "your-volcengine-key",
        "model_map": {
          "qwen3-next:latest": "doubao-seed-1-6-251015"
        }
      },
      {
        "id": "provider-2",
        "name": "Gemini",
        "target_url": "https://generativelanguage.googleapis.com/v1beta/models/{model}:generateContent",
        "api_key": "your-gemini-key",
        "model_map": {
          "qwen3-vl:8b": "gemini-2.5-flash"
        }
      }
    ]
  },
  "credentials": {
    "username": "admin-xxxx",
    "password": "your-password"
  }
}
```

## 关于多线程与并发

Go 语言的 `net/http` 标准库服务器默认就是并发处理的。每个进入的 HTTP 请求都会在一个独立的 Goroutine 中处理。因此，这个程序天生支持多用户同时连接，无需额外配置多线程。

## 技术架构

- **语言**: Go 1.21+
- **HTTP 服务**: 标准库 `net/http`
- **Gemini SDK**: `google.golang.org/genai` (支持 Gemini 原生 API 调用)
- **并发模型**: Goroutines + 读写锁 (sync.RWMutex)
- **配置持久化**: JSON 文件
- **会话管理**: 基于 Cookie 的会话认证

## 支持的 API 端点

- `GET /` - 健康检查
- `GET /health` - 健康检查
- `POST /v1/chat/completions` - OpenAI 兼容的聊天完成接口
- `GET /admin` - 管理后台首页（需登录）
- `GET /admin/login` - 登录页面
- `POST /admin/login` - 登录处理
- `POST /admin/logout` - 退出登录
- `GET /admin/config` - 获取当前配置（需登录）
- `POST /admin/config` - 更新配置（需登录）

## 许可证

本项目仅供学习和个人使用。
