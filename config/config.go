package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// DNS 实例类型标识（AdguardInstance.Type）。
const (
	ProviderAdguard    = "adguard"
	ProviderTechnitium = "technitium"
	ProviderDnsmasq    = "dnsmasq"
	ProviderSmartDNS   = "smartdns"
	ProviderMosDNS     = "mosdns"
)

// 参与测速的 IP 版本（Config.IPVersion）。
const (
	IPVersionDual = "dual" // IPv4 与 IPv6 一起测速、合并排名
	IPVersion4    = "ipv4" // 仅 IPv4
	IPVersion6    = "ipv6" // 仅 IPv6
)

// 每个域名写入 IP 数量的取值范围（Config.WriteCount）。
const (
	MinWriteCount = 1
	MaxWriteCount = 5
)

// AdguardInstance 描述一个 DNS 实例（支持多实例同步写入，互为备份）。
// 字段名保留 AdguardInstance 以兼容旧配置文件；Type 区分具体产品。
type AdguardInstance struct {
	ID       string `json:"id,omitempty"`   // 实例唯一标识（创建时生成，增删改查的主键；文件型实例没有 URL 可用）
	Name     string `json:"name"`           // 实例名称（自定义，如 "主"、"备"）
	Type     string `json:"type,omitempty"` // 实例类型：adguard（默认）/ technitium / dnsmasq / smartdns / mosdns
	URL      string `json:"url"`            // API 型：例如 http://192.168.1.2:3000；文件型留空
	Username string `json:"username"`       // 用户名
	Password string `json:"password"`       // 密码 / API Token

	// 文件型实例（dnsmasq/smartdns/mosdns）专用：
	RulesFile string `json:"rules_file,omitempty"` // 受管规则文件绝对路径（容器内）
	ReloadCmd string `json:"reload_cmd,omitempty"` // 规则写入后执行的加载命令（可选，如重启服务）

	// 该实例独有的手动重写规则（非 Cloudflare 域名），同步时与最优 IP 重写合并整表下发
	ManualRewrites []ManualRewrite `json:"manual_rewrites,omitempty"`

	// Adopt 仅用于添加请求，表示用户对「接管整张重写表 / 规则文件」的确认方式：
	// ""（未确认，后端发现实例上已有内容时返回 409 让前端弹窗）、
	// "discard"（抛弃现有内容）、"import"（把可解析的现有规则导入自定义重写表）。
	// 入库前由后端清空，不持久化。
	Adopt string `json:"adopt,omitempty"`

	// Adopted 仅文件型实例使用：用户已确认由本工具接管受管规则文件。目标文件已存在且不是
	// 本工具生成时，未确认则拒绝覆盖（避免抹掉 SmartDNS / dnsmasq 的现有配置）。
	Adopted bool `json:"adopted,omitempty"`
}

// NewInstanceID 生成实例的唯一标识：8 位十六进制，足够区分少量实例且便于在 URL 中传递。
func NewInstanceID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// EffectiveType 返回实例类型；旧配置没有 type 字段，视为 AdGuard Home。
func (i AdguardInstance) EffectiveType() string {
	if i.Type == "" {
		return ProviderAdguard
	}
	return i.Type
}

// IsFileBased 判断是否为文件型实例（dnsmasq / SmartDNS / MosDNS）。
func (i AdguardInstance) IsFileBased() bool {
	switch i.EffectiveType() {
	case ProviderDnsmasq, ProviderSmartDNS, ProviderMosDNS:
		return true
	}
	return false
}

// Validate 按实例类型校验必填项，返回第一条错误信息（空串表示通过）。
// API 型实例必须有地址；文件型实例没有地址可填，必须有容器内的绝对路径规则文件。
func (i AdguardInstance) Validate() string {
	switch i.EffectiveType() {
	case ProviderAdguard, ProviderTechnitium:
		if i.URL == "" {
			return "缺少实例地址"
		}
	case ProviderDnsmasq, ProviderSmartDNS, ProviderMosDNS:
		if i.RulesFile == "" {
			return "缺少受管规则文件路径"
		}
		if !filepath.IsAbs(i.RulesFile) {
			return "受管规则文件必须是容器内的绝对路径（以 / 开头）"
		}
	default:
		return "未知的 DNS 实例类型：" + i.Type
	}
	return ""
}

// DomainMeta 描述一个自定义域名的元数据。
type DomainMeta struct {
	Domain    string `json:"domain"`     // 域名
	CreatedAt string `json:"created_at"` // 首次配置时间
	UpdatedAt string `json:"updated_at"` // 最近更新时间
	Wildcard  bool   `json:"wildcard"`   // 包含子域（写入 *.<domain> 通配规则）
}

// ManualRewrite 一条用户手动维护的重写规则（非 Cloudflare 域名）。
// 同步实例时与测速最优 IP 的重写规则合并后整表重发。
type ManualRewrite struct {
	Domain string `json:"domain"` // 重写域名（如 nas.example.com）
	Answer string `json:"answer"` // 解析目标（IP 或域名）
}

// Config 是 cf-dns-select 的全部配置，持久化为 JSON 文件（挂载进容器即可保留）。
// 注意：并发访问由 web.Server 的互斥锁保护，本结构体不内嵌锁（避免拷贝锁问题）。
type Config struct {
	// AdGuardHome 实例列表（全部实例都会被写入相同的重写规则）
	AdguardInstances []AdguardInstance `json:"adguard_instances"`

	// 测速参数（与 CloudflareSpeedTest 参数一一对应）
	IPFile          string  `json:"ip_file"`          // IP 段数据文件（默认 ip.txt）
	Port            int     `json:"port"`             // 测速端口（默认 443）
	Httping         bool    `json:"httping"`          // 是否使用 HTTPing 模式
	CFColo          string  `json:"cfcolo"`           // HTTPing 模式下匹配的地区码，逗号分隔
	MaxDelay        int     `json:"max_delay"`        // 平均延迟上限 ms（0 表示不过滤）
	MinSpeed        float64 `json:"min_speed"`        // 下载速度下限 MB/s（0 表示不过滤）
	TestCount       int     `json:"test_count"`       // 下载测速数量（默认 10）
	PingTimes       int     `json:"ping_times"`       // 延迟测速次数（默认 4）
	Routines        int     `json:"routines"`         // 延迟测速线程数（默认 200）
	TestAll         bool    `json:"test_all"`         // 测速全部 IP（否则每个 /24 随机取一个）
	DisableDownload bool    `json:"disable_download"` // 禁用下载测速
	TestURL         string  `json:"test_url"`         // 测速地址（HTTPing/下载测速共用，留空使用默认地址）

	// 调度配置
	IntervalMinutes int          `json:"interval_minutes"`       // 自动测速间隔（分钟），<=0 表示不自动测速
	RunOnStart      bool         `json:"run_on_start"`           // 启动后立即执行一次测速
	CustomDomains   []string     `json:"custom_domains"`         // 额外要写入 DNS 重写的域名列表（如 openrouter.ai）
	DomainMetas     []DomainMeta `json:"domain_metas,omitempty"` // 域名元数据（与 CustomDomains 一一对应）

	// 写入策略
	WriteCount int    `json:"write_count"`          // 每个域名写入的 IP 数量（1~5），多个 IP 由 DNS 轮询返回
	IPVersion  string `json:"ip_version,omitempty"` // 参与测速的 IP 版本：ipv4 / ipv6 / dual（见 IPVersion* 常量）
	TestIPv6   bool   `json:"test_ipv6"`            // 旧版开关，等价于 ip_version != ipv4；仅为兼容旧配置与旧界面保留

	// 运行状态（持久化便于重启后回显）
	LastResultIP   string   `json:"last_result_ip,omitempty"`
	LastResultIPs  []string `json:"last_result_ips,omitempty"` // 最近一次写入的 IP 集合（重启后据此恢复多 IP 写入）
	LastResultTime string   `json:"last_result_time,omitempty"`
}

var (
	cfgPath = "config.json" // 默认配置文件路径，可通过环境变量 DSA_CONFIG 覆盖
	global  *Config
	gmu     sync.Mutex
)

// resolveCfgPath 返回配置文件路径：DSA_CONFIG 环境变量优先，未设置时用默认路径。
// 每次调用都读取环境变量（开销可忽略）：只在首次调用时读取会把路径固定下来，
// 之后环境变量变化不再生效。
func resolveCfgPath() string {
	if p := os.Getenv("DSA_CONFIG"); p != "" {
		return p
	}
	return cfgPath
}

// Path 返回配置文件路径（启动日志用它定位数据目录）。
func Path() string {
	return resolveCfgPath()
}

// Default 返回一份带合理默认值的配置。
func Default() *Config {
	return &Config{
		IPFile:          "ip.txt",
		Port:            443,
		TestCount:       10,
		PingTimes:       4,
		Routines:        200,
		IntervalMinutes: 60,
		RunOnStart:      false, // 默认不自动跑，避免每次启动都全量测速
		CustomDomains:   []string{"openrouter.ai"},
		WriteCount:      MinWriteCount,
		IPVersion:       IPVersionDual,
		TestIPv6:        true,
	}
}

// Load 从磁盘加载配置；文件不存在时返回默认配置。
func Load() (*Config, error) {
	data, err := os.ReadFile(resolveCfgPath())
	if err != nil {
		if os.IsNotExist(err) {
			return Default(), nil
		}
		return nil, err
	}
	c := Default()
	// ip_version 是新字段：先清掉默认值，旧配置文件里没有它时才能由旧开关 test_ipv6 推导。
	// 否则默认的「双栈」会一直留到归一化那一步，把用户原来的「仅 IPv4」设置盖掉。
	c.IPVersion = ""
	if err := json.Unmarshal(data, c); err != nil {
		return nil, err
	}
	if c.CustomDomains == nil {
		c.CustomDomains = []string{}
	}
	if c.AdguardInstances == nil {
		c.AdguardInstances = []AdguardInstance{}
	}
	c.normalizeLegacyFields()
	return c, nil
}

// normalizeLegacyFields 把旧版本写入的字段补齐为当前语义：
// 旧配置没有 ip_version（只有 test_ipv6 开关）、实例没有 id、只持久化了单个最优 IP。
func (c *Config) normalizeLegacyFields() {
	c.normalizeIPVersion()
	c.ensureInstanceIDs()
	if len(c.LastResultIPs) == 0 && c.LastResultIP != "" {
		c.LastResultIPs = []string{c.LastResultIP}
	}
}

// IsIPVersion 判断是否为合法的 IP 版本取值。
func IsIPVersion(v string) bool {
	switch v {
	case IPVersionDual, IPVersion4, IPVersion6:
		return true
	}
	return false
}

// normalizeIPVersion 让 ip_version 与旧开关 test_ipv6 表达同一含义：
// ip_version 缺省或非法时由旧开关推导（true → dual，false → ipv4），随后把旧开关同步为新字段的取值。
func (c *Config) normalizeIPVersion() {
	if !IsIPVersion(c.IPVersion) {
		if c.TestIPv6 {
			c.IPVersion = IPVersionDual
		} else {
			c.IPVersion = IPVersion4
		}
	}
	c.TestIPv6 = c.IPVersion != IPVersion4
}

// TestsIPv6 判断 IPv6 是否参与测速（仅 IPv6 或双栈）。
func (c *Config) TestsIPv6() bool { return c.IPVersion != IPVersion4 }

// IPv6Only 判断是否为「仅测 IPv6」模式。
func (c *Config) IPv6Only() bool { return c.IPVersion == IPVersion6 }

// EffectiveWriteCount 返回生效的每域名写入 IP 数量（旧配置缺省为 0，按 1 处理）。
func (c *Config) EffectiveWriteCount() int { return clampWriteCount(c.WriteCount) }

// clampWriteCount 把写入数量收敛到允许范围内（小于最小值时取最小值）。
func clampWriteCount(n int) int {
	if n < MinWriteCount {
		return MinWriteCount
	}
	if n > MaxWriteCount {
		return MaxWriteCount
	}
	return n
}

// ensureInstanceIDs 为缺少 id（或 id 重复）的实例生成唯一标识。旧配置升级后首次加载时补齐，
// 之后随下一次 Save 持久化。
func (c *Config) ensureInstanceIDs() {
	seen := make(map[string]bool, len(c.AdguardInstances))
	for i := range c.AdguardInstances {
		if id := c.AdguardInstances[i].ID; id != "" && !seen[id] {
			seen[id] = true
			continue
		}
		id := NewInstanceID()
		for seen[id] {
			id = NewInstanceID()
		}
		seen[id] = true
		c.AdguardInstances[i].ID = id
	}
}

// Save 将当前配置写回磁盘（原子写入）。
func (c *Config) Save() error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(resolveCfgPath())
	tmp, err := os.CreateTemp(dir, ".cfs-config-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	// fsync 保证数据落盘后再 rename，极端断电场景不丢配置
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, resolveCfgPath()); err != nil {
		return err
	}
	// 同步目录项，确保 rename 本身也持久化
	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		dirFile.Close()
	}
	return nil
}

// SetGlobal 设置全局单例（main 启动时调用一次）。
func SetGlobal(c *Config) {
	gmu.Lock()
	defer gmu.Unlock()
	global = c
}

// Global 获取全局单例。
func Global() *Config {
	gmu.Lock()
	defer gmu.Unlock()
	return global
}

// Clone 返回配置的深拷贝快照。
func (c *Config) Clone() Config {
	cp := *c
	cp.CustomDomains = append([]string(nil), c.CustomDomains...)
	cp.AdguardInstances = append([]AdguardInstance(nil), c.AdguardInstances...)
	for i := range cp.AdguardInstances {
		cp.AdguardInstances[i].ManualRewrites = append([]ManualRewrite(nil), cp.AdguardInstances[i].ManualRewrites...)
	}
	cp.DomainMetas = append([]DomainMeta(nil), c.DomainMetas...)
	cp.LastResultIPs = append([]string(nil), c.LastResultIPs...)
	return cp
}

// SyncDomainMeta 使 DomainMetas 与 CustomDomains 保持一致：
// 新增的域名补上 CreatedAt；被删除的域名移除元数据；已存在的保留原时间戳。
// now 由调用方传入以便测试。
func (c *Config) SyncDomainMeta(now time.Time) {
	nowStr := now.Format("2006-01-02 15:04:05")
	byName := make(map[string]DomainMeta, len(c.DomainMetas))
	for _, m := range c.DomainMetas {
		byName[m.Domain] = m
	}
	newMetas := make([]DomainMeta, 0, len(c.CustomDomains))
	for _, d := range c.CustomDomains {
		if m, ok := byName[d]; ok {
			m.UpdatedAt = nowStr // 已存在：仅刷新 UpdatedAt
			newMetas = append(newMetas, m)
		} else {
			// 新域名：Created 与 Updated 相同；迁移场景下保留旧行为
			newMetas = append(newMetas, DomainMeta{Domain: d, CreatedAt: nowStr, UpdatedAt: nowStr})
		}
	}
	c.DomainMetas = newMetas
}

// SetDomainWildcard 设置某域名的「包含子域」标志；无记录则新增元数据。
// 统一存储规范：CustomDomains 只存裸域名，通配状态始终记录在 DomainMetas。
func (c *Config) SetDomainWildcard(domain string, wildcard bool) {
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	for i := range c.DomainMetas {
		if c.DomainMetas[i].Domain == domain {
			c.DomainMetas[i].Wildcard = wildcard
			c.DomainMetas[i].UpdatedAt = nowStr
			return
		}
	}
	c.DomainMetas = append(c.DomainMetas, DomainMeta{
		Domain:    domain,
		CreatedAt: nowStr,
		UpdatedAt: nowStr,
		Wildcard:  wildcard,
	})
}

const maskValue = "********"

// Sanitized 返回脱敏后的快照：所有 AdGuard 密码替换为掩码（用于 API 回显）。
func (c *Config) Sanitized() Config {
	cp := c.Clone()
	for i := range cp.AdguardInstances {
		if cp.AdguardInstances[i].Password != "" {
			cp.AdguardInstances[i].Password = maskValue
		}
	}
	return cp
}

// ApplyUpdateFields 仅应用请求中显式出现的字段（present[field]=true），
// 未提交的字段保留旧值。彻底解决「保存某个面板会把其他面板的开关/参数重置」
// 的问题（如保存测速参数时误关 IPv6 开关）。
func (c *Config) ApplyUpdateFields(in Config, present map[string]bool) {
	c.applyUpdate(in, present)
}

// applyUpdate 仅应用 present 中标记的字段。
func (c *Config) applyUpdate(in Config, present map[string]bool) {
	old := c.Clone()
	apply := func(field string) bool {
		return present[field]
	}

	if apply("adguard_instances") {
		// nil 表示本次提交未包含实例数据，保留旧值
		if in.AdguardInstances != nil {
			c.AdguardInstances = in.AdguardInstances
		}
		// 多实例密码处理：空 / 掩码 → 保留旧值；按 id（及名称 + 地址）匹配旧实例
		for i := range c.AdguardInstances {
			inst := &c.AdguardInstances[i]
			if inst.Password == "" || inst.Password == maskValue {
				inst.Password = old.findPassword(inst.ID, inst.Name, inst.URL)
			}
		}
		c.ensureInstanceIDs()
	}
	if apply("ip_file") {
		c.IPFile = in.IPFile
		if c.IPFile == "" {
			c.IPFile = "ip.txt"
		}
	}
	if apply("port") {
		c.Port = in.Port
		if c.Port <= 0 {
			c.Port = 443
		}
	}
	if apply("httping") {
		c.Httping = in.Httping
	}
	if apply("cfcolo") {
		c.CFColo = in.CFColo
	}
	if apply("max_delay") {
		c.MaxDelay = in.MaxDelay
	}
	if apply("min_speed") {
		c.MinSpeed = in.MinSpeed
	}
	if apply("test_count") {
		c.TestCount = in.TestCount
		if c.TestCount <= 0 {
			c.TestCount = 10
		}
	}
	if apply("ping_times") {
		c.PingTimes = in.PingTimes
		if c.PingTimes <= 0 {
			c.PingTimes = 4
		}
	}
	if apply("routines") {
		c.Routines = in.Routines
		if c.Routines <= 0 {
			c.Routines = 200
		}
	}
	if apply("test_all") {
		c.TestAll = in.TestAll
	}
	if apply("disable_download") {
		c.DisableDownload = in.DisableDownload
	}
	if apply("test_url") {
		c.TestURL = in.TestURL
	}
	if apply("interval_minutes") {
		c.IntervalMinutes = in.IntervalMinutes
	}
	if apply("run_on_start") {
		c.RunOnStart = in.RunOnStart
	}
	if apply("write_count") {
		// 落盘前就收敛到范围内，避免界面显示的数值与实际生效的不一致
		c.WriteCount = clampWriteCount(in.WriteCount)
	}
	if apply("ip_version") || apply("test_ipv6") {
		// 新字段 ip_version 优先；旧界面只提交 test_ipv6 时据此推导
		switch {
		case apply("ip_version") && IsIPVersion(in.IPVersion):
			c.IPVersion = in.IPVersion
		case apply("test_ipv6"):
			if in.TestIPv6 {
				c.IPVersion = IPVersionDual
			} else {
				c.IPVersion = IPVersion4
			}
		}
		c.normalizeIPVersion()
	}
	if apply("custom_domains") {
		// nil 表示本次提交未包含域名数据，保留旧值；显式 [] 表示清空
		if in.CustomDomains != nil {
			c.CustomDomains = in.CustomDomains
		}
	}
	if apply("domain_metas") {
		if in.DomainMetas != nil {
			c.DomainMetas = in.DomainMetas
		}
	}
	// 运行状态字段由内部管理，不接受外部提交，始终保留
	c.LastResultIP = old.LastResultIP
	c.LastResultIPs = old.LastResultIPs
	c.LastResultTime = old.LastResultTime
}

// findPassword 按 id 查找旧实例的密码；未带 id 时退回按名称 + 地址匹配。
func (c *Config) findPassword(id, name, url string) string {
	if id != "" {
		for _, inst := range c.AdguardInstances {
			if inst.ID == id {
				return inst.Password
			}
		}
	}
	for _, inst := range c.AdguardInstances {
		if url != "" && inst.URL == url && (name == "" || inst.Name == name) {
			return inst.Password
		}
	}
	return ""
}
