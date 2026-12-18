# cf-dns-select 飞牛应用中心提交说明（供审核参考）

## 1. 应用概述

cf-dns-select 定时测速找出当前网络响应最快的 Cloudflare 边缘节点，
自动写入局域网内 DNS 服务实例（AdGuard Home / Technitium / dnsmasq / SmartDNS / MosDNS）
的 DNS 重写规则。内置中文 Web Dashboard 与登录鉴权。
开源地址：<https://github.com/neon9809/cf-dns-select>

## 2. 访问方式：只经统一网关，不映射对外端口（0.4.0 起）

本包只注册统一网关入口 `/app/cf-dns-select`（`gatewaySocket: app.sock`），
**没有任何端口映射**：

- manifest 不声明 `service_port`，`checkport=false`；
- compose 两个 service 都是 `network_mode: host`，都没有 `ports`；
- 宿主机上不存在本应用的对外监听端口，IPv4 与 IPv6 都没有。

编排里有两个容器，使用同一个镜像：

| 容器 | 作用 | 监听 | 运行身份 |
| --- | --- | --- | --- |
| `cf-dns-select` | 应用本体（测速、写入、Dashboard API） | 仅 `127.0.0.1:<内部端口>`（**仅 IPv4 回环地址**） | 镜像自带的非 root 用户（uid 1000） |
| `cf-dns-select-gateway` | 统一网关入口：Unix socket 上的反向代理 | 仅 Unix socket `/app/target/app.sock`（即宿主机应用目录下的 `app.sock`） | 应用包用户（非 root） |

请求路径：飞牛统一网关校验登录态后，把 `/app/cf-dns-select/…` 转发到应用目录下的 `app.sock`；
入口容器去掉前缀后转给应用本体的回环端口。应用本体只接受来自回环地址的请求
（来源白名单固定为 `127.0.0.1/32`），只有同一网络命名空间里的入口容器能访问到它。

应用本体未就绪时，入口返回 503 提示页，不会出现空白页或错误码页。

### 入口容器为什么以包用户身份运行

网关连接的是应用目录下的 socket，容器必须能在该目录创建文件，而应用目录归应用包用户所有。
入口容器的运行身份取飞牛提供的 `TRIM_UID` / `TRIM_GID`。socket 文件权限为 0666，
宿主机上的网关进程才能连接（官方文档要求把应用目录挂进容器、由容器在该目录下创建 socket）。

socket 可被本机其他进程连接，但连上后得到的只是应用的登录页与 API，仍需通过应用自身的密码登录；
飞牛网关附加的用户信息头（`X-Trim-Userid` 等）在入口即被丢弃，不会传给应用，无法借此冒充。

## 3. 为什么需要 host 网络

上游项目的核心功能是测速优选：

- 需要对 Cloudflare 全部 IP 段发起 TCPing / HTTPing / 下载测速；
- IPv6 测速要求容器持有**真实的宿主 IPv6 路由**，桥接 + NAT 下 IPv6 基本不可用，
  这是上游 README 明确建议 host 部署的原因。

host 网络下容器与宿主共用网络栈，因此：

- 应用本体监听的 `127.0.0.1:<内部端口>` 就是宿主机回环上的端口，**局域网访问不到**；
- 两个容器都是 host 网络，compose 不定义 `networks`，**Compose 不会创建任何 Docker 网桥**
  （既不自建网络，也无需接入 `trim-default`）。

## 4. 暴露面

| 方向 | 内容 |
| --- | --- |
| 对外监听端口 | 无（IPv4 / IPv6 均无） |
| 本机回环监听 | 应用本体 `127.0.0.1:<内部端口>`，仅入口容器可达 |
| Unix socket | `${TRIM_APPDEST}/app.sock`，供系统统一网关连接 |
| 出站 | Cloudflare 各 IP 段的 TCP 443 探测与下载测速目标 URL、用户自行配置的内网 DNS 实例 API |

没有数据库、管理后台等其他监听端口。

## 5. 访问控制（为何风险可控）

1. **飞牛登录态校验**：请求到达应用前先由统一网关校验飞牛用户会话，未登录的请求到不了应用。
2. **应用自身登录鉴权**：网关只校验登录状态，不负责业务权限。应用保留自己的密码登录：
   会话 Token（恒定时间比较）、防爆破延迟；密码可由安装向导设置，未设置时每次启动随机生成并打印到日志。
   Cookie 为 `HttpOnly; SameSite=Strict`，作用域收窄到 `/app/cf-dns-select`，
   同一主机上的其他应用收不到本应用的登录令牌。
3. **来源白名单固定为回环地址**：`DSA_ALLOWED_CIDRS=127.0.0.1/32`，由 compose 固定，用户不可改；
   来源判定始终基于 TCP 对端地址，不信任 `X-Forwarded-For`。
4. 未登录可见的仅有静态登录页与 `/api/health`（只返回存活状态，不含任何数据）——
   这是为容器健康检查保留的有意设计；其余接口与敏感操作均需登录。
5. API 回显凭据脱敏，前端全量转义防 XSS；Web 界面不提供任意文件读写。

## 6. 权限模型

- 生命周期脚本以专用包用户上下文运行（`config/privilege`: run-as=package），
  并通过 `join-groups: ["docker"]` 加入 docker 用户组：这是本应用唯一需要的附加权限，
  用于在安装/应用设置/启动时重建自身 docker-project 的容器（改端口需要重建才能生效），
  除此之外无特权操作、无远程执行；
- 两个容器内都不是 root：应用本体为镜像自带的 uid 1000，入口容器为应用包用户；
- 未声明 `data-share`、`usr-local-linker`；数据全部位于应用沙箱目录（etc/var），卸载时随沙箱清理。

## 7. 镜像版本策略

compose 引用固定版本标签 `ghcr.io/neon9809/cf-dns-select:0.4.0-1`
（与 manifest.version 一致，不使用 latest）。理由：

- 同一 .fpk 在任何时间安装得到完全相同的镜像，审核可复现、用户可回滚；
- 上游发布新版本时通过发布新的 .fpk（新包版本 + 新镜像标签）升级，
  CI（GitHub Actions）会强制校验 git 标签、manifest.version、镜像标签三者一致。

镜像是上游项目的通用多架构镜像（amd64/arm64），与通用 Docker 部署使用同一个镜像；
统一网关入口程序随镜像一起构建，只在飞牛应用包的编排里启动。

## 8. 关于 service_port / checkport 的语义

本包只通过统一网关提供访问入口，没有对外服务端口，因此**不声明 service_port**，
并设 `checkport=false`（关闭启动前对名义端口的探测，否则系统会探测一个并不存在的端口而误判）。
运行状态由 `cmd/main status` 按应用本体容器的实际状态上报。

## 9. os_min_version = 1.2.1200 的依据

应用只通过统一网关提供访问入口，系统必须支持统一网关，故最低版本按统一网关的要求声明
（与 neon-mpassistant 应用包的取值一致）。

## 10. 数据持久化与升级

- 运行参数主副本：`${TRIM_PKGETC}/deploy.conf`、`app.env`（600 权限）；
- 业务数据：`${TRIM_PKGVAR}/data`（config.json、colo_ip_db.json）；
- 升级时主副本自动恢复到新包内的引用路径；0.3.x 与 v1.0.x 的旧配置自动迁移
  （端口、时区、登录密码均保留）；
- 「应用设置」修改向导后会重建容器使新配置立即生效。

## 11. 已知限制

- 应用保留独立密码，未与飞牛账号打通单点登录：从桌面打开后仍需输入应用自己的密码；
- 文件型 DNS 实例（dnsmasq/SmartDNS/MosDNS）的规则文件目录需用户自行挂载进容器
  （上游功能边界，见项目 README）；
- IPv6 测速依赖宿主机具备可用的 IPv6 网络。
