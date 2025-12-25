# AI API Proxy (Go)

这是一个使用 Go 语言编写的轻量级 AI API 中转程序。它可以运行在本地或跳板机上，将 OpenAI 兼容的 API 请求转发到外部服务（如火山引擎、DeepSeek、OpenAI、Gemini 等）。

## 功能特点

- **高性能**: Go 语言编写，原生支持高并发。
- **流式传输**: 支持 SSE 流式输出。
- **配置简单**: 支持环境变量或 Web UI 配置。
- **兼容性**: 提供 OpenAI 兼容接口 `/v1/chat/completions`。
- **管理后台**: 自带 Web UI，可在线管理 API Key 和模型映射。

## Docker 部署 (推荐)

已提供构建好的镜像：`ccr.ccs.tencentyun.com/songhappy/aiproxy-public:latest`

### 1. 准备工作

创建一个目录用于存放数据，并进入该目录：

```bash
mkdir aiproxy-public && cd aiproxy-public
```

### 2. 运行命令

根据你的网络环境选择启动方式。我们将当前目录挂载到容器内的 `/data`，以便持久化保存 `config.json`。

#### 1. 国内 AI 服务 (无需代理)

如果你只使用国内的 AI 服务（如火山引擎、DeepSeek），直接运行：

```bash
docker run -d \
  --name aiproxy-public \
  --restart always \
  --network host \
  -v $(pwd):/data \
  ccr.ccs.tencentyun.com/songhappy/aiproxy-public:latest
```

#### 2. 使用 Gemini (需要代理)

如果你需要使用 Gemini 等国际服务，需要配置本地代理（假设本地代理端口为 `10808`）：

```bash
docker run -d \
  --name aiproxy-public \
  --restart always \
  --network host \
  -v $(pwd):/data \
  -e HTTP_PROXY="http://127.0.0.1:10808" \
  -e HTTPS_PROXY="http://127.0.0.1:10808" \
  ccr.ccs.tencentyun.com/songhappy/aiproxy-public:latest
```

> **注意**: 使用 `--network host` 模式可以让容器直接使用宿主机的网络和代理，端口默认为 `8080`。

## 本地编译运行

如果你想从源码运行：

1.  **编译**: `go build -o aiproxy-public main.go`
2.  **运行**:
    ```bash
    # Linux / macOS
    export PORT=8080
    ./aiproxy-public
    ```

## 配置与使用

### ⚠️ 重要：配置说明

程序启动后，**必须**访问管理后台进行配置才能使用！

1.  **获取账号**: 查看容器日志或控制台输出，获取随机生成的管理员账号和密码。
    ```bash
    docker logs aiproxy-public
    ```
2.  **登录后台**: 浏览器访问 `http://<服务器IP>:8080/admin`。
3.  **添加供应商**: 在后台添加你需要的 AI 供应商（如 DeepSeek、Volcengine、Gemini 等），配置对应的 API Key 和模型映射。
4.  **保存生效**: 配置会自动保存到挂载的 `config.json` 文件中。

### 调用接口
程序对外暴露 OpenAI 兼容接口。

**Curl 示例**:
```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{
     "model": "gemini-pro",
     "messages": [{"role": "user", "content": "Hello"}],
     "stream": true
}'
```
