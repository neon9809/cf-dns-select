# cf-dns-select

> ⚡ Cloudflare 最优节点自动优选 + 多实例 DNS 重写（AdGuard Home / Technitium / dnsmasq / SmartDNS / MosDNS）
>
> 定时测速找出当前最快的 Cloudflare IP，校验它能为你的域名提供服务后，自动同步写入局域网内**多个 DNS 实例**的重写规则，
> 让全屋设备无需任何配置即可享受最优的 Cloudflare 加速线路。

## 这是什么

国外大量网站（OpenAI、openrouter.ai、Workers 应用等）托管在 Cloudflare CDN 上，
但默认分配的节点对部分网络环境并不友好。本项目：

1. **测速**：复用久经考验的 [XIU2/CloudflareSpeedTest](https://github.com/XIU2/CloudflareSpeedTest) 测速内核
   （TCPing / HTTPing / 下载测速），从 Cloudflare 全部 IP 段中找出当前最快的节点；
2. **校验**：写入前逐个校验候选 IP 能否为你的域名提供服务——部分边缘 IP 只分配给企业套餐，
   免费套餐的域名解析过去会触发 `Error 1034`，测速快但不能用的节点在这里被剔除；
3. **写入**：把最优的 1~5 个 IP 写入各 DNS 实例的重写规则（多个 IP 由 DNS 轮询返回，单个 IP 失效不影响访问），
   支持通配符域名（如 `*.example.com`）和任意自定义域名列表；
4. **守护**：内置可达性守护协程，每分钟探测当前生效 IP；不可达时自动轮换上次测速通过校验的备选，
   全部失效则触发重新测速（指数退避）；
5. **同步**：一次结果同时写入你的**全部 DNS 实例**（主备互备），单实例故障不影响其他实例。

与原项目的关系：本项目以 CloudflareSpeedTest 的 `task`/`utils` 包作为测速内核库，
在其之上构建了全新的守护进程形态产品（Web Dashboard、多实例同步、安全门禁、容器化部署），
并非其 CLI 工具的分支替代。

## 功能一览

- 🔄 **自动调度**：按设定间隔（默认 60 分钟）自动测速；支持「启动时立即测一次」与手动触发
- 💓 **可达性守护**：每分钟探测当前生效 IP；不可达时自动轮换通过校验的备选 IP，
  全部失效则重新测速并按指数退避（1→2→4→…→60 分钟）重试
- ✅ **域名校验**：写入前直连候选 IP、以你的域名为 SNI 请求 `/cdn-cgi/trace`，只有能正常应答的 IP 才会写入；
  被剔除的 IP 及原因在测速任务详情里可见
- 🎯 **最优节点写入**：测速结果按排名规则取最优，每个域名可写入 1~5 个 IP（默认 1）；
  「包含子域」的域名同时写裸域名与 `*.` 两条记录
- ⚙️ **IP 版本可选**：双栈（IPv4 + IPv6 合并排名）/ 仅 IPv4 / 仅 IPv6
- ⚛️ **整表接管**：同步时先清空实例现有重写表，再整表重发，旧 IP / 重复 / 停用记录不会残留
  （Technitium 只增删本工具管理的域名的记录；文件型实例只改写自己的受管规则文件）
- ➕ **实例自定义重写**：每个实例可维护自己独有的非 Cloudflare 重写规则
  （「查看重写」弹窗内编辑），随整表一并下发
- 🏠 **多实例互备**：所有 DNS 实例同步写入，连通性并发探测；支持 AdGuard Home、Technitium、
  dnsmasq、SmartDNS、MosDNS，文件型实例之间互不影响
- 🗂️ **文件型实例保护**：规则文件已有内容且不是本工具生成时，需确认后才接管；覆盖前自动保留
  `.cf-dns-select.bak` 备份，文件里原有的地址规则可一键导入为该实例的自定义重写
- 🌐 **灵活域名**：主重写域名（支持通配符）+ 任意数量的附加域名（如 `openrouter.ai`）；
  添加前自动检测域名是否由 Cloudflare 服务，检测不通过也可以强制添加
- 🔐 **安全内建**：
  - 来源 CIDR 白名单门禁——未显式配置允许网段时**拒绝启动**
  - Dashboard 登录鉴权（会话 Token、恒定时间比较、防爆破延迟）
  - 未配置密码时自动生成随机密码并打印到启动日志
  - API 回显凭据脱敏；前端全量转义防 XSS
- 🖥️ **中文 Dashboard**：状态总览、实例管理、结果排行、写入记录、参数配置
- 🐳 **容器化**：多阶段构建、非 root 运行、healthcheck、配置持久化

## 测速、校验与写入规则

### IP 版本

「测速」页可选择参与测速的 IP 版本：

| 模式 | 行为 |
|---|---|
| 双栈（默认） | IPv4 与 IPv6 节点一起测速，结果合并后统一排名，按速度择优 |
| 仅 IPv4 | 只测速、只写入 IPv4 地址 |
| 仅 IPv6 | 只测速、只写入 IPv6 地址；运行本服务的机器和局域网设备必须都已启用 IPv6 |

每轮测速顺序：IPv4 延迟 → IPv4 下载 → IPv6 延迟 → IPv6 下载（只执行所选模式涉及的阶段）。

### 排名规则

IPv4 与 IPv6 结果合并后统一排名：

| 下载测速 | 排名优先级（从高到低） |
|---|---|
| 启用（默认） | 下载速度 ↓ → 丢包率 ↓ → 平均延迟 ↓ |
| 禁用 | 丢包率 ↓ → 平均延迟 ↓ |

- 启用下载测速时以速度优先，速度相同才比丢包、延迟（例如 48 MB/s/67ms 的 IPv4 会排在 46 MB/s/61ms 的 IPv6 之前）
- 禁用下载测速（`disable_download`）时完全按丢包率与平均延迟排名

### 域名校验

测速用的是通用测速地址，能跑满带宽的节点并不一定为你的域名提供服务：Cloudflare 的部分边缘 IP
只分配给企业套餐（Edge IP Restricted），免费套餐的域名解析过去会得到 `Error 1034`。
因此写入前会对排名靠前的候选 IP 逐个校验——直连该 IP、以你的域名为 SNI 请求 `/cdn-cgi/trace`，
只有返回 200 的 IP 才会写入。

- 先校验排名前 10 的候选；它们全部不可用时自动向后扩大范围（最多 100 个）
- 域名级别的错误（1010 / 1015 / 1020，由域名自身的访问策略导致，换 IP 也一样）不算 IP 不可用
- 连接失败或超时得不出结论：某个域名的所有探测都没有结论时，本轮不据此剔除任何结果，
  并在状态页提示「无法校验」
- 被剔除的 IP 在测速任务详情里标为「不可用」并注明原因；守护协程轮换备选时同样跳过它们

### 写入数量

「每个域名写入的 IP 数量」可设为 1~5（默认 1），写入的是排名最靠前且通过校验的几个 IP，
由 DNS 轮询返回，单个 IP 失效不影响访问。各类实例的写法：

| 实例类型 | 两个 IP 的写法示例 |
|---|---|
| AdGuard Home | 同一域名两条 DNS 重写 |
| Technitium DNS | 同一域名两条 A 记录 |
| SmartDNS | `address /example.com/104.16.1.1,172.64.2.2`（一条规则，逗号分隔） |
| dnsmasq / MosDNS | 每个 IP 一行 |

## 快速开始

```bash
git clone https://github.com/neon9809/cf-dns-select.git
cd cf-dns-select

# 1. 编辑 docker-compose.yml：把 DSA_ALLOWED_CIDRS 改成你局域网的实际网段
# 2. 准备可写的数据目录（容器内用户 uid=1000）
mkdir -p data && sudo chown -R 1000:1000 data

docker compose up -d

# 若未设置 DSA_PASSWORD，查看随机生成的登录密码：
docker logs cf-dns-select | grep -A 3 "随机"
```

打开 `http://<宿主机IP>:8080/` 登录后：

1. 在「实例」页选择 DNS 类型（如 AdGuard Home / SmartDNS），填写连接信息或规则文件路径，
   点「测试连接」通过后添加；可以添加多个实例
2. 配置主重写域名（支持通配符），并按需添加其他域名——已有测速结果时，添加域名会立即写入各实例
3. 保存配置 → 点击「立即测速」

## 环境变量 / 参数

| 项 | 默认 | 说明 |
|---|---|---|
| `-listen` | `0.0.0.0:8080` | Dashboard 监听地址：TCP 地址，或 `unix:<socket 路径>`（只监听 Unix socket，交给本机的反向代理 / 网关转发） |
| `-config` | `./config.json` | 配置文件路径 |
| `-once` | 关 | 只测速一次并写入后退出（适合 cron） |
| `-healthcheck` | 关 | 按监听地址探测 Dashboard 是否就绪后退出，未就绪时以非 0 状态退出（容器健康检查用） |
| `DSA_ALLOWED_CIDRS` | TCP 监听时**必须配置** | 允许访问 Dashboard 的来源网段，逗号分隔；TCP 监听未配置时进程拒绝启动。Unix socket 监听没有来源地址，不适用（设置了也会被忽略） |
| `DSA_PASSWORD` | 随机生成 | Dashboard 登录密码；未设置时每次启动生成新随机密码并打印到日志 |
| `DSA_CONFIG` | — | 同 `-config` |
| `DSA_LISTEN` | — | 同 `-listen`（命令行显式传参时优先）。`unix:<路径>`（或 `unix://<路径>`）时只监听 socket，权限 0666，供本机别的用户身份运行的代理连接 |
| `DSA_BASE_PATH` | 无 | 应用部署在某个访问前缀下、且转发时保留前缀时填写（如 `/app/cf-dns-select`）：请求去掉前缀再处理，页面 / 脚本 / 跳转里的地址改回带前缀，会话 Cookie 作用域收窄到该前缀 |
| `DSA_LOGIN_HINT` | 无 | 自定义登录框下方的提示文字（如写明平台约定的初始密码）；不设置时提示到容器日志里找密码 |
| `DSA_COLO_IP_DB` | 跟随 IP 段文件目录 | IP→地区 学习库路径；Docker 部署建议设为 `/app/data/colo_ip_db.json` 以随数据卷持久化 |
| `DSA_SECURE_COOKIES` | 关 | 置 `1` 后会话 cookie 携带 `Secure` 标志；**置于 HTTPS 反向代理之后时必须开启**，否则 cookie 明文传输 |

## 支持的 DNS 实例类型

实例管理支持多种 DNS 产品，添加实例时选择对应类型即可：

| 类型 | 接入方式 | 生效方式 | 说明 |
|---|---|---|---|
| **AdGuard Home**（默认） | HTTP API（地址 + 用户名/密码） | 动态生效 | 同步时接管整张重写表：清空后整表重发 |
| **Technitium DNS** | HTTP API（地址 + API Token） | 动态生效，无需重启 | 为每个托管域名建一个「条件转发到本服务器」的 zone 并写入 A/AAAA 记录，域名下的其他名字照常解析（见下文） |
| **dnsmasq** | 受管 hosts 文件 | `hostsdir` 自动热读入，无需重启 | 写独立 hosts 文件并挂载进本容器 |
| **SmartDNS** | 受管 `conf-file` 规则文件 | 建议配置加载命令（如 `systemctl restart smartdns`） | 每域名一条 `address /domain/ip`，多个 IP 逗号分隔 |
| **MosDNS** | 受管 `hosts` 插件规则文件 | 需重启服务（官方无热重载） | 「域名 IP」格式的外部规则文件 |

### 文件型实例（dnsmasq / SmartDNS / MosDNS）配置要点

1. **受管文件路径必须是本工具容器的绝对路径**——请把目标目录挂载进容器：
   ```yaml
   volumes:
     - ./data:/app/data
     - /etc/dnsmasq.d:/etc/dnsmasq.d   # 例：dnsmasq 受管文件所在目录
   ```
   只挂载单个文件也可以：这种挂载点无法原子替换，本工具会退回到原地写入。
2. dnsmasq 侧把该文件纳入 hosts 来源（`addn-hosts=` 或以 `hostsdir` 方式运行），即可自动热读入；
3. SmartDNS 在主配置加 `conf-file=/path/to/rules.conf`；MosDNS 在 `hosts` 插件的 `files` 中引用该文件；
4. 受管文件由本工具全权生成（带自动生成头注释），**请勿手工编辑**；你自己的其他规则放在别的文件里不受影响；
5. **规则文件已有内容**（比如误指到了 SmartDNS 主配置）且不是本工具生成时，添加实例会提示确认接管：
   - 文件里的地址规则可选择「保留到自定义重写」（之后作为该实例的自定义规则一并下发）或直接覆盖；
   - 无论选哪种，首次覆盖前都会在原位置保留一份 `<文件名>.cf-dns-select.bak` 备份；备份和新的规则文件沿用原文件的权限位。

### Technitium 配置要点

Technitium 没有专门的「DNS 重写」接口。本工具按官方文档 `zones/create` 里说明的方式覆盖解析结果：

1. **每个托管域名对应一个 zone**：域名在服务器上已有同名的 zone（或上级域名的 zone，比如你自己的 `lan`）时，直接在该 zone 里加记录；
   否则新建一个与域名同名的 **Conditional Forwarder** zone，forwarder 指定为 `this-server`；
2. **只覆盖指定的名字**：zone 顶点（`@`）上的 A/AAAA 记录就是该域名的解析结果，开启「包含子域」时再加一条 `*` 记录；
   zone 里没有记录的其他名字照常由 Technitium 解析，不会像自建 Primary zone 那样把子域一起遮蔽；
3. **只动自己的记录**：本工具写入的记录带注释 `cf-dns-select`，每次同步只增删这些记录。名字上已有你自己建的地址记录时，
   添加实例会提示确认，确认后才会替换；删除域名时记录与本工具建的空 zone 一并清掉；
4. API Token 需要 zone 与记录的读写权限；没有 zone 的删除权限也不影响使用，只是空 zone 会留下来。

> 0.3.4 及更早版本的 Technitium 适配把域名改写成 `openrouter-ai` 这样的名字记在一个固定 zone 里，客户端解析
> `openrouter.ai` 用不上那条记录，实际并不生效。升级后这些记录可以手动删掉。

### SmartDNS / dnsmasq / MosDNS / Technitium 计划支持

以上四类均已实现（见上表）。当前边界与后续计划：

- **Technitium**：已支持按域名建 this-server 条件转发 zone 维护 A/AAAA 记录；用户自己 zone 里的同名记录需确认后替换
- **dnsmasq**：已支持受管 hosts 文件；`--host-record`/`--cname` 主配置项与 DBus 不在接管范围
- **SmartDNS**：已支持 `address` 覆写；`cname`、`domain-set`、`domain-rules` 高级用法暂未覆盖
- **MosDNS**：已支持 `hosts` 插件外部文件；`redirect`/`arbitrary` 插件暂未覆盖
- **远程主机写入**（SSH/SFTP）：暂不支持；文件型要求规则文件可被本容器直接读写（挂载卷）

## 安全模型说明

- **CIDR 白名单只保护 API 接口**：静态页面与 `/api/health`（仅返回存活状态）对白名单外来源开放。这是有意设计——健康检查供容器/负载均衡探测使用；静态页不含任何数据（数据全部经鉴权 API 加载）。若需完全封锁，请在防火墙层面限制端口。
- **不支持 `X-Forwarded-For`**：来源 IP 判定始终基于 TCP 对端地址（`RemoteAddr`），不信任任何请求头，避免伪造头绕过白名单。
- socket 监听时应用不读取代理附加的用户信息头（`X-Trim-*`、`X-Real-IP` 等）：这些头可被直连 socket 的本机进程伪造，鉴权只认应用自己的会话。
- 显式设置的 `DSA_PASSWORD` 长度不足 8 位时启动会打印警告（不拒绝启动）。
- **Unix socket 监听（`DSA_LISTEN=unix:<路径>`）**：应用不监听任何端口，网络上连不到它；socket 权限为 0666，
  能连上的只有本机进程，接口仍需登录。适合交给本机的反向代理或系统网关（如飞牛统一网关）转发。
- **端口映射模式只在 IPv4 上发布端口**：`docker-compose.yml` 的示例写法是 `"0.0.0.0:8080:8080"`。
  不写宿主机地址时 Docker 会同时监听 IPv6，宿主机有公网 IPv6 地址时端口可能直接暴露到公网。

## 飞牛 fnOS 应用包

飞牛应用商店里的「CF DNS 优选」用的是同一份镜像，只是外面套了一层 `.fpk` 应用包
（源码在 `cf-dns-select-fpk/`）。与通用 Docker 部署的区别只在访问入口：

- **不映射、也不监听任何端口**：应用本体直接监听应用目录下的 Unix socket，从飞牛桌面打开，
  经系统统一网关访问（访问前由飞牛校验登录状态，入口仅管理员可见）。
- **访问前缀**：网关转发时保留 `/app/cf-dns-select` 前缀，应用按 `DSA_BASE_PATH` 处理
  （去掉前缀、页面与跳转里的地址改回带前缀、会话 Cookie 作用域收窄），见 `web/basepath/`。
  这是镜像内置的通用能力，通用部署不设这个变量即可。
- 应用包带一个固定的初始登录密码（见应用简介，可在「应用设置」中修改）；通用 Docker 部署不设初始密码。
- 安装向导里确认使用声明、选择时区（密码可留空）；升级时密码与时区自动保留。

构建、升级迁移与审核说明见 [cf-dns-select-fpk/README.md](cf-dns-select-fpk/README.md)。
Release 里同时提供已签名的 `.fpk` 安装包与 `SHA256SUMS.txt`。

## 反向代理部署

支持置于 Nginx / Caddy / Traefik 等反代之后，但需注意以下事项：

1. **CIDR 白名单填代理的网段**：由于不信任 XFF 头，Dashboard 看到的来源 IP 是代理的地址。例如 Nginx 与本服务同机部署时填 `127.0.0.1/32`。
2. **必须设置 `DSA_SECURE_COOKIES=1`**：确保会话 cookie 仅经 HTTPS 传输。
3. **登录限流按代理 IP 共享**：所有经同一代理访问的用户被视为同一来源 IP，一人多次输错密码触发锁定会影响所有人。建议仅在可信网络环境（如家庭内网 + 反代到公网）下这样部署。
4. **不要在不可信网络直接暴露端口**：本服务设计为内网工具，公网直连风险自担。

```nginx
# Nginx 示例
server {
    listen 443 ssl;
    server_name dns.example.com;
    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        # 注意：不要依赖 X-Forwarded-For 做访问控制，本服务不读取该头
    }
}
```

也可以让应用只监听 Unix socket、由同机的反代转发（应用不占用任何端口，不需要来源白名单）：

```yaml
environment:
  DSA_LISTEN: unix:/app/data/app.sock   # 权限 0666，Nginx 的工作进程即可连接
  DSA_BASE_PATH: /dns                   # 仅当反代保留路径前缀时才需要（见下）
```

```nginx
location /dns/ {
    proxy_pass http://unix:/path/to/app.sock;   # 保留 /dns 前缀转发；应用按 DSA_BASE_PATH 去掉前缀
}
```

**部署在子路径下**：反代保留路径前缀转发时（如 `/dns/` → 应用收到 `/dns/api/…`），设置
`DSA_BASE_PATH=/dns`，应用会去掉前缀再处理，并把页面、脚本和跳转里的地址改回带前缀；
会话 Cookie 的作用域也收窄到该前缀（同源下与其他应用互不干扰）。反代自己去掉前缀时则不需要设置。

## HTTP API

除 `/api/login`、`/api/health` 与静态页面外，全部接口需要登录（Bearer Token 或 HttpOnly Cookie），
且来源 IP 必须在白名单网段内：

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/health` | 健康检查（公开） |
| POST | `/api/login` | 登录，返回 Token |
| GET | `/api/status` | 运行状态 + 最近测速结果 + 写入记录 |
| GET/POST | `/api/config` | 读取（凭据脱敏）/ 更新配置；更新时只应用请求里出现的字段，并回传这些字段实际生效的值（`applied`） |
| POST | `/api/run` | 触发一次测速+写入全部实例 |
| GET/POST/DELETE | `/api/domains[/{name}]` | 管理额外域名列表 |
| GET | `/api/domains/list` | 域名列表（含元数据与所属实例） |
| POST | `/api/domains/test` | 检测域名是否由 Cloudflare 服务 |
| PUT | `/api/domains/wildcard` | 切换域名的「包含子域」 |
| GET/POST | `/api/instances` | 列出 / 添加 DNS 实例；目标已有重写内容时返回 409 及现有规则，由调用方选择接管方式（`adopt=import/discard`）后重新提交；`importable=false` 表示只能覆盖（如 Technitium 上托管名字自己的记录） |
| DELETE | `/api/instances/{id}` | 删除实例（`?id=` 指定；兼容旧版的 `?url=`） |
| POST | `/api/test-instance` | 测试单个实例连接（不保存） |
| GET | `/api/rewrites?id=` | 列出指定实例当前的重写规则 |
| GET/POST/DELETE | `/api/manual-rewrites[/{domain}]?id=` | 实例的自定义重写规则 |
| POST/GET | `/api/instances/sync?id=` | 实例同步（异步）：POST 启动后台任务返回 202；GET 轮询任务状态与结果 |

## 项目结构

```
main.go        守护进程入口（安全门禁、优雅退出）
config/        配置模型与持久化（原子写入、脱敏、更新语义）
adguard/       AdGuard Home 客户端（多实例、重试、原子更新）
dns/           其余 DNS 实例适配（Technitium；dnsmasq / SmartDNS / MosDNS 的规则文件写入）
speedtest/     测速内核封装（包级互斥，非并发安全契约显式化）
web/           Dashboard API + 内嵌前端（go:embed static）
web/basepath/  访问前缀处理：反向代理 / 系统网关保留前缀转发时，去掉前缀并改写页面地址与 Cookie 作用域
web/ui/        React 前端源码（Vite，构建产物输出到 web/static）
task/ utils/   CloudflareSpeedTest 测速内核（上游代码，含少量健壮性修复）
cf-dns-select-fpk/  飞牛 fnOS 应用包（compose、安装向导、生命周期脚本）
fpk-sandbox/   fpk 校验 / 打包 CLI（fpksb）
Dockerfile     多架构镜像构建（amd64 / arm64）
ip.txt         Cloudflare IPv4 段数据
ipv6.txt       Cloudflare IPv6 段数据
```

## 前端开发

前端为 React（Vite 构建），源码在 `web/ui/`，构建产物输出到 `web/static/` 并随 Go 二进制打包：

```bash
cd web/ui
npm install
npm run dev     # 开发模式：http://localhost:5173，/api 自动代理到 http://127.0.0.1:8080
npm run build   # 构建到 web/static/，随后 go build 即打包最新前端
```

## 数据持久化

全部配置保存在 `/app/data/config.json`。宿主目录属主需与容器用户（uid 1000）匹配：

```bash
sudo chown -R 1000:1000 ./data
```

## 从 cfs-adns 升级

环境变量已更名：`CFS_*` → `DSA_*`（如 `CFS_PASSWORD` → `DSA_PASSWORD`）。
`config.json` 格式兼容，直接复用挂载卷即可。

## 致谢

- [XIU2/CloudflareSpeedTest](https://github.com/XIU2/CloudflareSpeedTest) —— 测速内核
- [AdguardTeam/AdGuardHome](https://github.com/AdguardTeam/AdGuardHome) —— DNS 重写能力

## License

GPL-3.0（继承自上游测速内核）
