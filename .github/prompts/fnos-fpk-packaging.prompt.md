---
name: fnos-fpk-packaging
description: 把 Docker 项目打包为飞牛 fnOS 应用（.fpk）的完整工程实践。包含 fpk-sandbox 工具复用、manifest/privilege/resource/compose/cmd/wizard 契约、访问模型选型（统一网关入口 / 端口服务）、向导端口动态生效的完整链路、应用审核的网络口径（只监听 IPv4、不自建 Docker 网桥）、CI 自动发布（镜像 + 签名 fpk + Release）、以及实战踩坑清单（包用户 docker 权限、compose 项目名、容器重建时机、密码写进 env 文件被改写等）。当用户想给 Docker 项目打包 fnOS 应用、修改现有 fpk、迁移到统一网关、或排查安装后配置不生效问题时使用。
---

# fnOS Docker 应用打包 Skill

## 何时使用

- 把 Docker 项目打包为飞牛 fnOS 的 `.fpk` 应用包
- 修改/升级现有 fpk（cf-dns-select-fpk 即参考实现：统一网关入口 + host 网络）
- 把只靠端口映射访问的应用迁移到飞牛统一网关
- 排查「安装后配置不生效 / 端口不对 / 容器不重建 / 设置了密码却登录不上」类问题
- 搭建 CI：随 git tag 自动构建镜像 + 签名打包 fpk + 发布 Release

## 工具复用：fpk-sandbox

`fpk-sandbox/` 是通用零依赖 CLI（仅需 Node ≥ 18），**直接整目录复制到新项目**即可：

```bash
cp -r fpk-sandbox /path/to/new-project/fpk-sandbox
cd new-project/fpk-sandbox
chmod +x bin/fpksb.js
node bin/fpksb.js --help
```

四个命令：

- `fpksb init <appname> --image <img> --port 8080 --net host|bridge` — 生成完整骨架
- `fpksb check <dir>` — 一致性校验（layout / manifest / privilege / resource / 入口 / compose / cmd / 图标 / 向导；
  errors 阻断 / warnings 提示），已内置下文的审核网络口径与统一网关入口检查
- `fpksb build <dir> -o out.fpk` — 打包（复刻官方 fnpack 格式，含 `checksum=md5(app.tgz)`）
- `fpksb unpack <fpk> --list` — 检查包内容；`bash test/run.sh` 冒烟测试

## 标准目录结构

```
{appname}-fpk/
├── manifest                    # 元数据（根目录无扩展名键值文件）
├── ICON.PNG / ICON_256.PNG     # 64 / 256 图标
├── app/
│   ├── docker/
│   │   ├── docker-compose.yaml
│   │   ├── .env                # compose 插值变量默认值（随包携带）
│   │   └── env/app.env         # 容器运行参数（随包携带默认值）
│   └── ui/config               # 桌面入口（统一网关入口，或 port=${wizard_port} 动态解析）
├── cmd/                        # 生命周期脚本（必须 +x）
│   ├── main                    # start/stop/status（status 返回 0 运行 / 3 停止）
│   ├── install_callback        # 安装后：向导值写入配置 + 重建容器
│   ├── config_callback         # 应用设置提交后：同上
│   ├── upgrade_callback        # 升级后从主副本恢复参数
│   └── 其余 *_init / uninstall_* 存根
├── config/
│   ├── privilege               # 身份与组
│   └── resource                # docker-project 声明
└── wizard/
    ├── install                 # 安装向导表单
    └── config                  # 应用设置表单
```

## 关键契约（每条都是踩坑换来的）

### config/privilege —— 包用户必须加入 docker 组

```json
{
  "defaults": { "run-as": "package" },
  "username": "my-app",
  "groupname": "my-app",
  "join-groups": ["docker"]
}
```

- **不要用 `run-as: root`**（长期以 root 运行的进程不能上架）。官方机制是 `join-groups`：
  包用户保持最小权限，仅加入 docker 系统组获得 `/var/run/docker.sock` 访问权。
- 缺了 `join-groups: ["docker"]`，生命周期脚本里所有 `docker`/`docker compose`
  调用全部 permission denied，且常被 `|| true` 静默吞掉——表现为「配置写对了但容器永不生效」。

### config/resource —— 项目名是契约

```json
{ "docker-project": { "projects": [ { "name": "my-app", "path": "docker" } ] } }
```

应用中心以 `name` 作为 compose 项目名启动项目。**compose 文件顶部必须声明同名**：

```yaml
name: my-app
services: ...
```

否则脚本里 `docker compose up -d`（不加 `-p` 时默认用目录名当项目名）会作用到
错误项目，重建容器时容器名冲突静默失败。验证：设备上 `docker compose ls -a`。

### 访问模型：统一网关入口（优先）或端口服务

飞牛审核的两个高频整改点，选型时就要避开：

- **监听端口只绑 IPv4 地址**。`ports` 不写宿主机地址时 Docker 会同时在 IPv4 与 IPv6 上监听，
  审核会指出「暴露了公网 IPv6 的端口」；只供本机访问的服务直接监听 `127.0.0.1:端口`。
- **不自建 Docker 网桥**。未指定 `network_mode` 的服务会让 Compose 为项目自建网桥
  （`<项目名>_default`），审核会要求论证必要性。全部服务都用 host 网络时 Compose 不创建任何网络；
  确实需要桥接时接入系统默认的 `trim-default`：

  ```yaml
  networks:
    default:
      external: true
      name: trim-default
  ```

#### 方案 A：纯 socket（不映射、也不监听任何端口，cf-dns-select 0.4.2 的做法）

与官方文档「Docker 应用接入统一网关」的写法一致：把应用安装目录 `${TRIM_APPDEST}` 挂进容器，
**应用本体直接在该目录下创建 socket**。只有一个 service，没有入口容器，宿主机上没有任何监听端口。

1. `app/ui/config` 注册网关入口（`protocol` / `port` 被忽略，manifest 不需要 `service_port`，
   并设 `checkport=false`）。仅管理员使用的应用用官方的「限制仅管理员可见」写法
   （`allUsers: false` + `control.accessPerm: "readonly"`）——网关只校验登录状态，不区分管理员；
   带公开的固定初始密码时这一条必须有：

   ```json
   { ".url": { "myapp.main": {
       "title": "My App", "icon": "images/icon_{0}.png", "type": "iframe", "protocol": "",
       "gatewayPrefix": "/app/myapp", "gatewaySocket": "app.sock",
       "url": "/app/myapp", "allUsers": false,
       "control": { "accessPerm": "readonly" } } } }
   ```

2. compose 一个 service：
   - `volumes: ${TRIM_APPDEST}:/app/target`，在 `/app/target/app.sock` 监听（宿主机路径即
     `${TRIM_APPDEST}/app.sock`，对应入口的 `gatewaySocket`）；
   - `user: "${PUID:-1000}:${PGID:-1000}"`——以应用包用户的身份运行（官方的应用运行模型：应用以专用
     包用户运行、数据保存在应用目录内）。`PUID` / `PGID` 由生命周期脚本按 `TRIM_UID` / `TRIM_GID`
     写进随包 `.env`；不要依赖 compose 环境里有 `TRIM_UID`（文档只列了 `TRIM_APPDEST`、`TRIM_PKGVAR` 等）；
   - 监听地址、访问前缀等写在 `environment`（优先级高于 `env_file`，旧配置里残留的值不会生效）；
   - `network_mode: host` 只在确实需要宿主网络栈时使用（如 IPv6 测速）；应用不监听端口，所以不暴露任何服务；
   - healthcheck 用应用自带的自检命令（按监听地址直连，TCP 或 socket 都行）。

3. 应用本体要具备的三件事（参考仓库 `web/basepath/` 与 `main.go`）：
   - **`unix:<路径>` 监听**，socket 权限 0666（宿主机网关以别的用户身份连接）。socket 要在创建时就以 0666
     诞生——临时把进程的 umask 设成 `0111` 再 `listen`——不要依赖事后 `chmod`：共享目录类文件系统
     （Docker Desktop 的 virtiofs 等）对 socket `chmod` 会报 `invalid argument`。能连上 socket 的只有本机
     进程，接口仍需登录；
   - **访问前缀处理**（官方网关**保留前缀**转发，`GET /app/myapp/list`）：请求去掉前缀再处理；返回的
     HTML / JS 里根路径地址（`/assets/…`、`/api/…`）改回带前缀的绝对地址，`Location` 同理；其余响应
     （接口 JSON、样式、图片）原样放行。应用的会话 Cookie `Path=/` 收窄到前缀——统一网关下所有应用与
     飞牛系统界面**同源**，否则同一主机上的其他应用会收到本应用的登录令牌；设置与清除走同一条改写路径。
     HEAD 请求按 GET 执行、只输出响应头：改写会改变正文长度，而 `http.FileServer` 对 HEAD 不输出正文，
     不这样做 HEAD 的 `Content-Length` 就与 GET 对不上；
   - **socket 监听时不要求来源白名单**（没有来源地址），也不读取网关附加的 `X-Trim-*` 头
     （可被直连 socket 的本机进程伪造，应用不使用用户上下文时不要让它看到）。

4. **应用中心可能在回调前就用随包默认值拉起容器**（`PUID=1000`）：包用户的目录里建不了 socket，容器
   反复重启。回调与 `cmd/main start` 同步 `.env` 后按运行身份重建即恢复（`reconcile` 比对容器的
   `.Config.User` 与监听配置）。

5. **数据目录归应用包用户**：`install_init` / `upgrade_init` 先 `mkdir -p "${TRIM_PKGVAR}/data"`
   （挂载一个不存在的目录时 Docker 会把它建成 root 所有）；安装、升级、改设置、启动前都检查应用包
   用户对目录及其中的文件可读写。旧版本若以别的 uid 运行过（镜像默认的 uid 1000 在飞牛上是 admin
   用户，不是包用户），旧数据就不归包用户——包用户自己无权 chown，用应用镜像起一个一次性容器修正
   （root、`--network none`、只执行 chown、完成即销毁）；修不了就如实失败，把原因和 `chown` 命令写进
   `TRIM_TEMP_LOGFILE`。

6. 只走统一网关的应用需要把 `os_min_version` 提到支持统一网关的系统版本（cf-dns-select 取 1.2.1200）。

应用自身的登录鉴权照常保留：网关只校验飞牛登录态，不负责业务权限。应用包若带固定的初始密码，
把它写在 manifest 应用简介里，并保证随包 `env/app.env`、生命周期脚本、应用简介三处一致（CI 可核对）。

> 0.4.0 曾用「入口容器 + 回环端口」的做法（单独的 `fnos-launcher` 反向代理监听 socket、应用本体监听
> `127.0.0.1:端口`）。能用，但多一个容器、多一个程序，应用本体仍在监听端口；改成应用直接监听 socket
> 后这些都不需要了。需要保留独立端口的通用镜像，把 socket / 前缀能力做成环境变量开启即可，通用部署不受影响。

#### 方案 B：端口服务（需要独立端口访问时）

- `ports: - "0.0.0.0:${TRIM_SERVICE_PORT}:8080"`——**必须写宿主机 IPv4 地址**；
- 不用 host 网络的服务接入 `trim-default`（见上），不写任何自有 `networks`；
- host 网络：`network_mode: host`，`ports` 无效，端口由环境变量决定；
- 两种模型的共同点：`env_file: ${TRIM_APPDEST}/docker/env/app.env`，挂载 `${TRIM_PKGVAR}/data:/app/data`。

### 镜像：监听参数别硬编码

`CMD []` + 程序内 flag 默认值 + 环境变量覆盖（未显式传 flag 时读 env），
否则向导端口永远不生效。健康检查最好由程序自己按监听地址探测（一个子命令，TCP 与 Unix socket
都按同一个 `DSA_LISTEN` 解析），不要在 `HEALTHCHECK` 里拼端口：

```dockerfile
HEALTHCHECK --interval=60s --timeout=8s --start-period=10s CMD ["myapp", "-healthcheck"]
```

### 生命周期脚本要点

- `cmd/main`：`start`（幂等）、`stop`、`status`（运行 0 / 未运行 3 / 未知 1）。
- **主副本 + 随包副本双写**：主副本 `${TRIM_PKGETC}/`（升级保留、600 权限）、
  compose 引用的 `${TRIM_APPDEST}/docker/...`（随包携带默认值，安装后必然存在）。
  `start` 时同步 + 比对运行中容器的 env / 运行用户，不一致就 `docker compose up -d`（自动纠正）。
- **生命周期脚本各带一份相同的公共块**（脚本安装后不在同一目录，不能 source 公共库）：用生成脚本
  拼出「公共块 + 各脚本专属部分」，CI 核对四个脚本里的公共块逐字一致，避免改一处漏三处。
- **install_callback / config_callback 必须无条件用向导值重写配置**（不能带
  `[ ! -f ]` 守卫）——应用中心可能在回调前就用随包默认值拉起过容器并生成默认主副本。
- 写配置后让容器重建：`docker compose up -d --remove-orphans`（配置变化时 Compose 自动重建；
  `--remove-orphans` 清掉建在「已删除的旧服务」下的容器）；失败不能静默，
  写 `TRIM_TEMP_LOGFILE`。`config_callback` 先把全部字段校验完再落盘，避免半截配置。
- **删掉或改名 service 时注意孤儿容器**：固定了 `container_name` 的旧容器如果建在已不存在的服务下，
  Compose 不会替换它，而新服务会因为同名创建失败。升级回调里显式清理
  （比对 `com.docker.compose.service` 标签），脚本里的 compose up 一律带 `--remove-orphans`。
- **密码等自由文本写进 `env_file` 必须用字面量**：Compose 解析不带引号的值时会去掉首尾空白与
  成对引号、截掉 ` #` 注释、展开 `$` 变量——`DSA_PASSWORD=a b #c` 实际变成 `a b`。
  不含单引号写 `'…'`，含单引号写 `"…"`（且不能含 `" \ $`），不能以反斜杠结尾；
  无法表示的值在向导提交时直接拒绝并说明原因。用 compose-spec/compose-go 的
  `dotenv.ParseWithLookup` 做过 12 万样本回归。函数实现见 `cf-dns-select-fpk/cmd/*` 里的
  `password_issue` / `password_env_line` / `normalize_password_line`（升级时把旧的不加引号密码
  换算成应用实际收到的值再转成字面量，原密码保持可用）。
- 向导字段命名 `wizard_*`：`wizard_port` 要校验 100–65535；端口占用检测可用
  bash 内建 `/dev/tcp`，无需 nc。
- 环境变量：`TRIM_APPDEST`（应用目录）/ `TRIM_PKGETC`（配置）/ `TRIM_PKGVAR`（数据）/
  `TRIM_UID` `TRIM_GID`（包用户）/ `TRIM_TEMP_LOGFILE`，禁止硬编码路径。
- 打包前 `chmod +x cmd/*`（git 保留 100755 可执行位）。

### manifest 要点

`appname` 稳定不改名（公开路径里避免点号）；`source=thirdparty`；`platform=all`（无原生依赖时）；
只走统一网关时不声明 `service_port`、`checkport=false`；`ctl_stop=true`；changelog 保留历史条目。
打包后 `checksum` 字段由工具生成，勿手写。

## 版本与 CI 发布

**三处版本必须一致**，CI 校验：`git tag v0.4.0` = `manifest.version 0.4.0`
= `compose image: ...:0.4.0`。

应用代码不变、只是安装包需要重发时，用修订后缀另发一版（如 `0.4.0-1`），不改动应用版本号；
工作流对带 `-` 的标签不更新镜像的 `latest`。

`.github/workflows/docker-publish.yml` 参考实现（tag 触发 + workflow_dispatch）：

1. **镜像 job**：先校验 tag 与 manifest 版本一致（防止误推旧 tag 把旧代码打成 `latest`）→
   构建前端 → QEMU/Buildx → 多架构打 `:version`、`:vX.Y.Z`、`latest` → 推送 GHCR；
2. **应用包 job**（依赖镜像 job）：`fpksb check` → 校验已发布镜像存在 → 三方版本一致性 →
   下载官方 fnpack（**版本号与 sha256 都钉死**，因为这个二进制会接触签名私钥）→
   `bash fpk-sandbox/test/run.sh`（设 `FNPACK_BIN` 时附带官方工具交叉校验）→ 签名打包 →
   校验包结构与签名 → `sha256sum` → upload-artifact → 附着 GitHub Release（仅 tag）。

**签名**（`fnpack ≥ 1.3.3`，未签名包不能上架）：

- Secret：`FPK_SIGNING_KEY`（私钥）、`FPK_SIGNING_CERT`（证书），内容为完整文件（含 BEGIN/END 行）；
- `--key` / `--cert` 只接受文件路径：落盘为 `mktemp` 文件（600），步骤结束 `trap` 删除；
- 交给 fnpack 之前先用 openssl 自检：私钥可解析、证书可解析、两者公钥配对、证书未过期——
  Secret 是手工粘贴的，这些问题不到上传开发者中心不会暴露；
- tag 触发而缺少 Secret 时直接失败（不能产出未签名的 Release 附件）；手动触发时产出未签名包并警告；
- 产物校验：外层必需成员、`cmd/` 执行位、`appname` / 版本与 tag 一致、`checksum` 与 `app.tgz` 一致、
  compose 镜像标签固定、签名包含 `META-INF/signature.json` 且其 `certificate_sha256` 等于
  `openssl x509 -outform der | sha256sum`。

## 实战踩坑清单（本仓库血泪史）

| # | 症状 | 根因 | 解法 |
|---|------|------|------|
| 1 | 配置写入正确但容器永不重建，端口一直默认 | 包用户不在 docker 组，脚本 docker 调用全部静默失败 | privilege 加 `join-groups: ["docker"]` |
| 2 | 回调 compose up 报容器名冲突被吞掉 | compose 未声明 `name:`，与 docker-project 项目名不一致 | compose 顶部 `name:` 与 resource 一致 |
| 3 | 应用中心在回调前用默认 env 拉起容器 | 生命周期顺序：拉起项目 → 回调写配置 | 回调无条件重写 + 容器存在即重建；main start 做 reconcile |
| 4 | `CMD ["-listen","0.0.0.0:8080"]` 压掉环境变量 | 镜像硬编码启动参数 | `CMD []` + flag 默认值 + env 覆盖 |
| 5 | 改端口后容器 healthy 但健康检查打 8080 | healthcheck 端口硬编码 | 从 env 解析端口 + 默认回退 |
| 6 | 出问题看不到任何报错 | `\|\| true` 吞错 | 失败写 `TRIM_TEMP_LOGFILE` |
| 7 | fnpack 提示 cmd/main 无执行位 | 源码未加 x | `chmod +x cmd/*` |
| 8 | 推旧 tag 把旧代码打成 latest | workflow 无版本防护 | 构建前校验 tag == manifest.version |
| 9 | 设置了登录密码却登录不上 | 密码含空格 / `#` / `$` / 引号，`env_file` 不加引号时被 Compose 改写 | 写成字面量；无法表示的值在向导提交时拒绝 |
| 10 | 审核指出「暴露了公网 IPv6 的端口」 | `ports` 未限定宿主机地址，Docker 同时监听 IPv6 | 写 `0.0.0.0:端口:容器端口`，只监听 IPv4 |
| 11 | 审核要求论证自建 Docker 网桥的必要性 | 服务未指定网络，Compose 为项目自建网桥 | 全部 host 网络，或接入 `trim-default`（external） |
| 12 | 容器反复重启、socket 建不出来 | 以镜像默认 uid 运行，无权在应用目录创建文件 | 以包用户身份运行（`.env` 的 `PUID` / `PGID` 由脚本按 `TRIM_UID` / `TRIM_GID` 写入） |
| 13 | 经网关打开页面白屏 / 接口 404 | 官方网关保留前缀转发，页面与接口用的却是根路径 | 应用去前缀，并把 HTML / JS / `Location` 改回带前缀 |
| 14 | 本应用的登录令牌被同主机其他应用收到 | 统一网关下所有应用同源，Cookie `Path=/` | 把 Cookie 的 Path 收窄到应用前缀 |
| 15 | 升级后新容器创建失败：容器名已被占用 | 旧容器建在已删除的服务下，Compose 当作孤儿保留，新服务同名 | 升级回调清理不属于当前服务的同名容器；compose up 带 `--remove-orphans` |
| 16 | Release 步骤报 `TarFile is closed` | 产物校验脚本在 `with tarfile.open(...)` 块外读取内层归档 | 在块内把要用的成员读出来，或把断言写进块内 |
| 17 | 装出来的包里更新日志只剩半句 | manifest 的值里写了 `#`，官方 fnpack 把它当注释起点，其后的内容打包时丢失（`fpksb` 自己的解析不受影响，两个打包器的产物对比发现不了） | 值里不要出现 `#`，改用文字描述；`fpksb check` 会报错，CI 产物校验比对包内 manifest 与源码 |
| 18 | 容器启动报 `设置 socket 权限失败: chmod …: invalid argument` | 共享目录类文件系统（Docker Desktop 的 virtiofs 等）不允许修改 socket 的权限 | 创建时就用 umask（`0111`）让 socket 以 0666 诞生，`chmod` 只作补救；本机用真实容器跑一遍能提前发现 |
| 19 | HEAD 的 `Content-Length` 与 GET 对不上 | 改写改变了正文长度，而 `http.FileServer` 对 HEAD 不输出正文，无从改写 | HEAD 按 GET 执行，算出长度后只输出响应头 |
| 20 | 日志乱码，或 `set -u` 下报 `unbound variable` | `"$var（…"`：旧版 bash 在 UTF-8 环境会把变量名的边界切进多字节字符 | 变量后面紧跟中文 / 全角标点时写 `${var}`；`fpksb check` 会警告 |
| 21 | 升级后读不了旧配置，或数据目录写不进 | 旧版容器以镜像默认的 uid 1000 运行；飞牛的 admin 就是 uid 1000，包用户是另一个 uid，旧数据不归包用户 | 脚本尽早创建数据目录；检测到不可读写时用一次性 chown 容器修正；修不了就如实失败并给出命令 |
| 22 | 四个脚本各改一处后行为不一致 | 脚本各自独立执行，不能 source 公共库 | 公共块由生成脚本拼出，CI 核对逐字一致 |
| 23 | 入口对所有用户可见，却带着公开的固定初始密码 | 网关只校验登录状态，不区分管理员；`allUsers: true` 时所有用户都看得到入口 | 仅管理员使用的应用用 `allUsers: false` + `control.accessPerm: "readonly"` |
| 24 | 登录框提示「查阅容器日志获取密码」，与平台约定的初始密码矛盾 | 提示文字写死在前端里 | 做成可配置（如 `DSA_LOGIN_HINT` 注入到页面），平台包里写明初始密码 |
| 25 | fnpack 报 `Invalid version "x.y.z-beta"` | 版本后缀只接受纯数字的修订号（`x.y.z-r`） | 预发布版用更小的版本号；`fpksb check` 已对不合规的版本号报错 |

## manifest.version 只能是 x.y.z 或 x.y.z-修订号（纯数字）

官方 fnpack 1.3.4 实测拒绝 `0.4.2` 这类后缀：`Invalid version ... Expected format: x.y.z[-r], where x, y, z,
and r are integers`。文档示例里的 `2.1.3-beta` 只是写法示意，工具并不接受。预发布版用更小的版本号
（如正式版 0.4.2 之前先发 0.4.1），这样之后升到正式版在数字上也是升级；`fpksb check` 对不合规的版本号直接报错。

## manifest 的值里不能出现 `#`

官方 fnpack（以及安装器）把 manifest 值里的 `#` 当作注释起点，其后的内容在打包时整段丢失。
`fpksb` 的内置解析不会截断，所以本地 `fpksb check`、内置打包器都看不出来，只有官方 fnpack 的产物才会暴露。
改完 manifest 后，用官方 fnpack 打一次包，把包内 manifest 与源码逐行比对（忽略键列对齐与 `checksum` 行）；
CI 的产物校验步骤已经包含这项比对。

## 发版前在本地演练 CI 步骤

工作流里的 shell / Python 只在发版时才真正执行，写错了要到打 Release 时才暴露。改完工作流后：
把每个 `run:` 块抽出来 `bash -n`；用临时目录 + 一次性自签证书实跑版本一致性、签名前置检查、
产物校验与校验和各步骤，并覆盖应当失败的分支（缺 Secret、证书不配对、指纹不符、版本不符、
把 compose 改坏）。注意 fnpack 只接受飞牛 CA 签发的开发者证书，真实的签名打包只能在 CI 里验证。

## 设备验证清单

```bash
id <包用户名>                                  # 应含 docker 组
docker compose ls -a                            # 项目名必须一致
cat /vol2/@appcenter/<app>/docker/env/app.env   # env 文件内容（密码应为字面量写法）
docker inspect <容器名> --format '{{range .Config.Env}}{{println .}}{{end}}'
ss -lntp                                        # 对外端口只能出现 IPv4 地址；纯 socket 方案下本应用没有任何监听端口
docker network ls                               # 不应出现本项目的自建网桥
# 纯 socket（统一网关入口）：
ls -l /var/apps/<app>/target/app.sock           # socket 已创建，权限 666
docker inspect <容器名> --format '{{.Config.User}}'        # 应为包用户的 uid:gid
docker inspect <容器名> --format '{{len .HostConfig.PortBindings}}'   # 0
ls -ln /var/apps/<app>/var/data                 # 数据目录应归包用户（uid 同上）
curl --unix-socket /var/apps/<app>/target/app.sock http://gateway/app/<app>/api/health
```

## 官方文档

- 开发指南：https://developer.fnnas.com/docs/guide/
- 统一网关（入口配置、用户 Header、Docker 应用做法）：https://developer.fnnas.com/docs/core-concepts/gateway-registration/
- Docker 应用案例（含「可选：改用统一网关」）：https://developer.fnnas.com/docs/examples/docker/
- 权限模型（run-as / join-groups / root 模式）：https://developer.fnnas.com/docs/core-concepts/privilege/
- 环境变量（TRIM_* / TRIM_UID）：https://developer.fnnas.com/docs/core-concepts/environment-variables/
