# cf-dns-select — 飞牛 fnOS 应用包（fpk）

将 [neon9809/cf-dns-select](https://github.com/neon9809/cf-dns-select)
（Cloudflare 最优节点自动测速 + 多实例 DNS 重写，内置 Web Dashboard）
以 **Docker 应用**形态打包为飞牛 fnOS 的 `.fpk` 安装包。

**版本约定**：包版本与上游应用版本保持一致（当前 `0.4.0-1`），
compose 镜像固定为 `ghcr.io/neon9809/cf-dns-select:0.4.0-1`，不使用 latest——
保证同一个 .fpk 在任何时间安装出的内容完全一致，可复现、可回滚。

应用代码不变、只是安装包需要重发时，用修订后缀另发一版（如 `0.4.0-1`），不改动应用版本号：
`0.4.0` 的安装包在打包时更新说明被截断（manifest 的值里写了 `#`，官方 fnpack 把它当成注释），
`0.4.0-1` 是同一份代码重新打包的版本。

## 访问模型（0.4.0 起）

从 0.4.0 起，本包**只通过飞牛统一网关提供访问入口**，不再映射对外端口：

```
浏览器 ──飞牛桌面「CF DNS 优选」──▶ 飞牛统一网关（校验飞牛登录态）
                                        │  /app/cf-dns-select/…（保留前缀）
                                        ▼
                       宿主机 ${TRIM_APPDEST}/app.sock
                                        │
        ┌───────────────────────────────┴────────────────────────────────┐
        │ 容器 cf-dns-select-gateway（镜像内 fnos-launcher，包用户身份）    │
        │ 去掉前缀 → 反向代理；返回时把页面 / 脚本里的地址改回带前缀         │
        └───────────────────────────────┬────────────────────────────────┘
                                        │  http://127.0.0.1:${BIND_PORT}
                                        ▼
        ┌────────────────────────────────────────────────────────────────┐
        │ 容器 cf-dns-select（应用本体）                                   │
        │ Dashboard 只监听 IPv4 回环地址 127.0.0.1:${BIND_PORT}            │
        └────────────────────────────────────────────────────────────────┘
```

- **宿主机上没有任何对外监听端口**：没有 `ports` 映射；应用本体只监听 `127.0.0.1`（仅 IPv4 回环，
  不监听 IPv6），局域网访问不到；
- **不创建任何 Docker 网络**：两个容器都是 host 网络，compose 不定义 `networks`；
- 应用本体未启动或暂时连不上时，入口返回 503 提示页「CF DNS 优选正在启动」，而不是空白页；
- 网关只负责校验飞牛登录态，应用自身的登录密码照常生效（独立密码，与飞牛账号无关）。

采用 host 网络的原因与之前相同：测速优选需要对 Cloudflare 全部 IP 段做 TCPing / HTTPing / 下载测速，
IPv6 测速要求容器持有真实的宿主 IPv6 路由。host 网络下容器与宿主共用网络栈，
所以应用本体监听的 `127.0.0.1:${BIND_PORT}` 就是宿主机回环上的端口，只有本机进程能连到。

### 统一网关入口容器为什么要以包用户身份运行

网关连接的是应用目录 `${TRIM_APPDEST}` 下的 socket，容器需要在这个目录里创建文件。
应用目录归应用包用户所有，所以入口容器用 `user: "${TRIM_UID:-${PUID:-1000}}:${TRIM_GID:-${PGID:-1000}}"`
运行：优先取飞牛提供的 `TRIM_UID` / `TRIM_GID`，取不到时回退到随包 `.env` 里的 `PUID` / `PGID`
（由生命周期脚本按包用户写入）。socket 权限设为 0666，宿主机上的网关进程才能连接。

### fnos-launcher 做了什么

镜像里的 `/usr/local/bin/fnos-launcher`（源码在仓库 `fnos/` 目录）是专门给飞牛包用的反向代理，
通用 Docker 部署不会启动它。这样应用本体不需要为统一网关做任何改造：

- 进来的请求去掉 `/app/cf-dns-select` 前缀后转给应用本体（官方网关转发时保留前缀）；
- 网关附加的用户信息头（`X-Trim-Userid` 等）不往下传——应用不使用它们；
- 返回的 HTML / JS 里根路径地址（`/assets/…`、`/api/…`）改回带前缀的绝对地址，跳转的 `Location` 同理；
- 应用的会话 Cookie 作用域收窄到 `/app/cf-dns-select`：统一网关下所有应用与飞牛系统界面同源，
  `Path=/` 的 Cookie 会随同一主机上的每个请求发出去（其他应用的后端也能收到本应用的登录令牌）；
- `fnos-launcher -check` 经 socket 请求 `/api/health`，供容器健康检查使用。

## 目录结构

```
cf-dns-select-fpk/
├── manifest                        # 应用元数据（appname/version=0.4.0-1/platform=all/os_min_version=1.2.1200）
├── SUBMISSION.md                   # 提交审核说明（host 网络论证 / 暴露面 / 访问控制 / 权限模型）
├── ICON.PNG / ICON_256.PNG         # 包图标 64/256
├── app/
│   ├── docker/
│   │   ├── docker-compose.yaml     # 两个 service，同一镜像 ghcr.io/neon9809/cf-dns-select:0.4.0-1
│   │   ├── .env                    # BIND_PORT / PUID / PGID 默认值（随包携带）
│   │   └── env/app.env             # 运行参数默认值（TZ，随包携带，安装后必然存在）
│   └── ui/
│       ├── config                  # 统一网关入口（gatewayPrefix / gatewaySocket）
│       └── images/icon_{64,256}.png
├── cmd/                            # 沙箱生命周期脚本
│   ├── main                        # start/stop/status（补齐主副本 + 同步 + 纠正不一致的容器）
│   ├── install_callback            # 声明门禁 + 端口占用检测 + 生成主副本 + 同步 + 重建
│   ├── config_callback             # 「应用设置」提交后更新主副本并重建容器
│   ├── upgrade_callback            # 升级后从主副本恢复参数文件（含 0.3.x / v1.0.x 迁移）
│   └── 其余 install/upgrade/uninstall/config 存根
├── config/
│   ├── privilege                   # run-as=package + join-groups=[docker]（重建容器所需）
│   └── resource                    # docker-project 声明（由应用中心托管 compose 生命周期）
└── wizard/
    ├── install                     # 使用声明 → 内部端口 → 密码/时区
    └── config                      # 「应用设置」里可再次修改全部字段
```

## 关键设计

- **镜像固定版本**：两个 service 都引用 `ghcr.io/neon9809/cf-dns-select:0.4.0-1`。
  升级 = 发布新 .fpk（新 tag 新镜像），不追上游 floating tag。
- **桌面入口**：`app/ui/config` 声明 `gatewayPrefix: /app/cf-dns-select`、`gatewaySocket: app.sock`，
  `protocol` 与 `port` 被网关忽略。manifest 不声明 `service_port`，并设 `checkport=false`
  （没有可探测的对外端口）。
- **os_min_version = 1.2.1200**：应用只通过统一网关提供入口，系统必须支持统一网关
  （与 neon-mpassistant 的取值一致）。
- **安装时端口占用检测**：首次安装若内部端口已被本机其他服务占用，中止安装并给出可见提示，
  避免装完后应用本体反复重启。
- **参数文件随包携带**：`app/docker/.env` 与 `env/app.env` 打进包内，compose 用官方文档明确支持的
  `${TRIM_APPDEST}/docker/...` 绝对路径引用。应用文件一落地这两个文件就存在——无论应用中心在哪个阶段
  拉起 docker-project，都不会出现 `env file ... not found` 导致的安装失败。
- **向导值 → 主副本 → 同步**：
  - 运行参数主副本 `${TRIM_PKGETC}/app.env`（时区、密码）、部署参数主副本
    `${TRIM_PKGETC}/deploy.conf`（`BIND_PORT`），升级保留、600 权限；
  - `install_callback` 用向导值生成主副本后同步到 target 内的引用路径；
  - `upgrade_callback` 在包覆盖 target 后从主副本恢复，并整理旧版本的主副本格式（见下）；
  - `cmd/main start` 每次启动前做一次自愈同步，并纠正与当前配置不一致的容器；
  - `config_callback` 处理「应用设置」提交：更新主副本、同步并重建容器
    （端口或密码留空表示保持不变；新密码无法保存时整次设置不落盘）。
- **监听地址与来源白名单不在向导里配置**：由 docker-compose.yaml 固定为
  `DSA_LISTEN=127.0.0.1:${BIND_PORT}`、`DSA_ALLOWED_CIDRS=127.0.0.1/32`。
  `environment` 的优先级高于 `env_file`，旧版本主副本里残留的 `DSA_LISTEN` /
  `DSA_ALLOWED_CIDRS` 不会生效。
- **向导字段**：
  - `wizard_agreement` → 使用声明确认（radio 必选；不同意时安装中止并展示原因）；
  - `wizard_port` → 应用本体的内部监听端口（正则精确限定 100–65535，与脚本校验一致）；
  - `wizard_password` → `DSA_PASSWORD`（留空则每次启动随机生成，打印在容器日志）；
  - `wizard_tz` → `TZ`。
- **登录密码的写法**：`DSA_PASSWORD` 写进 `env/app.env` 时一律用字面量——不含单引号用 `'…'`，
  含单引号用 `"…"`。Compose 解析 `env_file` 时，不带引号的值会去掉首尾空白与成对引号、
  截掉 ` #` 起的注释、展开 `$` 变量，密码里带这些字符就会「设置了却登录不上」（0.3.x 的隐患）。
  无法安全表示的密码（含换行、以反斜杠结尾、同时含单引号与 `" \ $`）在向导提交时直接拒绝并说明原因。
- **数据持久化**：`${TRIM_PKGVAR}/data:/app/data`，`config.json` 与 `colo_ip_db.json`
  均存于应用沙箱内。
- **最小权限**：生命周期脚本以包用户运行，仅加入 docker 组；两个容器内都不是 root
  （应用本体为镜像自带的 uid 1000，入口容器为包用户）。未声明 data-share / usr-local-linker。
- **platform=all**：官方镜像为 amd64/arm64 双架构。

## 从旧版本升级

无需卸载，直接安装新包。`upgrade_callback` 会把旧版本的主副本整理成当前格式：

| 旧版本 | 处理方式 |
| --- | --- |
| 0.3.x | `deploy.conf` 只保留 `BIND_PORT`（`NET_MODE` 不再使用）；`app.env` 只保留 `TZ` 与 `DSA_PASSWORD`（`DSA_LISTEN`、`DSA_ALLOWED_CIDRS` 不再下发）；没有 `BIND_PORT` 时端口取自旧的 `DSA_LISTEN`；旧的不加引号密码换算成应用当时实际收到的值并转成字面量写法，升级后原密码继续可用 |
| v1.0.x | 运行参数从 `${TRIM_PKGVAR}/env/app.env` 迁移到 `${TRIM_PKGETC}/app.env` |

0.3.x「端口映射模式」的应用容器建在 `cf-dns-select-bridge` 服务下，新编排里已经没有这个服务。
Compose 会把它当作孤儿原样保留，而新服务要用的容器名同样是 `cf-dns-select`，不清理就会因重名创建失败。
因此 `upgrade_callback` 会删除不属于当前服务的同名旧容器，脚本里的 `docker compose up` 也一律带
`--remove-orphans`；「host 模式」的旧容器属于当前服务，由应用中心按新编排重建，不需要额外处理。

升级后访问方式有变化：原来 `http://NAS地址:端口` 的直接访问入口不再存在，
改为从飞牛桌面打开「CF DNS 优选」，经统一网关访问；原「端口映射（bridge）模式」及其
「IPv6 测速不可用」的限制一并取消。

## 图标（logo）

按平台规范，应用包必须包含：

| 文件 | 用途 | 要求 |
| --- | --- | --- |
| `ICON.PNG` | 包图标（应用中心等） | PNG 64×64，≤1024KB |
| `ICON_256.PNG` | 包图标高清 | PNG 256×256 |
| `app/ui/images/icon_{64,256}.png` | 桌面入口图标（`config` 中 `images/icon_{0}.png` 引用） | 同上 |

当前四个文件由 `logo.png`（512×512 源图）生成：`fpksb icons . --from logo.png`
会做面积法缩放并按规范加圆角蒙版。要更新 logo，替换 `logo.png` 后重新执行该命令即可；
也可直接用同名文件覆盖这四个 PNG（保持尺寸、sRGB、圆角矩形风格），然后重新 `fpksb build`。

## 构建与校验

```bash
fpksb check cf-dns-select-fpk          # 沙箱配置一致性校验（含统一网关入口、网络口径检查）
fpksb build cf-dns-select-fpk -o dist/cf-dns-select.fpk --packer internal   # 未签名包，仅本地调试
# 上架用的包必须用官方工具签名：
cd cf-dns-select-fpk && fnpack build --key ./developer.key --cert ./developer.crt
# 本地导入过开发者证书（fnpack cert import）时直接 fnpack build
```

## 自动构建（GitHub Actions）

`.github/workflows/docker-publish.yml` 在推送 `v*` 标签时自动完成：

1. **镜像**：校验标签与 manifest 版本一致 → 构建前端 → 多架构（amd64/arm64）镜像推送 GHCR
   （`:版本号`、`:v版本号`；标签不带 `-` 后缀时还会更新 `:latest`）。通用 Docker 部署与飞牛包共用这一个镜像；
2. **应用包**：`fpksb check --strict`（有警告即失败，审核口径按硬约束处理）→ 校验镜像已发布、
   为 amd64/arm64 双架构、含统一网关入口程序且内置版本与标签一致 → 三方版本一致性 →
   下载官方 fnpack（钉死版本与 sha256）→ 冒烟测试 → 用仓库 Secret 里的开发者证书签名打包 →
   校验包结构、审核口径（无端口映射、只监听 IPv4 回环、不定义 Docker 网络、统一网关入口完整）与签名 →
   生成 `SHA256SUMS.txt` → 附着到同名 Release。

发版时保证 manifest.version、compose 镜像标签、git 标签三者一致（如 `0.4.0-1` / `:0.4.0-1` / `v0.4.0-1`）：

```bash
git tag v0.4.0-1 && git push origin v0.4.0-1
```

三者不一致时 CI 直接失败，防止版本漂移。Secret 名称：`FPK_SIGNING_KEY`（私钥）、
`FPK_SIGNING_CERT`（证书）；标签触发时缺少任一项，CI 拒绝产出 Release 附件。

## 安装到飞牛 fnOS

1. 应用中心 → 手动安装 → 选择 `cf-dns-select.fpk`（本地测试用），
   或下载 Release 附件后在设备上执行 `appcenter-cli install-fpk cf-dns-select.fpk`；
2. 阅读并在「使用声明」步骤选择同意，确认内部端口（默认 8080）、可选的登录密码、时区；
3. 从桌面打开「CF DNS 优选」，用设置的密码登录 Dashboard
   （密码留空时执行 `docker logs cf-dns-select` 查看随机生成的登录密码）。

排查入口问题时：

```bash
docker ps --filter name=cf-dns-select                       # 应有应用本体与入口两个容器
docker logs cf-dns-select-gateway                           # 入口容器日志
ls -l /var/apps/cf-dns-select/target/app.sock               # 网关 socket 应已创建
ss -lntp | grep 127.0.0.1:8080                              # 应用本体只监听 IPv4 回环
curl --unix-socket /var/apps/cf-dns-select/target/app.sock \
     http://gateway/app/cf-dns-select/api/health            # 应返回 {"status":"ok",...}
```
