package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// AdguardInstance 描述一个 AdGuard Home 实例（支持多实例同步写入，互为备份）。
type AdguardInstance struct {
	Name     string `json:"name"`     // 实例名称（自定义，如 "主"、"备"）
	URL      string `json:"url"`      // 例如 http://192.168.1.2:3000
	Username string `json:"username"` // 用户名
	Password string `json:"password"` // 密码
}

// Config 是 cf-dns-select 的全部配置，持久化为 JSON 文件（挂载进容器即可保留）。
// 注意：并发访问由 web.Server 的互斥锁保护，本结构体不内嵌锁（避免拷贝锁问题）。
type Config struct {
	// AdGuardHome 实例列表（全部实例都会被写入相同的重写规则）
	AdguardInstances []AdguardInstance `json:"adguard_instances"`
	RewriteDomain    string            `json:"rewrite_domain"` // DNS 重写域名（支持通配符，如 *.example.com）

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

	// 调度配置
	IntervalMinutes int      `json:"interval_minutes"` // 自动测速间隔（分钟），<=0 表示不自动测速
	RunOnStart      bool     `json:"run_on_start"`     // 启动后立即执行一次测速
	CustomDomains   []string `json:"custom_domains"`   // 额外要写入 DNS 重写的域名列表（如 openrouter.ai）

	// 运行状态（持久化便于重启后回显）
	LastResultIP   string `json:"last_result_ip,omitempty"`
	LastResultTime string `json:"last_result_time,omitempty"`
}

var (
	cfgPath     = "config.json" // 默认配置文件路径，可通过环境变量 DSA_CONFIG 覆盖
	cfgPathOnce sync.Once
	global      *Config
	gmu         sync.Mutex
)

// resolveCfgPath 返回配置文件路径（首次调用时读取 DSA_CONFIG 环境变量）。
func resolveCfgPath() string {
	cfgPathOnce.Do(func() {
		if p := os.Getenv("DSA_CONFIG"); p != "" {
			cfgPath = p
		}
	})
	return cfgPath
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
		RunOnStart:      true,
		RewriteDomain:   "*.openai.com",
		CustomDomains:   []string{"openrouter.ai"},
	}
}

// Load 从磁盘加载配置；文件不存在时返回默认配置。
func Load() (*Config, error) {
	c := Default()
	data, err := os.ReadFile(resolveCfgPath())
	if err != nil {
		if os.IsNotExist(err) {
			return c, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(data, c); err != nil {
		return nil, err
	}
	if c.CustomDomains == nil {
		c.CustomDomains = []string{}
	}
	if c.AdguardInstances == nil {
		c.AdguardInstances = []AdguardInstance{}
	}
	return c, nil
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
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, resolveCfgPath())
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
	return cp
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

// ApplyUpdate 用用户提交的配置更新当前配置：
//   - 恢复运行状态字段；
//   - 对零值字段回填默认值；
//   - 密码为空或为掩码时保留旧密码（"不修改"语义）。
func (c *Config) ApplyUpdate(in Config) {
	old := c.Clone()

	in.LastResultIP = old.LastResultIP
	in.LastResultTime = old.LastResultTime

	if in.IPFile == "" {
		in.IPFile = "ip.txt"
	}
	if in.Port <= 0 {
		in.Port = 443
	}
	if in.TestCount <= 0 {
		in.TestCount = 10
	}
	if in.PingTimes <= 0 {
		in.PingTimes = 4
	}
	if in.Routines <= 0 {
		in.Routines = 200
	}
	if in.CustomDomains == nil {
		in.CustomDomains = []string{}
	}
	// 实例列表为 nil 表示本次提交未包含实例数据（如 Dashboard 保存常规设置时），
	// 保留旧值；删除实例必须走专门的 DELETE /api/instances 接口。
	if in.AdguardInstances == nil {
		in.AdguardInstances = old.AdguardInstances
	}

	// 多实例密码处理：空 / 掩码 → 保留旧值；按 URL（及名称）匹配旧实例
	for i := range in.AdguardInstances {
		inst := &in.AdguardInstances[i]
		if inst.Password == "" || inst.Password == maskValue {
			inst.Password = old.findPassword(inst.Name, inst.URL)
		}
	}

	*c = in
}

// findPassword 按 url/name 查找旧实例的密码。
func (c *Config) findPassword(name, url string) string {
	for _, inst := range c.AdguardInstances {
		if inst.URL == url && (name == "" || inst.Name == name) {
			return inst.Password
		}
	}
	return ""
}
