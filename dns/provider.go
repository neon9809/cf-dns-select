package dns

import "github.com/neon9809/cf-dns-select/config"

// RewriteEntry 一条重写记录（域名 → 解析目标）。
type RewriteEntry struct {
	Domain  string `json:"domain"`
	Answer  string `json:"answer"`
	Enabled bool   `json:"enabled"`
}

// SyncStats 记录一次 ReplaceRewrites 的操作统计。
type SyncStats struct {
	Written int // 新增或更新的条目数
	Removed int // 清理的条目数
}

// Provider 是一个 DNS 实例的统一操作接口。
// want 的语义为「期望的完整重写集合」：domain → 允许的 answer 集合
// （空集合表示该域名不应存在任何记录）。一个域名可以有多个 answer（多 IP 写入）。
type Provider interface {
	// Name 返回 provider 类型标识（adguard / technitium / dnsmasq / smartdns / mosdns）。
	Name() string
	// TestConnection 测试实例可达性/可用性。
	TestConnection() error
	// ListRewrites 列出当前生效的重写记录（文件型为受管文件内容）。
	ListRewrites() ([]RewriteEntry, error)
	// NeedsAdoption 报告实例上是否存在需要用户确认处置的现有内容：
	// API 型为已有的重写记录；文件型为「已存在、非空且不是本工具生成」的目标文件。
	// 返回的 entries 供前端展示现有规则（文件型只含可解析的规则条目）。
	NeedsAdoption() (bool, []RewriteEntry, error)
	// ReplaceRewrites 把重写状态收敛到期望集合（API 型为差集收敛或清空重发，
	// 文件型为重写受管文件并触发加载）。
	ReplaceRewrites(want map[string]map[string]bool) (SyncStats, error)
}

// DomainAware 需要域名上下文的 Provider：重写记录分散在各域名自己的位置上（如 Technitium
// 每个域名对应一个 zone），不知道名字就无法（或不必要）扫描整个实例。
// 实现它的 Provider，查询与接管检测都按给定的名字精确进行；ListRewrites / NeedsAdoption 不再使用。
type DomainAware interface {
	// ListRewritesFor 列出给定名字上的重写记录。
	ListRewritesFor(names []string) ([]RewriteEntry, error)
	// NeedsAdoptionFor 检查给定名字上是否有需要用户确认处置的现有记录。
	NeedsAdoptionFor(names []string) (bool, []RewriteEntry, error)
}

// New 按 provider 类型构造对应客户端。inst.Type 决定具体实现。
func New(inst config.AdguardInstance) (Provider, error) {
	switch inst.EffectiveType() {
	case config.ProviderAdguard:
		return NewAdGuard(inst), nil
	case config.ProviderTechnitium:
		return NewTechnitium(inst), nil
	case config.ProviderDnsmasq:
		return NewFileBased(inst, config.ProviderDnsmasq, fileFormatHosts), nil
	case config.ProviderSmartDNS:
		return NewFileBased(inst, config.ProviderSmartDNS, fileFormatSmartDNS), nil
	case config.ProviderMosDNS:
		return NewFileBased(inst, config.ProviderMosDNS, fileFormatMosDNSHosts), nil
	default:
		return nil, ErrUnknownProvider
	}
}
