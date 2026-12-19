# cf-dns-select 飞牛应用中心提交说明（供审核参考）

## 1. 应用概述

cf-dns-select 定时测速找出当前网络响应最快的 Cloudflare 边缘节点，
自动写入局域网内 DNS 服务实例（AdGuard Home / Technitium / dnsmasq / SmartDNS / MosDNS）
的 DNS 重写规则。内置中文 Web Dashboard 与登录鉴权。
开源地址：<https://github.com/neon9809/cf-dns-select>

## 2. 访问方式：只经统一网关，应用本体直接监听 socket（0.4.2 起）

本包只注册统一网关入口 `/app/cf-dns-select`（`gatewaySocket: app.sock`），**不映射、也不监听任何端口**：

- manifest 不声明 `service_port`，`checkport=false`；
- compose 只有一个 service，`network_mode: host`，没有 `ports`；
- 应用本体只监听一个 Unix socket，不监听 TCP/UDP 端口——宿主机上不存在本应用的对外监听端口，
  IPv4 与 IPv6 都没有，本机回环上也没有。

做法与官方文档「Docker 应用接入统一网关」一致：

| 容器 | 作用 | 监听 | 运行身份 |
| --- | --- | --- | --- |
| `cf-dns-select` | 应用本体（测速、写入、Dashboard） | 仅 Unix socket `/app/target/app.sock`，即挂载进容器的应用目录 `${TRIM_APPDEST}` 下的 `app.sock` | 应用包用户（非 root） |

请求路径：飞牛统一网关校验登录状态后，把 `/app/cf-dns-select/…`（保留前缀）转发到应用目录下的
`app.sock`，应用本体按访问前缀处理请求。前缀处理（去掉前缀、页面地址改回带前缀、Cookie 作用域收窄）
由应用镜像内置，没有额外的入口程序。

入口为**仅管理员可见**（`allUsers: false` + `control.accessPerm: readonly`，官方文档的写法）：
本应用修改的是全屋 DNS 解析，属于管理员工具；应用包带固定的初始登录密码（见应用简介），
也要求入口只对管理员开放。

socket 权限为 0666，宿主机上以别的用户身份运行的网关进程才能连接（官方文档同样要求容器在应用目录下
创建 socket）。socket 可被本机其他进程连接，但连上后得到的是应用的登录页与 API，仍需通过应用自身的
密码登录；应用不读取网关附加的用户信息头（`X-Trim-Userid` 等），无法借此冒充。

## 3. 为什么需要 host 网络

上游项目的核心功能是测速优选：

- 需要对 Cloudflare 全部 IP 段发起 TCPing / HTTPing / 下载测速；
- IPv6 测速要求容器持有**真实的宿主 IPv6 路由**，桥接 + NAT 下 IPv6 基本不可用，
  这是上游 README 明确建议 host 部署的原因。

host 网络下容器与宿主共用网络栈。本应用不监听任何端口，所以共用网络栈不会对外暴露任何服务；
compose 不定义 `networks`，**Compose 不会创建任何 Docker 网桥**（既不自建网络，也无需接入 `trim-default`）。

## 4. 暴露面

| 方向 | 内容 |
| --- | --- |
| 对外监听端口 | 无（IPv4 / IPv6 均无） |
| 本机回环监听 | 无 |
| Unix socket | `${TRIM_APPDEST}/app.sock`（权限 0666），供系统统一网关连接 |
| 出站 | Cloudflare 各 IP 段的 TCP 443 探测与下载测速目标 URL、用户自行配置的内网 DNS 实例 API |

没有数据库、管理后台等其他监听端口。

## 5. 访问控制（为何风险可控）

1. **入口仅管理员可见**：桌面入口只对管理员显示（`allUsers: false` + `control.accessPerm: readonly`），
   普通用户看不到本应用的入口。
2. **飞牛登录态校验**：请求到达应用前先由统一网关校验飞牛用户会话，未登录的请求到不了应用。
3. **应用自身登录鉴权**：网关只校验登录状态，不负责业务权限。应用保留自己的密码登录：
   会话 Token（恒定时间比较）、防爆破延迟。应用包带一个固定的初始登录密码（写在应用简介里），
   可在「应用设置」中随时修改；密码留空提交表示保持不变。
   Cookie 为 `HttpOnly; SameSite=Strict`，作用域收窄到 `/app/cf-dns-select`，
   同一主机上的其他应用收不到本应用的登录令牌。
4. Unix socket 监听没有来源地址，应用不启用来源白名单：能连上 socket 的只有本机进程，
   网络上无法连接到应用（没有监听端口）。
5. 未登录可见的仅有静态登录页与 `/api/health`（只返回存活状态，不含任何数据）——
   这是为容器健康检查保留的有意设计；其余接口与敏感操作均需登录。
6. API 回显凭据脱敏，前端全量转义防 XSS；Web 界面不提供任意文件读写。

## 6. 权限模型

- 生命周期脚本以专用包用户上下文运行（`config/privilege`: run-as=package），
  并通过 `join-groups: ["docker"]` 加入 docker 用户组：这是本应用唯一需要的附加权限，
  用于在安装/应用设置/启动时重建自身 docker-project 的容器，除此之外无特权操作、无远程执行；
- 容器内不是 root：容器以应用包用户的身份运行（`TRIM_UID` / `TRIM_GID`，由生命周期脚本写入
  随包 `.env`），与官方文档「应用以专用应用包用户运行、数据保存在应用目录内」的模型一致；
- 未声明 `data-share`、`usr-local-linker`；数据全部位于应用沙箱目录（etc/var），卸载时随沙箱清理。

关于升级时的数据目录：0.4.0 及更早的容器以镜像内置的 uid 1000 运行，留下的数据目录不属于应用包用户。
升级时若发现应用包用户无权读写数据目录，生命周期脚本会用应用镜像启动一个**一次性容器**修正属主
（root 身份、`--network none`、只执行 `chown`、完成即销毁，只挂载数据目录），随后应用始终以应用包
用户的身份运行。修正不了时不留下半可用状态：安装/启动如实失败，并在应用中心日志里写明原因和
手动修正命令。

## 7. 镜像版本策略

compose 引用固定版本标签 `ghcr.io/neon9809/cf-dns-select:0.4.2`
（与 manifest.version 一致，不使用 latest）。理由：

- 同一 .fpk 在任何时间安装得到完全相同的镜像，审核可复现、用户可回滚；
- 上游发布新版本时通过发布新的 .fpk（新包版本 + 新镜像标签）升级，
  CI（GitHub Actions）会强制校验 git 标签、manifest.version、镜像标签三者一致。

镜像是上游项目的通用多架构镜像（amd64/arm64），与通用 Docker 部署使用同一个镜像。
Unix socket 监听与访问前缀处理是镜像内置的通用能力（由环境变量开启），通用部署不开启。

## 8. 关于 service_port / checkport 的语义

本包只通过统一网关提供访问入口，没有对外服务端口，因此**不声明 service_port**，
并设 `checkport=false`（关闭启动前对名义端口的探测，否则系统会探测一个并不存在的端口而误判）。
运行状态由 `cmd/main status` 按应用本体容器的实际状态上报。

## 9. os_min_version = 1.2.1200 的依据

应用只通过统一网关提供访问入口，系统必须支持统一网关，故最低版本按统一网关的要求声明
（与 neon-mpassistant 应用包的取值一致）。

## 10. 数据持久化与升级

- 运行参数主副本：`${TRIM_PKGETC}/app.env`（时区与登录密码，600 权限）；
- 业务数据：`${TRIM_PKGVAR}/data`（config.json、colo_ip_db.json），由应用包用户创建并持有；
- 升级时主副本自动恢复到新包内的引用路径；0.3.x、0.4.x 与 v1.0.x 的旧配置自动迁移
  （时区、登录密码均保留；0.4.x 的内部端口设置不再需要，随版本移除）；
- 「应用设置」修改密码或时区后会重建容器使新配置立即生效；向导里没有端口等其他设置。

## 11. 已知限制

- 应用保留独立密码，未与飞牛账号打通单点登录：从桌面打开后仍需输入应用自己的密码
  （应用包的初始密码见应用简介，建议安装后在「应用设置」中修改）；
- 文件型 DNS 实例（dnsmasq/SmartDNS/MosDNS）的规则文件目录需用户自行挂载进容器
  （上游功能边界，见项目 README）；
- IPv6 测速依赖宿主机具备可用的 IPv6 网络。
