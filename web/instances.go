package web

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/neon9809/cf-dns-select/config"
	"github.com/neon9809/cf-dns-select/dns"
)

// sameInstance 判断两个实例是否为同一个：有 id 按 id；升级前的内存数据或测试数据可能还没有 id，
// 此时退回按名称 + 地址比较。
func sameInstance(a, b config.AdguardInstance) bool {
	if a.ID != "" || b.ID != "" {
		return a.ID == b.ID
	}
	return a.Name == b.Name && a.URL == b.URL
}

// instanceRef 是请求里用于定位实例的参数：优先用 id；url 仅用于兼容升级后尚未刷新的旧界面
// （文件型实例没有地址，靠 url 也无法区分它们）。
type instanceRef struct {
	ID  string
	URL string
}

func (s *Server) instanceRef(r *http.Request) instanceRef {
	return instanceRef{
		ID:  strings.TrimSpace(r.URL.Query().Get("id")),
		URL: strings.TrimRight(strings.TrimSpace(r.URL.Query().Get("url")), "/"),
	}
}

// isZero 表示请求未带任何定位参数（如「同步全部实例」）。
func (ref instanceRef) isZero() bool { return ref.ID == "" && ref.URL == "" }

// matches 判断 ref 是否指向实例 inst。
func (ref instanceRef) matches(inst config.AdguardInstance) bool {
	if ref.ID != "" {
		return inst.ID == ref.ID
	}
	return ref.URL != "" && inst.URL == ref.URL
}

// indexInstanceLocked 按 id（或旧式 url）定位实例下标，找不到返回 -1。调用方需持有 s.mu。
func (s *Server) indexInstanceLocked(id, url string) int {
	for i := range s.cfg.AdguardInstances {
		inst := &s.cfg.AdguardInstances[i]
		if id != "" && inst.ID == id {
			return i
		}
		if id == "" && url != "" && inst.URL == url {
			return i
		}
	}
	return -1
}

// duplicateInstanceLocked 返回与新实例冲突的提示（空串表示无冲突）。调用方需持有 s.mu。
// API 型按地址查重（同一地址即同一实例）；文件型按规则文件查重——它们没有地址，
// 且两个实例共用一个规则文件会互相覆盖。
func (s *Server) duplicateInstanceLocked(in config.AdguardInstance) string {
	for _, inst := range s.cfg.AdguardInstances {
		switch {
		case sameInstance(inst, in):
			return "该实例已存在"
		case in.URL != "" && inst.URL == in.URL:
			return "该地址的实例已存在"
		case in.IsFileBased() && inst.IsFileBased() && inst.RulesFile == in.RulesFile:
			return fmt.Sprintf("该规则文件已被实例「%s」使用", inst.Name)
		}
	}
	return ""
}

// namesForInstance 返回要在该实例上查询的名字：托管域名的各种形式（裸域名与 *. 形式），
// 加上该实例自己的自定义重写。按名字定位记录的 Provider（见 dns.DomainAware）用它。
func (s *Server) namesForInstance(inst config.AdguardInstance) []string {
	s.mu.Lock()
	forms := s.expandDomains(s.cfg.CustomDomains, s.cfg.DomainMetas)
	s.mu.Unlock()

	names := make([]string, 0, 2*len(forms)+len(inst.ManualRewrites))
	seen := make(map[string]bool, cap(names))
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	for _, d := range forms {
		add(d)
		add(strings.TrimPrefix(d, "*."))
	}
	for _, m := range inst.ManualRewrites {
		add(m.Domain)
	}
	return names
}

// listRewrites 列出实例当前的重写记录；记录按名字分布的 Provider 走 DomainAware。
func (s *Server) listRewrites(inst config.AdguardInstance, c dns.Provider) ([]dns.RewriteEntry, error) {
	if da, ok := c.(dns.DomainAware); ok {
		return da.ListRewritesFor(s.namesForInstance(inst))
	}
	return c.ListRewrites()
}

// needsAdoption 检查添加实例是否会改动实例上已有的内容；记录按名字分布的 Provider 走 DomainAware。
func (s *Server) needsAdoption(inst config.AdguardInstance, c dns.Provider) (bool, []dns.RewriteEntry, error) {
	if da, ok := c.(dns.DomainAware); ok {
		return da.NeedsAdoptionFor(s.namesForInstance(inst))
	}
	return c.NeedsAdoption()
}

// adoptionMessage 生成 409 的提示文案：AdGuard 是整表接管，文件型是覆盖整个规则文件，
// Technitium 是替换托管名字上的现有地址记录。
func adoptionMessage(in config.AdguardInstance, list []dns.RewriteEntry) string {
	switch {
	case in.IsFileBased():
		msg := fmt.Sprintf("规则文件 %s 已有内容且不是由本工具生成，添加后本工具将接管并覆盖该文件", in.RulesFile)
		if n := len(list); n > 0 {
			msg += fmt.Sprintf("（其中 %d 条地址规则可导入）", n)
		}
		return msg + "。覆盖前会自动保留一份 .cf-dns-select.bak 备份，请确认处置方式"
	case in.EffectiveType() == config.ProviderTechnitium:
		return fmt.Sprintf("这些名字在 Technitium 上已有 %d 条不是本工具创建的地址记录，添加后它们将被替换为测速选出的 IP，请确认是否继续", len(list))
	}
	return fmt.Sprintf("该实例上已有 %d 条重写规则，本工具添加后将接管整张重写表，请确认处置方式", len(list))
}
