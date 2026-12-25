# VictoriaLogs 日志上报

在应用 YAML 中配置 `go.log.victorialogs`，框架 `mgin.Init` 自动安装内置处理器，无需业务代码注册。地址为采集服务基地址，框架追加 `/insert/opentelemetry/v1/logs`，使用 **OpenTelemetry OTLP/HTTP + protobuf** 协议提交日志（VictoriaLogs 的 OTLP 接口只接受 protobuf 编码，不接受 JSON）。

```yaml
go:
  application:
    name: myapp
  logger:
    level: info
    outputs:
      - target: victorialogs
      # 可同时添加 target: console 或 file
  log:
    sink:
      queue: 100
      workers: 1
      shutdown: 3000
    victorialogs:
      url: https://172.16.88.119:37624
      api_token: "填写采集服务令牌"
      http_user: "vlogs" # 使用 http_pass 时的 Basic Auth 用户名
      http_pass: "" # VictoriaLogs -httpAuth.password；配置后优先于 api_token
      api_crt: |
        -----BEGIN CERTIFICATE-----
        填写完整 api.crt PEM 内容
        -----END CERTIFICATE-----
      insecure_skip_verify: false # 仅测试环境可设为 true，跳过 HTTPS 证书校验
      request: true
      client: true
      timeout: 5000
      batch_size: 100
```

三类日志共用一个批次。每批最多 `batch_size` 条，未配置或小于等于 0 时默认 100 条。满批或首条日志进入批次满 1 分钟即发送，关闭时尽力发送剩余日志。每批发送一个 gzip 压缩的 OTLP 请求（`Content-Encoding: gzip`），503 时整批重试。

OTLP 资源属性 `service.name` 取应用名。`request` 上报 PostLog，映射为 `type: request`；`client` 独立上报每次 client.Call 的服务、方法、路径、结果和耗时（含重试尝试），同样使用 `type: request`，不受运行日志级别过滤；运行日志在 `go.logger.outputs` 选择 `victorialogs`，使用 `type: console`，保留调用位置和 request_id，遵循 logger.level。`app`、`type`、`level`、`request_id` 作为日志属性（`level` 保留旧字段名便于查询，同时写入 OTLP `severity_text`/`severity_number`）；原始 PostLog/Record 字段按 JSON 标签平铺为属性，嵌套对象/数组分别映射为 OTLP `kvlistValue`/`arrayValue`。应用名称必须符合采集接口的 1–100 字符命名规则。

`outputs` 非空时替代旧 `out/file` 配置。启用 VictoriaLogs 不会取消已配置的 MongoDB 接口日志存储；仅重定向时清空旧 `go.log.req`。client 上报的是调用摘要，不额外采集请求认证头和响应正文。

每个 handler 最多积压 100 条，单协程 FIFO 消费；满时淘汰最早待写日志，为新日志腾出空间。旧 queue 大于 100 时归一为 100，workers 统一为 1；较小 queue 仍有效。当前正在写入的日志不属于等待队列。

默认使用配置的 PEM 验证 TLS 证书和主机名；设置 `insecure_skip_verify: true` 后跳过 HTTPS 证书校验（仅建议测试环境使用）。默认请求头为 `Authorization: Bearer <api_token>`；配置 `http_pass` 后改用 `Authorization: Basic ...`，用户名取 `http_user`，为空时默认为 `vlogs`；两种模式都使用 `Content-Type: application/x-protobuf`。每次请求默认超时 5 秒；503 最多尝试 3 次，间隔 100/200ms。任意 2xx 表示采集服务接收成功（OTLP 通常返回 200），不代表已可查询；其他状态及网络错误记录为 handler 失败。失败不无限重试，进程退出尽力排空，内存队列不保证持久化投递。

日志正文最大 1MiB，超过时处理失败。凭据只放应用私有配置，不提交版本库。
