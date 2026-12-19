# cf-dns-select — 飞牛 fnOS 应用包（fpk）

将 [neon9809/cf-dns-select](https://github.com/neon9809/cf-dns-select)
（Cloudflare 最优节点自动测速 + 多实例 DNS 重写，内置 Web Dashboard）
以 **Docker 应用**形态打包为飞牛 fnOS 的 `.fpk` 安装包。

**版本约定**：包版本与上游应用版本保持一致（当前 `0.4.2`），
compose 镜像固定为 `ghcr.io/neon9809/cf-dns-select:0.4.2`，不使用 latest——
保证同一个 .fpk 在任何时间安装出的内容完全一致，可复现、可回滚。

应用代码不变、只是安装包需要重发时，用修订后缀另发一版（如 `0.4.0-1`），不改动应用版本号：
`0.4.0` 的安装包在打包时更新说明被截断（manifest 的值里写了 `#`，官方 fnpack 把它当成注释），
`0.4.0-1` 是同一份代码重新打包的版本。

## 访问模型（0.4.2 起：纯 socket，单容器）

本包**只通过飞牛统一网关提供访问入口**，不映射、也不监听任何 TCP/UDP 端口：

```
浏览器 ──飞牛桌面「CF DNS 优选」──▶ 飞牛统一网关（校验飞牛登录态；入口仅管理员可见）
                                        │  /app/cf-dns-select/…（保留前缀）
                                        ▼
                       宿主机 ${TRIM_APPDEST}/app.sock（权限 0666）
                                        │
        ┌───────────────────────────────┴────────────────────────────────┐
        │ 容器 cf-dns-select（应用本体，应用包用户身份）                     │
        │ 应用直接监听 Unix socket，按访问前缀处理请求（镜像内置，无入口程序）  │
        └────────────────────────────────────────────────────────────────┘
```

做法与官方文档「Docker 应用接入统一网关」一致：把应用安装目录 `${TRIM_APPDEST}` 挂载进容器，
容器里的服务在该目录下创建 socket；宿主机网关连接的就是应用目录下的这个文件。

- **宿主机上没有任何对外监听端口**：没有 `ports` 映射，应用本体也不监听任何端口（包括本机回环），
  局域网与本机进程都无法经网络连到 Dashboard；
- **不创建任何 Docker 网络**：容器使用 host 网络，compose 不定义 `networks`；
- **入口仅管理员可见**：`app/ui/config` 使用 `allUsers: false` + `control.accessPerm: readonly`
  （官方文档的「限制仅管理员可见」写法）；
- 应用自身的登录密码照常生效（独立密码，与飞牛账号无关）。应用包带一个**初始登录密码**，
  写在 manifest 应用简介里，可在应用中心「应用设置」中修改。

采用 host 网络的原因：测速优选需要对 Cloudflare 全部 IP 段做 TCPing / HTTPing / 下载测速，
IPv6 测速要求容器持有真实的宿主 IPv6 路由。应用不监听任何端口，所以 host 网络不会对外暴露任何服务。

### 应用本体如何处理访问前缀

统一网关转发时保留 `/app/cf-dns-select` 前缀，而页面与接口用的都是根路径。应用镜像内置了这层处理
（仓库 `web/basepath` 包），由环境变量 `DSA_BASE_PATH` 开启；通用 Docker 部署不设这个变量，行为不变：

- 进来的请求去掉前缀后再交给应用；
- 返回的 HTML / JS 里根路径地址（`/assets/…`、`/api/…`）改回带前缀的绝对地址，跳转的 `Location` 同理；
- 应用的会话 Cookie 作用域收窄到 `/app/cf-dns-select`：统一网关下所有应用与飞牛系统界面同源，
  `Path=/` 的 Cookie 会随同一主机上的每个请求发出去（其他应用的后端也能收到本应用的登录令牌）；
- 网关附加的用户信息头（`X-Trim-Userid` 等）应用不使用。

监听方式由 `DSA_LISTEN=unix:/app/target/app.sock` 指定（宿主机路径即 `${TRIM_APPDEST}/app.sock`，
对应入口的 `gatewaySocket: app.sock`）。socket 权限为 0666：连接它的是宿主机上以别的用户身份运行的网关；
能连上 socket 的只有本机进程，接口本身仍需登录。Unix socket 监听没有来源地址，应用不再要求
`DSA_ALLOWED_CIDRS`。

### 容器为什么以应用包用户的身份运行

官方文档的应用运行模型是「应用以专用应用包用户运行」，数据保存在应用目录内；原生应用如此，
Docker 应用的等价做法是 `user: "${PUID:-1000}:${PGID:-1000}"`——`PUID` / `PGID` 由生命周期脚本按飞牛给出的
`TRIM_UID` / `TRIM_GID` 写入随包 `.env`。应用目录归应用包用户所有，容器才能在其中创建 `app.sock`；
数据目录同样归它所有。

## 目录结构

```
cf-dns-select-fpk/
├── manifest                        # 应用元数据（appname/version=0.4.2/platform=all/os_min_version=1.2.1200）
├── SUBMISSION.md                   # 提交审核说明（访问模型 / host 网络论证 / 暴露面 / 权限模型）
├── ICON.PNG / ICON_256.PNG         # 包图标 64/256
├── app/
│   ├── docker/
│   │   ├── docker-compose.yaml     # 单个 service，镜像 ghcr.io/neon9809/cf-dns-select:0.4.2
│   │   ├── .env                    # PUID / PGID 默认值（随包携带）
│   │   └── env/app.env             # 运行参数默认值（TZ 与初始登录密码，随包携带，安装后必然存在）
│   └── ui/
│       ├── config                  # 统一网关入口（gatewayPrefix / gatewaySocket，仅管理员可见）
│       └── images/icon_{64,256}.png
├── cmd/                            # 沙箱生命周期脚本（以应用包用户身份运行）
│   ├── main                        # start/stop/status（补齐主副本 + 同步 + 数据目录自检 + 纠正不一致的容器）
│   ├── install_init / upgrade_init # 尽早由应用包用户创建数据目录
│   ├── install_callback            # 声明门禁 + 生成主副本 + 同步 + 数据目录自检 + 重建
│   ├── config_callback             # 「应用设置」提交后更新主副本并重建容器
│   ├── upgrade_callback            # 升级后从主副本恢复参数文件（含 0.3.x / 0.4.x / v1.0.x 迁移）
│   └── 其余 uninstall/config 存根
├── config/
│   ├── privilege                   # run-as=package + join-groups=[docker]（重建容器所需）
│   └── resource                    # docker-project 声明（由应用中心托管 compose 生命周期）
└── wizard/
    ├── install                     # 使用声明 → 密码/时区（密码可留空，即初始密码）
    └── config                      # 「应用设置」里可再次修改密码与时区
```

## 关键设计

- **镜像固定版本**：compose 引用 `ghcr.io/neon9809/cf-dns-select:0.4.2`。
  升级 = 发布新 .fpk（新 tag 新镜像），不追上游 floating tag。
- **桌面入口**：`app/ui/config` 声明 `gatewayPrefix: /app/cf-dns-select`、`gatewaySocket: app.sock`，
  `protocol` 与 `port` 被网关忽略。manifest 不声明 `service_port`，并设 `checkport=false`
  （没有可探测的对外端口）。
- **os_min_version = 1.2.1200**：应用只通过统一网关提供入口，系统必须支持统一网关
  （与 neon-mpassistant 的取值一致）。
- **参数文件随包携带**：`app/docker/.env` 与 `env/app.env` 打进包内，compose 用官方文档明确支持的
  `${TRIM_APPDEST}/docker/...` 绝对路径引用。应用文件一落地这两个文件就存在——无论应用中心在哪个阶段
  拉起 docker-project，都不会出现 `env file ... not found` 导致的安装失败。
- **向导值 → 主副本 → 同步**：
  - 运行参数主副本 `${TRIM_PKGETC}/app.env` 只有时区与密码两行，升级保留、600 权限；
    密码行始终存在，没有设置过密码时就是初始密码；
  - `install_callback` 用向导值生成主副本后同步到 target 内的引用路径；
  - `upgrade_callback` 在包覆盖 target 后从主副本恢复，并整理旧版本的主副本格式（见下）；
  - `cmd/main start` 每次启动前做一次自愈同步，检查数据目录，并纠正与当前配置不一致的容器；
  - `config_callback` 处理「应用设置」提交：更新主副本、同步并重建容器
    （密码或时区留空表示保持不变；新密码无法保存时整次设置不落盘）。
- **监听方式不在向导里配置**：由 docker-compose.yaml 的 `environment` 固定
  （`DSA_LISTEN`、`DSA_BASE_PATH`、`DSA_LOGIN_HINT`）。`environment` 的优先级高于 `env_file`，
  旧版本主副本里残留的 `DSA_LISTEN` / `DSA_ALLOWED_CIDRS` 不会生效。
- **向导字段**：
  - `wizard_agreement` → 使用声明确认（radio 必选；不同意时安装中止并展示原因）；
  - `wizard_password` → `DSA_PASSWORD`（留空则使用初始密码）；
  - `wizard_tz` → `TZ`。
- **初始登录密码**：应用包带一个固定的初始密码，三处必须一致——随包 `env/app.env` 的默认值、
  四个生命周期脚本里的 `INITIAL_PASSWORD`、manifest 应用简介（用户从这里获知）。登录框下方的提示文字
  由 `DSA_LOGIN_HINT` 注入到页面。入口因此限制为仅管理员可见；应用简介提醒用户可在「应用设置」中修改。
  通用 Docker 部署不设初始密码（沿用「未设置则生成随机密码并打印到日志」）。
- **登录密码的写法**：`DSA_PASSWORD` 写进 `env/app.env` 时一律用字面量——不含单引号用 `'…'`，
  含单引号用 `"…"`。Compose 解析 `env_file` 时，不带引号的值会去掉首尾空白与成对引号、
  截掉 ` #` 起的注释、展开 `$` 变量，密码里带这些字符就会「设置了却登录不上」（0.3.x 的隐患）。
  无法安全表示的密码（含换行、以反斜杠结尾、同时含单引号与 `" \ $`）在向导提交时直接拒绝并说明原因。
- **生命周期脚本的公共块**：`main`、`install_callback`、`upgrade_callback`、`config_callback`
  各自独立执行、不能 source 公共库，所以每个脚本都带一份相同的公共块（变量、密码写法、主副本读写、
  同步、数据目录自检、旧容器清理）。改其中一处必须四处同步；CI 会核对四个脚本里的公共块逐字一致。
  另外注意：变量后面紧跟中文或全角标点时写成 `${var}`——旧版 bash 在 UTF-8 环境下会把变量名边界
  切进多字节字符，输出乱码（`fpksb check` 会检查）。
- **数据目录**：`${TRIM_PKGVAR}/data:/app/data`，`config.json` 与 `colo_ip_db.json`
  均存于应用沙箱内。容器以应用包用户的身份运行，数据目录必须归它读写：
  - `install_init` / `upgrade_init` 尽早由应用包用户创建这个目录（挂载一个不存在的目录时，
    Docker 会把它建成 root 所有）；
  - 每次安装、升级、改设置、启动前检查应用包用户对目录及其中的文件可读写；不满足时
    （0.4.0 及更早的容器以镜像内置的 uid 1000 运行，留下的数据不属于应用包用户）用应用镜像起一个
    一次性容器修正属主（root 身份、`--network none`、只执行 chown、完成即销毁）；
  - 修正不了时不留下半可用状态：安装与启动如实失败，并在应用中心日志里写明原因和手动修正命令。
- **最小权限**：生命周期脚本以应用包用户运行，仅加入 docker 组；容器内不是 root（应用包用户身份）。
  未声明 data-share / usr-local-linker。
- **platform=all**：官方镜像为 amd64/arm64 双架构。

## 从旧版本升级

无需卸载，直接安装新包。`upgrade_callback` 会把旧版本的主副本整理成当前格式：

| 旧版本 | 处理方式 |
| --- | --- |
| 0.4.0 / 0.4.0-1 | 删除内部端口主副本 `deploy.conf` 与 `.env` 里的端口；清理统一网关入口容器 `cf-dns-select-gateway`；没有密码行（当时未设密码、每次启动随机生成）的补上初始密码 |
| 0.3.x | `deploy.conf`（`NET_MODE`、`BIND_PORT`）整体删除；`app.env` 只保留 `TZ` 与 `DSA_PASSWORD`（`DSA_LISTEN`、`DSA_ALLOWED_CIDRS` 不再下发）；旧的不加引号密码换算成应用当时实际收到的值并转成字面量写法，升级后原密码继续可用 |
| v1.0.x | 运行参数从 `${TRIM_PKGVAR}/env/app.env` 迁移到 `${TRIM_PKGETC}/app.env` |

0.3.x「端口映射模式」的应用容器建在 `cf-dns-select-bridge` 服务下，新编排里已经没有这个服务。
Compose 会把它当作孤儿原样保留，而新服务要用的容器名同样是 `cf-dns-select`，不清理就会因重名创建失败。
因此 `upgrade_callback` 会删除不属于当前服务的同名旧容器，脚本里的 `docker compose up` 也一律带
`--remove-orphans`；属于当前服务的旧容器由应用中心按新编排重建，不需要额外处理。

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
fpksb check cf-dns-select-fpk --strict   # 沙箱配置一致性校验（有警告即失败）
cd cf-dns-select-fpk && fnpack build --nosign   # 本地调试包（应用中心「手动安装」或 appcenter-cli install-fpk）
# 上架用的包必须用官方工具签名（只能用飞牛 App Center CA 签发的开发者证书）：
cd cf-dns-select-fpk && fnpack build --key ./developer.key --cert ./developer.crt
# 本地导入过开发者证书（fnpack cert import）时直接 fnpack build
```

本地调试包引用的镜像必须已经发布到 GHCR，否则设备上拉不到镜像：
改了应用代码后的调试包，要先让 CI 构建出新镜像（打 `v*` 标签）再打包。

## 自动构建（GitHub Actions）

`.github/workflows/docker-publish.yml` 在推送 `v*` 标签时自动完成：

1. **镜像**：校验标签与 manifest 版本一致 → 构建前端 → 多架构（amd64/arm64）镜像推送 GHCR
   （`:版本号`、`:v版本号`；标签不带 `-` 后缀时还会更新 `:latest`）。通用 Docker 部署与飞牛包共用这一个镜像；
2. **应用包**：`fpksb check --strict`（有警告即失败，审核口径按硬约束处理）→ 校验镜像已发布、
   为 amd64/arm64 双架构、内置版本与标签一致，并**实际以 socket 方式跑起来**（容器就绪、socket 权限 0666、
   没有 TCP 监听）→ 三方版本一致性 → 下载官方 fnpack（钉死版本与 sha256）→ 冒烟测试 →
   用仓库 Secret 里的开发者证书签名打包 → 校验包结构、审核口径（无端口映射、不定义 Docker 网络、
   应用直接监听应用目录下的 socket、入口仅管理员可见、初始密码三处一致、四个脚本公共块一致、
   向导没有端口字段）与签名 → 生成 `SHA256SUMS.txt` → 附着到同名 Release。

发版时保证 manifest.version、compose 镜像标签、git 标签三者一致（如 `0.4.2` / `:0.4.2` / `v0.4.2`）：

```bash
git tag v0.4.2 && git push origin v0.4.2
```

三者不一致时 CI 直接失败，防止版本漂移。Secret 名称：`FPK_SIGNING_KEY`（私钥）、
`FPK_SIGNING_CERT`（证书）；标签触发时缺少任一项，CI 拒绝产出 Release 附件。

## 安装到飞牛 fnOS

1. 应用中心 → 手动安装 → 选择 `cf-dns-select.fpk`（本地测试用），
   或下载 Release 附件后在设备上执行 `appcenter-cli install-fpk cf-dns-select.fpk`；
2. 阅读并在「使用声明」步骤选择同意，选择时区；登录密码可留空（即使用初始密码）；
3. 从桌面打开「CF DNS 优选」，用初始密码登录 Dashboard（见应用简介），建议随后在「应用设置」中修改。

排查问题时：

```bash
docker ps --filter name=cf-dns-select                       # 应只有应用本体一个容器
docker logs cf-dns-select                                   # 启动横幅里有监听的 socket、运行身份、数据目录是否可写
ls -l /var/apps/cf-dns-select/target/app.sock               # 网关 socket 应已创建，权限 666
ss -lntp | grep cf-dns                                      # 应为空：应用不监听任何端口
curl --unix-socket /var/apps/cf-dns-select/target/app.sock \
     http://gateway/app/cf-dns-select/api/health            # 应返回 {"status":"ok",...}
```

应用中心显示启动失败时，打开应用中心里的日志：生命周期脚本会把原因和修正命令写在那里
（常见的是数据目录属于其他用户；此时按日志里的 `chown` 命令处理后重新启动即可）。
