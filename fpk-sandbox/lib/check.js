'use strict';
/**
 * Sandbox-configuration validator (`fpksb check`).
 *
 * Validates a project against the fnOS packaging contract:
 *   1. fnpack build checklist (required files / dirs)
 *   2. manifest field rules
 *   3. config/privilege — least-privilege run-as model
 *   4. config/resource — docker-project / data-share declarations
 *   5. app/ui/config — desktop entry consistency, unified-gateway entries
 *      (gatewayPrefix / gatewaySocket vs the ${TRIM_APPDEST} mount in compose)
 *   6. docker-compose — container_name, port mapping vs manifest.service_port,
 *      network_mode conflicts; review rules for fnOS store approval: published
 *      ports must bind an IPv4 host address only, and no self-created Docker
 *      network (bridge via the system default `trim-default`, external)
 *   7. cmd/* lifecycle scripts — status handling, exec bits
 *   8. wizard files — JSON schema-ish validation and TRIM_ prefix guard
 *   9. icons — PNG signature, dimensions (64/256), size limit
 */

const fs = require('node:fs');
const path = require('node:path');

function readText(p) {
  return fs.readFileSync(p, 'utf8');
}

function exists(p) {
  try {
    fs.statSync(p);
    return true;
  } catch {
    return false;
  }
}

function isDir(p) {
  try {
    return fs.statSync(p).isDirectory();
  } catch {
    return false;
  }
}

/** Parse the shell-like `key = value` manifest format. */
function parseManifest(text) {
  const out = {};
  for (let line of text.split(/\r?\n/)) {
    line = line.trim();
    if (!line || line.startsWith('#')) continue;
    const m = line.match(/^([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$/);
    if (m) out[m[1]] = m[2].trim().replace(/^"|"$/g, '');
  }
  return out;
}

function pngSize(file) {
  const buf = fs.readFileSync(file);
  if (buf.length < 33) return null;
  if (!(buf[0] === 0x89 && buf[1] === 0x50 && buf[2] === 0x4e && buf[3] === 0x47)) return 'not-png';
  return { width: buf.readUInt32BE(16), height: buf.readUInt32BE(20), bytes: buf.length };
}

/** Compare dotted numeric versions: returns true when a < b. */
function versionLt(a, b) {
  const pa = String(a).split('.').map((n) => parseInt(n, 10) || 0);
  const pb = String(b).split('.').map((n) => parseInt(n, 10) || 0);
  for (let i = 0; i < Math.max(pa.length, pb.length); i++) {
    const x = pa[i] || 0;
    const y = pb[i] || 0;
    if (x < y) return true;
    if (x > y) return false;
  }
  return false;
}

const KNOWN_WIZARD_TYPES = new Set(['text', 'password', 'radio', 'checkbox', 'select', 'switch', 'tips']);

/**
 * @returns {Promise<{errors:string[], warnings:string[], notes:string[]}>}
 */
async function checkProject(dir, opts = {}) {
  const errors = [];
  const warnings = [];
  const notes = [];

  const E = (m) => errors.push(m);
  const W = (m) => warnings.push(m);
  const N = (m) => notes.push(m);

  // ---------------------------------------------------------------- layout
  const requiredFiles = ['manifest', 'config/privilege', 'config/resource', 'ICON.PNG', 'ICON_256.PNG'];
  for (const f of requiredFiles) {
    if (!exists(path.join(dir, f))) E(`缺少必需文件: ${f}`);
  }
  for (const d of ['app', 'cmd', 'wizard']) {
    if (!isDir(path.join(dir, d))) E(`缺少必需目录: ${d}/`);
  }
  if (errors.filter((e) => e.startsWith('缺少')).length > 0 && opts.strictLayout) {
    return { errors, warnings, notes };
  }

  // -------------------------------------------------------------- manifest
  let mf = {};
  if (exists(path.join(dir, 'manifest'))) {
    const mfText = readText(path.join(dir, 'manifest'));
    mf = parseManifest(mfText);
    // 官方 fnpack 与安装器把值里的 # 当作注释起点：其后的内容在打包时会被丢掉
    // （曾导致整段 changelog 被截断成半句话）。fpksb 自己的解析不受影响，所以必须直接检查原文。
    for (const line of mfText.split(/\r?\n/)) {
      const kv = line.match(/^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$/);
      if (kv && kv[2].includes('#'))
        E(`manifest.${kv[1]} 的值里含有 #：官方 fnpack 把它当作注释起点，其后的内容打包时会丢失，请改用文字描述（如「井号」）`);
    }
    if (!mf.appname) E('manifest 缺少 appname（应用唯一标识）');
    else {
      if (!/^[a-z0-9][a-z0-9._-]*$/.test(mf.appname)) E(`manifest.appname 非法: "${mf.appname}"（建议小写字母/数字/-）`);
      if (Buffer.byteLength(mf.appname) > 32) W('manifest.appname 过长，将影响路径与用户名生成');
    }
    if (!mf.version) E('manifest 缺少 version');
    else if (!/^\d+\.\d+\.\d+(-\d+)?$/.test(mf.version))
      // 官方 fnpack 1.3.4 实测：Invalid version "x.y.z-beta". Expected format: x.y.z[-r], where x, y, z, and r are integers
      E(`manifest.version="${mf.version}" 无法用官方 fnpack 打包：只接受 x.y.z 或 x.y.z-修订号（纯数字），不接受 -beta 之类后缀。预发布版请用更小的版本号（如正式版 0.4.2 之前用 0.4.1）`);
    if (!mf.display_name) E('manifest 缺少 display_name');
    if (!mf.desc) W('manifest 建议填写 desc 应用描述');
    if (!mf.source) W('manifest.source 未设置，第三方应用应使用 thirdparty');
    else if (mf.source !== 'thirdparty') N(`manifest.source=${mf.source}`);
    if (!mf.platform) E('manifest 缺少 platform（x86|arm|all）');
    else if (!['x86', 'arm', 'all'].includes(mf.platform)) E(`manifest.platform 非法: ${mf.platform}`);
    if (!mf.maintainer) W('manifest 建议填写 maintainer');
    if (mf.service_port && !/^\d+$/.test(String(mf.service_port))) E('manifest.service_port 必须是数字');
    if (mf.desktop_uidir && /[\\/]|^\.+$/.test(mf.desktop_uidir)) E('manifest.desktop_uidir 应为相对目录名（如 ui）');

    // 入口动态变量（${wizard_*}）需要系统版本支持：文档标注入口环境变量 V1.1.8+
    const uiCfgPath = path.join(dir, 'app', mf.desktop_uidir || 'ui', 'config');
    if (!mf.os_min_version && exists(uiCfgPath) && /\$\{wizard_/.test(readText(uiCfgPath)))
      E('入口使用 ${wizard_*} 动态变量但未声明 os_min_version（该能力要求系统 ≥ 1.1.8）');
    if (mf.os_min_version && exists(uiCfgPath) && /\$\{wizard_/.test(readText(uiCfgPath))) {
      if (versionLt(mf.os_min_version, '1.1.8'))
        E(`os_min_version=${mf.os_min_version} 低于入口动态变量所要求的 1.1.8`);
      else N(`os_min_version=${mf.os_min_version}（满足入口动态变量要求的 1.1.8）`);
    }

    // Docker + platform=all sanity
    const composePath1 = path.join(dir, 'app/docker/docker-compose.yaml');
    const composePath2 = path.join(dir, 'app/docker/docker-compose.yml');
    const composePath = exists(composePath1) ? composePath1 : exists(composePath2) ? composePath2 : null;
    if (composePath && mf.platform === 'all') {
      N('platform=all：请确认镜像为多架构（amd64/arm64），否则容器无法在对应设备启动');
    }
  }

  // ------------------------------------------------------------- privilege
  let priv = {};
  if (exists(path.join(dir, 'config/privilege'))) {
    try {
      priv = JSON.parse(readText(path.join(dir, 'config/privilege')));
      const runAs = priv.defaults && priv.defaults['run-as'];
      if (!runAs) E('config/privilege 缺少 defaults.run-as');
      else if (runAs === 'root') W('run-as=root 会放大安全风险：仅生命周期脚本需要特权时使用，服务进程应降权到包用户');
      else if (runAs !== 'package') E(`config/privilege defaults.run-as 非法: ${runAs}（应为 package 或 root）`);
      if (runAs === 'package' && !priv.username) N('未显式配置 username/groupname，系统将按 appname 自动生成包用户');
    } catch (e) {
      E(`config/privilege 不是合法 JSON: ${e.message}`);
    }
  }

  // --------------------------------------------------------------- resource
  if (exists(path.join(dir, 'config/resource'))) {
    let res;
    try {
      res = JSON.parse(readText(path.join(dir, 'config/resource')));
    } catch (e) {
      E(`config/resource 不是合法 JSON: ${e.message}`);
      res = null;
    }
    if (res) {
      const projects = res['docker-project'] && res['docker-project'].projects;
      if (projects !== undefined) {
        if (!Array.isArray(projects) || projects.length === 0) E('docker-project.projects 必须是非空数组');
        else {
          projects.forEach((p, i) => {
            if (!p.name) E(`docker-project.projects[${i}] 缺少 name`);
            if (!p.path) E(`docker-project.projects[${i}] 缺少 path`);
            else {
              const abs = path.join(dir, 'app', p.path);
              if (!isDir(abs)) E(`docker-project 路径不存在: app/${p.path}`);
              else if (!exists(path.join(abs, 'docker-compose.yaml')) && !exists(path.join(abs, 'docker-compose.yml')))
                E(`app/${p.path} 下没有 docker-compose.yaml`);
            }
          });
        }
      }
      const shares = res['data-share'] && res['data-share'].shares;
      if (shares !== undefined) {
        for (const s of shares) {
          if (!s.name) E('data-share.shares[] 缺少 name');
          else if (mf.appname && !String(s.name).startsWith(`${mf.appname}`))
            W(`data-share "${s.name}" 未以应用名 "${mf.appname}" 为顶级目录，易与其他应用冲突`);
        }
      }
      if (res['usr-local-linker']) N('使用了 usr-local-linker：请确认暴露的命令名带应用标识，避免与系统命令冲突');
    }
  }

  // --------------------------------------------------------------- ui entry
  const uidirName = (mf && mf.desktop_uidir) || 'ui';
  const uiDir = path.join(dir, 'app', uidirName);
  // 统一网关入口声明的 socket，compose 部分据此核对应挂载
  const gatewaySockets = [];
  if (!isDir(uiDir) && mf.desktop_applaunchname) E(`desktop_uidir 不存在: app/${uidirName}/`);
  if (exists(path.join(uiDir, 'config'))) {
    let ui;
    try {
      ui = JSON.parse(readText(path.join(uiDir, 'config')));
    } catch (e) {
      E(`app/${uidirName}/config 不是合法 JSON: ${e.message}`);
      ui = null;
    }
    if (ui) {
      const entries = ui['.url'];
      if (!entries || typeof entries !== 'object') E(`app/${uidirName}/config 缺少 .url 入口定义`);
      else {
        const ids = Object.keys(entries);
        for (const id of ids) {
          const en = entries[id];
          if (mf.appname && !id.startsWith(mf.appname)) W(`入口 ID "${id}" 建议以应用名 "${mf.appname}" 为前缀`);
          if (en.icon && String(en.icon).includes('{0}')) {
            for (const size of [64, 256]) {
              const rel = String(en.icon).replace('{0}', String(size));
              const f = path.join(uiDir, rel);
              if (!exists(f)) E(`入口图标缺失: app/${uidirName}/${rel}`);
            }
          }
          if (en.type && !['iframe', 'url'].includes(en.type)) W(`入口 ${id} type="${en.type}" 不是 iframe/url`);

          // 统一网关入口：网关把 gatewayPrefix 下的请求转发到应用 target 目录下的 gatewaySocket
          if (en.gatewayPrefix || en.gatewaySocket) {
            gatewaySockets.push({ id, socket: String(en.gatewaySocket || ''), prefix: String(en.gatewayPrefix || '') });
            if (!en.gatewayPrefix) E(`入口 ${id} 声明了 gatewaySocket 却缺少 gatewayPrefix`);
            if (!en.gatewaySocket) E(`入口 ${id} 声明了 gatewayPrefix 却缺少 gatewaySocket（如 app.sock）`);
            else if (/[\\/]/.test(String(en.gatewaySocket)))
              E(`入口 ${id} gatewaySocket="${en.gatewaySocket}" 只能填 Socket 文件名（位于应用 target 目录下）`);
            if (en.gatewayPrefix) {
              if (!/^\/app\/[^/]+(\/[^.]*)?$/.test(String(en.gatewayPrefix)) || String(en.gatewayPrefix).includes('.'))
                W(`入口 ${id} gatewayPrefix="${en.gatewayPrefix}" 应形如 /app/{appname}[/子路径]，且不要含点号`);
              if (en.url && String(en.url) !== String(en.gatewayPrefix))
                W(`入口 ${id} 的 url="${en.url}" 与 gatewayPrefix="${en.gatewayPrefix}" 不一致`);
            }
            if (en.port) N(`入口 ${id} 为统一网关入口：protocol/port 不参与网关路由，会被忽略`);
            N(
              `入口 ${id} 走统一网关（/app/… → 应用目录下的 ${en.gatewaySocket}）：` +
                '请确认 os_min_version 覆盖支持统一网关的系统版本（参考实现使用 1.2.1200）'
            );
          }
        }
        if (mf.desktop_applaunchname && !ids.includes(mf.desktop_applaunchname))
          E(`manifest.desktop_applaunchname="${mf.desktop_applaunchname}" 未在 .url 中定义`);
        if (mf.service_port) {
          for (const id of ids) {
            const en = entries[id];
            if (en.port && /^\d+$/.test(String(en.port)) && String(en.port) !== String(mf.service_port))
              E(`入口 ${id} port=${en.port} 与 manifest.service_port=${mf.service_port} 不一致`);
          }
        }
      }
    }
  } else if (isDir(uiDir)) {
    W(`app/${uidirName}/config 不存在：应用将没有桌面入口（--without-ui 类应用可忽略）`);
  }

  // ---------------------------------------------------------------- compose
  const cPaths = ['app/docker/docker-compose.yaml', 'app/docker/docker-compose.yml'].map((p) => path.join(dir, p));
  const cPath = cPaths.find(exists);
  if (cPath) {
    const yaml = readText(cPath);

    // 按 service 拆分（两空格缩进的顶层 service 块），用于逐服务检查网络/端口组合。
    // 只认 services: 块内部：遇到下一个顶层键（如 networks:）即结束，避免把网络名等当成 service。
    const serviceBlocks = (() => {
      const out = {};
      let cur = null;
      let inServices = false;
      for (const ln of yaml.split(/\r?\n/)) {
        if (/^services:\s*$/.test(ln)) {
          inServices = true;
          continue;
        }
        if (/^\s*#/.test(ln) || !ln.trim()) continue;
        if (inServices && /^[^\s#][^:]*:/.test(ln)) {
          inServices = false;
          cur = null;
          continue;
        }
        if (!inServices) continue;
        const m = ln.match(/^ {2}([^\s#][^:]*):\s*(.*)$/);
        if (m && !/^ {3}/.test(ln)) {
          cur = m[1];
          out[cur] = [];
          continue;
        }
        if (cur && /^ {4,}/.test(ln)) out[cur].push(ln);
      }
      return out;
    })();

    const containerNames = [...yaml.matchAll(/^\s*container_name:\s*(\S+)/gm)].map((m) => m[1]);
    if (containerNames.length === 0) W('compose 未声明 container_name：cmd/main 的 status 检查需要按实际容器名调整');
    else if (new Set(containerNames).size !== containerNames.length)
      N('compose 中多个 service 复用同一 container_name：请确认它们属于互斥的 profiles，不会同时创建');

    let anyHost = false;
    for (const [name, body] of Object.entries(serviceBlocks)) {
      const b = body.join('\n');
      const hasHost = /^\s*network_mode:\s*host\s*$/m.test(b);
      const hasPorts = /^\s*ports:\s*$/m.test(b) && /^\s*-\s*\S+/.test(body.filter((l) => /^\s{6,}-/.test(l)).join('\n') || b);
      if (hasHost) anyHost = true;
      if (hasHost && hasPorts) E(`service "${name}" 同时存在 network_mode: host 与 ports 映射（host 模式不能映射端口）`);
    }

    // ---- 审核口径：监听端口只绑 IPv4；不自建 Docker 网桥 ------------------------------
    // ports 未限定宿主机地址时，Docker 会同时在 IPv4 与 IPv6 上监听，飞牛审核会指出
    // 「暴露了公网 IPv6 的端口」；未指定 network_mode 的服务会让 Compose 为项目自建网桥，
    // 审核会要求论证其必要性——需要桥接时应接入系统默认的 trim-default（external: true）。
    for (const [name, body] of Object.entries(serviceBlocks)) {
      const lines = body.map((l) => l.replace(/\s+#.*$/, ''));
      const ports = [];
      for (let i = 0; i < lines.length; i++) {
        const m = lines[i].match(/^(\s*)ports:\s*(.*)$/);
        if (!m) continue;
        const indent = m[1].length;
        if (m[2].startsWith('[')) {
          ports.push(...m[2].replace(/^\[|\]\s*$/g, '').split(',').map((s) => s.trim()).filter(Boolean));
          continue;
        }
        let cur = null;
        for (let j = i + 1; j < lines.length; j++) {
          const ln = lines[j];
          if (ln.trim() && ln.search(/\S/) <= indent) break;
          const item = ln.match(/^(\s*)-\s*(.*)$/);
          if (item && item[1].length === indent + 2) {
            // 长写法（- target: 80 …）按对象收集；短写法（- "8080:80"）保持字符串
            cur = /^[A-Za-z_]+:/.test(item[2]) ? {} : item[2].replace(/^["']|["']$/g, '');
            if (typeof cur === 'object') {
              const kv0 = item[2].match(/^([A-Za-z_]+):\s*(.*)$/);
              cur[kv0[1]] = kv0[2];
            }
            ports.push(cur);
            continue;
          }
          const kv = ln.match(/^\s+([A-Za-z_]+):\s*(.*)$/);
          if (kv && cur && typeof cur === 'object') cur[kv[1]] = kv[2];
        }
      }
      for (const p of ports) {
        // 短写法把 ${VAR} 折叠成 V 后按冒号拆：≤2 段 = 没写宿主机地址（同时监听 IPv4 与 IPv6），
        // 首段是点分十进制 = IPv4 地址，[::] 或其余 = IPv6 地址
        const spec = typeof p === 'string' ? p : `- ${JSON.stringify(p)}`;
        let kind;
        if (typeof p === 'string') {
          const s = p.replace(/\$\{[^}]*\}/g, 'V').replace(/\/(tcp|udp|sctp)$/i, '');
          const parts = s.startsWith('[') ? [] : s.split(':');
          kind = s.startsWith('[') ? 'v6' : parts.length <= 2 ? 'unset' : /^\d{1,3}(\.\d{1,3}){3}$/.test(parts[0]) ? 'v4' : 'v6';
        } else {
          const ip = String(p.host_ip || '').replace(/^["']|["']$/g, '');
          kind = !ip ? 'unset-long' : ip.includes(':') ? 'v6' : 'v4';
        }
        if (kind === 'unset' || kind === 'unset-long')
          W(`service "${name}" ports "${spec}" 未限定宿主机地址：Docker 会同时在 IPv4 与 IPv6 上监听，飞牛审核会指出「暴露了公网 IPv6 端口」。请写成 0.0.0.0:端口:容器端口（或指定内网 IPv4 地址），只监听 IPv4`);
        else if (kind === 'v6')
          W(`service "${name}" ports "${spec}" 显式监听 IPv6 地址：飞牛审核会指出「暴露了公网 IPv6 端口」，如无必要请改为 IPv4 地址`);
      }
    }
    {
      const declared = {};
      const nl = yaml.split(/\r?\n/);
      for (let i = 0; i < nl.length; i++) {
        if (!/^networks:\s*$/.test(nl[i])) continue;
        let net = null;
        for (let j = i + 1; j < nl.length; j++) {
          if (nl[j].trim() && nl[j].search(/\S/) === 0) break;
          const key = nl[j].match(/^ {2}([^\s#][^:]*):\s*(.*)$/);
          if (key) {
            net = key[1];
            declared[net] = { external: /^\s*(\{\s*)?(external:\s*true|name:\s*trim-default)/.test(key[2]) ? true : false };
            continue;
          }
          const kv = nl[j].match(/^\s+(external|name):\s*(.*)$/);
          if (kv && net) {
            if (kv[1] === 'external' && kv[2] === 'true') declared[net].external = true;
            if (kv[1] === 'name') declared[net].name = kv[2];
          }
        }
      }
      for (const [n, d] of Object.entries(declared)) {
        if (!d.external)
          W(`compose 定义了自有网络 "${n}"：会创建 Docker 网桥，飞牛审核会要求论证其必要性。需要桥接网络时请接入系统默认的 trim-default（声明 external: true）`);
        else if (n === 'trim-default' || d.name === 'trim-default') N(`桥接网络接入系统默认的 trim-default，不自建网桥`);
      }
      const bridged = Object.entries(serviceBlocks)
        .filter(([, body]) => !/^\s*network_mode:\s*\S/m.test(body.join('\n')))
        .map(([n]) => n);
      if (bridged.length && !Object.values(declared).some((d) => d.external && (d.name === 'trim-default')))
        W(`service ${bridged.join('、')} 未指定 network_mode：Compose 会为项目自建网桥（<项目名>_default），飞牛审核会要求论证其必要性。请接入系统默认的 trim-default（networks.default 声明 external: true、name: trim-default），或改用 host 网络`);
    }

    // 镜像标签：latest 或缺省 tag 会导致同一 .fpk 不同时间装出不同内容，禁止
    const images = [...yaml.matchAll(/^\s*(?:-\s*)?image:\s*(\S+)/gm)].map((m) => m[1]);
    if (images.length === 0) W('compose 中未发现 image 字段（确认是否使用 build 构建而非预构建镜像）');
    for (const img of images) {
      let tag = '';
      if (img.includes('@sha256:')) tag = 'digest';
      else {
        const last = img.split('/').pop();
        tag = last.includes(':') ? last.slice(last.indexOf(':') + 1) : '';
      }
      if (!tag) E(`镜像 ${img} 缺少版本标签：同一 .fpk 在不同时间安装会得到不同内容，请固定具体版本`);
      else if (/^(latest|stable|main|master)$/i.test(tag))
        E(`镜像 ${img} 使用了可变标签 "${tag}"：请固定为具体版本号（与 manifest.version 一致），便于审核复现与回滚`);
      else if (tag !== 'digest' && mf.version && tag.replace(/^v/, '') !== mf.version)
        W(`镜像标签 ${tag} 与 manifest.version=${mf.version} 不一致：应用包版本应对应镜像版本，否则更新说明与实际运行的程序对不上`);
      else N(`镜像已固定版本: ${img}`);
    }

    // compose 插值变量：TRIM_* 之外的变量必须由随包 .env 提供
    const dotenvPath = path.join(path.dirname(cPath), '.env');
    const usedVars = [...yaml.matchAll(/\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-[^}]*)?\}/g)].map((m) => m[1]);
    const trimVars = usedVars.filter((v) => v.startsWith('TRIM_') || v.startsWith('wizard_'));
    const appVars = [...new Set(usedVars.filter((v) => !v.startsWith('TRIM_') && !v.startsWith('wizard_')))];
    if (/profiles:/m.test(yaml)) {
      if (!exists(dotenvPath))
        E('compose 使用 profiles 但缺少随包 app/docker/.env（安装早期拉起容器时将没有确定的 profile）');
      else if (!/COMPOSE_PROFILES\s*=/.test(readText(dotenvPath)))
        E('随包 .env 未设置 COMPOSE_PROFILES，默认拉起时 profile 不确定');
      else N(`检测到 profiles 部署，默认 profile 由随包 .env 提供: ${appVars.join(', ') || 'COMPOSE_PROFILES'}`);
    }
    if (exists(dotenvPath)) {
      const dotenv = readText(dotenvPath);
      for (const v of appVars) {
        if (!new RegExp(`^${v}\\s*=`, 'm').test(dotenv))
          E(`compose 使用变量 \${${v}}，但随包 .env 未提供默认值（安装早期插值将为空）`);
      }
    }
    if (/^\s*ports:/m.test(yaml) && !/\$\{BIND_PORT\}|\$\{TRIM_SERVICE_PORT\}/.test(yaml) && !anyHost && mf.service_port)
      W('ports 映射未使用 ${TRIM_SERVICE_PORT} / 变量端口，宿主机端口可能与向导配置脱节');
    if (mf.service_port && anyHost && mf.checkport === 'true')
      N(`host 网络：checkport 将探测宿主机 ${mf.service_port} 端口，确认容器服务监听该端口`);

    // 统一网关：宿主机网关连接的是 ${TRIM_APPDEST}/<gatewaySocket>。容器里的服务要在该目录下创建
    // socket，必须把整个 ${TRIM_APPDEST} 挂载进容器（不能只挂子目录，socket 就在 target 根下）。
    const appdestMounts = [...yaml.matchAll(/^\s*-\s*\$\{TRIM_APPDEST\}:([^\s#]+)/gm)].map((m) =>
      m[1].replace(/:(ro|rw|z|Z|cached|delegated|consistent)(,\S*)*$/, '')
    );
    for (const g of gatewaySockets) {
      if (!g.socket) continue;
      if (appdestMounts.length === 0)
        E(`入口 ${g.id} 走统一网关，但 compose 没有把 \${TRIM_APPDEST} 挂载进容器（网关连接的是应用目录下的 ${g.socket}）`);
      else if (!yaml.includes(g.socket))
        E(`compose 未引用 ${g.socket}：入口 ${g.id} 的网关 socket 应由容器内的服务在该挂载目录下创建`);
      if (g.prefix && !yaml.includes(g.prefix))
        W(`compose 未出现网关前缀 ${g.prefix}：请确认容器内的服务按该前缀处理请求（或做去前缀转发）`);
    }
    // 容器内服务监听的 Unix socket 必须落在 ${TRIM_APPDEST} 的挂载目录里：宿主机网关只能连到应用目录下的文件
    if (gatewaySockets.length) {
      const sockets = [...yaml.matchAll(/unix:(?:\/\/)?([^\s"'#]+)/g)].map((m) => m[1]);
      for (const s of sockets) {
        if (!appdestMounts.some((t) => s.startsWith(`${t.replace(/\/$/, '')}/`)))
          E(`compose 里的 socket 路径 unix:${s} 不在 \${TRIM_APPDEST} 的挂载目录内：宿主机网关只能连接应用目录（target）下的 socket`);
      }
      if (!sockets.some((s) => gatewaySockets.some((g) => g.socket && s.endsWith(`/${g.socket}`))))
        W(`compose 没有出现监听 unix:<挂载目录>/<gatewaySocket> 的配置：请确认容器内的服务在应用目录下创建网关要连的 socket`);
      if (!/^\s*ports:/m.test(yaml) && anyHost)
        N('host 网络且没有 ports 映射：请确认容器内的服务不监听任何 TCP/UDP 端口（经统一网关访问的应用只监听 socket）');
      if (/\buser:\s*["']?\$\{PUID/.test(yaml))
        N('容器运行身份取自随包 .env 的 PUID/PGID：生命周期脚本须按飞牛给出的 TRIM_UID/TRIM_GID 同步，容器才能在应用目录下创建 socket');
    }
    // env_file checks: files referenced via ${TRIM_APPDEST} must ship in the package;
    // ${TRIM_PKGVAR} paths may not exist when the stack is first started.
    const envRefs = [...yaml.matchAll(/^\s*-\s*(\$\{(TRIM_[A-Z_]+)\}(\/\S*?\.env))\s*$/gm)];
    for (const [, refPath, trimVar] of envRefs) {
      if (trimVar === 'TRIM_APPDEST') {
        const relInApp = refPath.replace('${TRIM_APPDEST}/', '');
        if (!exists(path.join(dir, 'app', relInApp)))
          E(`compose 引用的 env_file 随包文件缺失: app/${relInApp}（安装拉起容器时会因文件不存在而失败）`);
        else N(`env_file 采用随包携带模式: app/${relInApp}`);
      } else if (trimVar === 'TRIM_PKGVAR') {
        W(
          'compose 引用 $TRIM_PKGVAR 下的 env 文件：该目录在安装拉起容器时可能尚未生成，' +
            '建议改为随包携带（app/docker/env/app.env + ${TRIM_APPDEST}/docker/env/app.env 引用）'
        );
      }
    }
  }

  // ------------------------------------------------------------------- cmd/
  const cmdDir = path.join(dir, 'cmd');
  if (isDir(cmdDir)) {
    const mainFile = path.join(cmdDir, 'main');
    if (!exists(mainFile)) E('缺少 cmd/main 生命周期脚本');
    else {
      const st = fs.statSync(mainFile);
      if (!(st.mode & 0o111)) W('cmd/main 无可执行位（fnpack 安装时会处理，但建议源码中保持 +x）');
      const body = readText(mainFile);
      if (!/status\)/.test(body)) E('cmd/main 缺少 status 分支（应用中心依赖其返回 0/3 判断运行状态）');
      if (/curl[^|]*\|\s*(ba)?sh/.test(body)) W('cmd/main 存在 curl|bash 远程执行模式，禁止在沙箱生命周期脚本中使用');
    }
    for (const f of fs.readdirSync(cmdDir)) {
      const p = path.join(cmdDir, f);
      if (fs.statSync(p).isFile() && /\.(sh|cgi)$/.test(f) && !(fs.statSync(p).mode & 0o111))
        W(`cmd/${f} 无可执行位`);
    }
    // 变量后面紧跟中文 / 全角标点时必须写成 ${var}：旧版 bash（3.2）在 UTF-8 环境下会把变量名的边界
    // 切进多字节字符里，输出乱码（本机模拟飞牛环境时实际遇到过；设备上的新版 bash 不受影响，但没必要冒险）
    for (const f of fs.readdirSync(cmdDir)) {
      const p = path.join(cmdDir, f);
      if (!fs.statSync(p).isFile()) continue;
      readText(p).split(/\r?\n/).forEach((line, i) => {
        if (/^\s*#/.test(line)) return; // 注释行不算
        if (/\$[A-Za-z_][A-Za-z0-9_]*[^\x00-\x7f]/.test(line))
          W(`cmd/${f}:${i + 1} 变量后面紧跟非 ASCII 字符：请写成 \${var}，否则旧版 bash 在 UTF-8 环境下输出乱码`);
      });
    }
  }

  // ------------------------------------------------------------------ icons
  const iconSpecs = [
    ['ICON.PNG', 64],
    ['ICON_256.PNG', 256],
  ];
  for (const [f, dim] of iconSpecs) {
    const p = path.join(dir, f);
    if (!exists(p)) continue;
    const info = pngSize(p);
    if (info === 'not-png') E(`${f} 不是合法 PNG`);
    else if (!info) E(`${f} 无法解析`);
    else {
      if (info.width !== dim || info.height !== dim) E(`${f} 尺寸应为 ${dim}x${dim}，实际 ${info.width}x${info.height}`);
      if (info.bytes > 1024 * 1024) E(`${f} 超过 1024KB 限制`);
    }
  }

  // ------------------------------------------------------------------ wizard
  const wizDir = path.join(dir, 'wizard');
  const wizFiles = ['install', 'upgrade', 'uninstall', 'config'];
  if (isDir(wizDir)) {
    for (const name of fs.readdirSync(wizDir)) {
      const p = path.join(wizDir, name);
      if (!fs.statSync(p).isFile()) continue;
      if (!wizFiles.includes(name)) W(`wizard/${name} 不是有效的向导文件名（install/upgrade/uninstall/config）`);
      let steps;
      try {
        steps = JSON.parse(readText(p));
      } catch (e) {
        E(`wizard/${name} 不是合法 JSON: ${e.message}`);
        continue;
      }
      if (!Array.isArray(steps)) {
        E(`wizard/${name} 顶层必须是 JSON 数组（步骤列表）`);
        continue;
      }
      steps.forEach((step, si) => {
        if (!step.stepTitle) W(`wizard/${name}[${si}] 缺少 stepTitle`);
        if (!Array.isArray(step.items)) {
          E(`wizard/${name}[${si}].items 必须是数组`);
          return;
        }
        step.items.forEach((item, ii) => {
          if (item.type && !KNOWN_WIZARD_TYPES.has(item.type))
            E(`wizard/${name}[${si}].items[${ii}] 未知字段类型: ${item.type}`);
          if (item.field) {
            if (String(item.field).startsWith('TRIM_')) E(`wizard/${name}[${si}].items[${ii}] 字段名不得使用保留前缀 TRIM_: ${item.field}`);
            if (!String(item.field).startsWith('wizard_')) N(`向导字段 "${item.field}" 建议使用 wizard_ 前缀`);
            if (!item.label && item.type !== 'tips') W(`wizard/${name}[${si}].items[${ii}] 缺少 label`);
            if (String(item.field) === 'wizard_port' && !mf.service_port)
              W(`wizard/${name}[${si}].items[${ii}] 让用户填写端口，但 manifest 没有 service_port：应用不使用端口时（例如只经统一网关访问）向导不应再出现端口`);
          } else if (item.type !== 'tips') {
            E(`wizard/${name}[${si}].items[${ii}] 缺少 field`);
          }
        });
      });
    }
  }

  return { errors, warnings, notes };
}

module.exports = { checkProject, parseManifest, pngSize };
