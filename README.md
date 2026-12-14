# llama-monitor

llama-monitor 是 **llama.cpp 的模型运行监控器**。同一份采集数据供飞牛桌面、独立监控网页和 [Regisseur](https://github.com/G3NSOU/Regisseur) 使用。网页展示当前任务、队列、输入处理进度、生成速率及已结束任务数。

原始日志保留最近 15 分钟，可按模型、级别和关键字筛选，导出 JSONL。登录后可调整 Regisseur 接收的级别。默认只转发错误摘要，正常提示词缓存淘汰只留在原始日志。模型和推理服务由你现有的 llama-server 提供。

## 运行环境

- Linux 主机或飞牛 fnOS，Go 1.24 或更高版本用于构建。x86-64 为已验证平台。
- 一个或两个可达的 llama-server HTTP 服务，支持 /health、/slots、/metrics。没有 CPU 向量服务时，可将 MONITOR_CPU_URL 设为 off。
- 两个服务使用同一份 API 密钥文件。开启 --metrics，保留 /slots。需要任务输入总量、结束计数和日志时，配置 Docker 本机 syslog 转发。
- 该界面面向受信任的内网。状态 API 可供 Regisseur 访问。原始日志和设置需要独立密码。

## 快速开始

```
git clone https://github.com/G3NSOU/llama-monitor.git
cd llama-monitor
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o llama-monitor .
cp monitor.env.example monitor.env
chmod 600 monitor.env
# 修改 monitor.env 中的监听地址、管理电脑 IP、模型地址、标签、密钥和日志目录。
set -a
. ./monitor.env
set +a
./llama-monitor
```

在配置的管理电脑中打开 http://监控主机:18083/，第一次打开时创建日志密码。之后在「设置」里可以更改，改密会撤销其他会话。状态接口为 /api/v1/status，Regisseur 使用这个完整 URL。现有模型端口和应用接入方式可保持原样。

## 怎么接原始日志

让不同服务使用各自的 syslog tag。将下面的 Compose 片段分别加入对应服务。GPU 用 llama-monitor-gpu，CPU 用 llama-monitor-cpu。syslog 一定指向与监控进程同一台主机的回环地址。

```
logging:
  driver: syslog
  options:
    syslog-address: "udp://127.0.0.1:15142"
    syslog-format: rfc5424micro
    tag: llama-monitor-gpu
    mode: non-blocking
    max-buffer-size: 1m
```

给 llama-server 的现有参数加入 --metrics --log-prefix --log-colors off --log-verbosity 4，然后用你原先的方式重建需要改动的模型容器。模型权重、量化、上下文长度和显卡选择仍由 llama-server 配置。诊断日志的详细程度取决于服务的日志级别，监控保留它实际收到的原始日志。

## 自定义与迁移

| 环境变量 | 含义 |
| --- | --- |
| MONITOR_HOST、MONITOR_PORT | 监控网页与共享 API 监听 IP 和端口，端口默认 18083 |
| MONITOR_GPU_URL、MONITOR_CPU_URL | 模型 HTTP 基础地址，值为 off 时隐藏对应模型。留空使用监听 IP 和 18081／18082 |
| MONITOR_GPU_MODEL、MONITOR_CPU_MODEL | 界面显示名，建议填已有模型 ID，和实际推理 API 请求独立 |
| MONITOR_KEY_FILE | 两个模型服务共用 API 密钥的文件路径 |
| MONITOR_LOG_DIR | 可写的私有目录，存放近 15 分钟日志、转发规则和已经加盐派生的密码摘要 |
| MONITOR_SETUP_IP | 允许首次设置密码的管理电脑 IP。初始化后仍可正常访问，可从实际启动环境移除此环境变量。 |
| MONITOR_SYSLOG_ADDR | 回环 UDP 地址，默认 127.0.0.1:15142 |

迁移时更新监听和模型的地址，再用新主机上的私有路径保存密钥与日志。若需保留旧密码和转发规则，在停止旧采集器后，以受限制的文件权限迁移日志目录。超过 15 分钟的排障材料应使用导出功能留档。内存中的会话随进程重启失效。

在长期使用的 Linux 主机上，可以让你已有的进程管理器负责随主机启动。[examples/llama-monitor.service](examples/llama-monitor.service) 是 systemd 系统服务示例，按本机账号与路径修改再安装。使用示例时，先创建 llama-monitor 专用账号，安装可执行文件到 /usr/local/bin/llama-monitor，将环境文件放入 /etc/llama-monitor/monitor.env，并让该账号仅能读取模型密钥。安装后执行 systemctl enable --now llama-monitor.service。

## 飞牛桌面入口

在有官方 fnpack 的主机运行：

```
fnpack build --nosign -d fnos-package
```

从飞牛「应用中心 → 手动安装」选取生成的 FPK。开发包未签名。桌面应用是已运行监控服务的入口，默认打开同一设备的 18083 端口。改端口时同步调整 fnos-package/app/ui/config 再打包。安装桌面入口和启动采集服务是两步。

## 验证与限制

```
go test -race ./...
```

结束任务数依据已接收的槽位结束日志，包含已进入槽位后结束的任务。生成阶段显示已生成 token 和采样速度。队列取自 llama-server 指标。UDP 日志受发送方级别、容器日志缓冲和采集器在线状态影响。保留窗口从当前时间回看 15 分钟，内存索引上限为 64 MiB，达到上限会在界面提示。

[MIT 许可](LICENSE)
