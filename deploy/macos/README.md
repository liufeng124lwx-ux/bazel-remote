# 在 macOS 上部署 bazel-remote 缓存服务器

bazel-remote 以 launchd 系统服务的形式原生运行在 Mac 上，不需要 Docker。它可以同时作为 ccache 和 Xcode 编译缓存的远端存储。

## 一键部署

在开发机上（需要 Go 和 Xcode 命令行工具）：

```sh
# 部署到一台或多台 Mac，-- 后面的参数会传给 install.sh
deploy/macos/deploy-remote.sh admin@cache1.local -- --max-size 500
```

脚本会做这几件事：

1. 编译同时支持 Apple 芯片和 Intel 的通用二进制，并打包。
2. 通过 SSH 把安装包传到目标机器。
3. 在目标机器上运行 `install.sh`。执行时会要求输入 sudo 密码，并确认安装设置。

目标机器需要满足两个条件：

- 打开"远程登录"：系统设置 > 通用 > 共享 > 远程登录。
- 登录用的账号是管理员。

如果目标机器没法用 SSH 连接，可以手动安装：

```sh
deploy/macos/package.sh                   # 生成 dist/bazel-remote-macos-<版本>.tar.gz
# 把安装包拷到目标机器，然后在目标机器上运行：
tar xzf bazel-remote-macos-*.tar.gz && cd bazel-remote-macos-*/
sudo ./install.sh --max-size 500
```

## 安装选项

| 选项 | 说明 |
|---|---|
| `--dir PATH` | 缓存目录。默认是 `/opt/bazel-remote/cache.noindex`。目录名以 `.noindex` 结尾时，Spotlight 不会索引它。也可以用外置磁盘，比如 `/Volumes/Cache/bazel-remote` |
| `--max-size GB` | 缓存上限，超出后按 LRU 清理旧数据。首次安装默认取磁盘剩余空间的 70% |
| `--port PORT` | HTTP 端口，默认 8080 |
| `--grpc-port PORT` | 同时提供 Bazel 的 gRPC 接口。默认关闭，ccache 和 Xcode 都只用 HTTP |
| `--htpasswd FILE` | 开启密码认证。用 `htpasswd -cB FILE 用户名` 生成这个文件 |
| `--allow-unauthenticated-reads` | 配合 `--htpasswd` 使用：只有写入需要密码，读取不需要 |
| `--no-auth` | 关闭之前开启的密码认证 |
| `--no-fsync` | 写入时不强制刷盘，写入速度约快 8 倍。代价是断电前刚写入的少量数据会丢失，之后变成缓存未命中 |
| `--no-system-tuning` | 不修改系统设置（见下文） |
| `--yes` | 跳过确认提示 |
| `--uninstall [--purge]` | 卸载服务。默认保留缓存数据，加上 `--purge` 会把缓存、配置和日志一起删除 |

**升级**：重新运行一次部署命令，不用带安装选项，原来的设置会保留。新版本有问题时，可以用 `bazel-remotectl rollback` 回到上一个版本。

**修改设置**：重新运行安装命令，只带上要修改的选项，比如 `-- --max-size 800`。

## 安装了什么

| 内容 | 位置 |
|---|---|
| 程序、配置、统计历史 | `/opt/bazel-remote/{bin,etc,var}` |
| 缓存服务 | `/Library/LaunchDaemons/com.bazel-remote.server.plist`。开机自启，进程退出后 5 秒内自动重启。以专用的隐藏账号 `_bazelremote` 运行，不用 root |
| 看门狗 | `/Library/LaunchDaemons/com.bazel-remote.watchdog.plist`，每分钟运行一次（下文详细说明） |
| 日志 | `/Library/Logs/bazel-remote/`，单个文件超过 50MB 自动轮转，保留 5 份 |
| 管理命令 | `/usr/local/bin/bazel-remotectl` |

看门狗每分钟做这几件事：

- 检查服务是否响应。连续 3 次没有响应就重启服务。进程还在、但不再响应请求的情况，launchd 发现不了，要靠这一步处理。
- 每次开机后重新把网络连接队列设为 1024。
- 磁盘占用超过 95% 时，在日志里写警告。
- 轮转日志。

系统设置（不想修改的话，加 `--no-system-tuning`）：

- 网络连接队列从 128 调到 1024。默认值在几百个客户端同时连接时会溢出，连接会被拒绝。
- 不睡眠，磁盘不休眠。断电恢复后自动开机。
- 缓存目录排除出 Spotlight 索引和 Time Machine 备份。
- 如果缓存放在外置磁盘：设置为开机就挂载，不需要先登录。
- 如果开着防火墙：允许外部连接 bazel-remote。

## 日常管理

```sh
bazel-remotectl status        # 运行状态、缓存和磁盘占用、监控看板地址
bazel-remotectl logs -f       # 实时查看日志
bazel-remotectl restart       # 重启服务
bazel-remotectl rollback      # 回到升级前的版本
```

## 监控

用浏览器打开 `http://<服务器>:8080/stats`，可以查看：

- 按客户端（ccache、Xcode）分开的命中率
- 请求速率、网络流量
- p99 延迟
- 缓存大小和清理速度
- 异常请求
- 内存和文件句柄

时间范围可以选 1 小时、6 小时、24 小时或 7 天，历史数据重启后仍然保留。页面底部有按客户端汇总的表格。

如果已经在用 Prometheus 和 Grafana，可以抓取 `http://<服务器>:8080/metrics`。主要指标：

| 指标 | 含义 |
|---|---|
| `bazel_remote_http_cache_requests_total{client,kind,method,result}` | 请求数。`client` 取值为 ccache、xcode、bazel 或 other；`result` 取值为 hit、miss、stored、rejected、error 或 cancelled |
| `bazel_remote_http_cache_bytes_total{client,direction}` | 流量 |
| `bazel_remote_http_cache_request_duration_seconds` | 延迟分布 |
| `bazel_remote_disk_cache_size_bytes` | 当前缓存大小 |
| `bazel_remote_disk_cache_evicted_bytes_total` | 累计清理掉的数据量 |
| `bazel_remote_disk_cache_eviction_backlog_bytes` | 等待删除的数据量 |
| `bazel_remote_disk_cache_backpressure_waits_total` | 写入因等待清理而排队的次数 |

ccache 命中率的 PromQL 示例：

```
sum(rate(bazel_remote_http_cache_requests_total{client="ccache",kind="ac",method="GET",result="hit"}[1h]))
/ sum(rate(bazel_remote_http_cache_requests_total{client="ccache",kind="ac",method="GET",result=~"hit|miss"}[1h]))
```

## 客户端配置

ccache，在 `ccache.conf` 或环境变量里设置：

```
remote_storage = http://<服务器>:8080|layout=bazel
```

Xcode：在每台开发机上运行安装包 `client/` 目录里的脚本，再按提示加两个 build setting：

```sh
./install-xcode-cas-proxy.sh --remote http://<服务器>:8080
```

详见 `client/README.md`。

## 从 Docker 迁移

1. 停掉旧容器，并取消它的自动重启：

   ```sh
   docker stop <容器名>
   docker update --restart=no <容器名>
   ```

   安装脚本检测到端口被 Docker 占用时会提示这一步。

2. 处理缓存数据。最简单的做法是不迁移，从空缓存开始，跑一两天就会重新积累起来。

   如果想保留旧数据，可以用 `docker cp <容器名>:/data <目标目录>` 把缓存拷出来，再用 `--dir <目标目录> --max-size <GB>` 安装。容器里的路径以你们当时的配置为准。拷出来的目录如果原本属于 root，安装脚本会把它的所有者改成服务账号；文件很多时这一步会比较慢。

3. 服务地址和端口保持不变，客户端不需要改配置。

## 常见问题

| 现象 | 处理 |
|---|---|
| 安装后服务没起来 | 先看 `bazel-remotectl logs`。缓存放在外置磁盘时，确认磁盘已经挂载 |
| 其他机器连不上 | 在服务器本机运行 `curl http://127.0.0.1:8080/status`。本机能连上，说明是网络或防火墙的问题 |
| 命中率低 | 看监控看板。清理速度持续很高，说明缓存容量偏小；Xcode 命中率低，通常是不同机器的编译参数或路径不一致 |
| 磁盘快满了 | 调小 `--max-size`，或者清理磁盘上的其他文件。看门狗会在日志里报警 |
