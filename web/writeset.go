package web

import (
	"github.com/neon9809/cf-dns-select/speedtest"
)

// writeCount 返回当前配置的每域名写入 IP 数量。
func (s *Server) writeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.EffectiveWriteCount()
}

// usableResults 返回可用于写入的测速结果，保持排名顺序。
// 做过域名校验时只有通过校验的 IP 可用；没做过校验（Served 为空）时全部可用。
func usableResults(results []speedtest.Result) []speedtest.Result {
	out := make([]speedtest.Result, 0, len(results))
	for _, r := range results {
		if r.Served == nil || *r.Served {
			out = append(out, r)
		}
	}
	return out
}

// usableIPs 从结果列表取出前 n 个可用 IP。
func usableIPs(results []speedtest.Result, n int) []string {
	ips := make([]string, 0, n)
	for _, r := range results {
		if len(ips) >= n {
			break
		}
		if r.Served == nil || *r.Served {
			ips = append(ips, r.IP)
		}
	}
	return ips
}

// ipsToWrite 返回此刻应写入实例的 IP 列表（按优先级排序，可能为空）：
//   - 守护协程已接管时：它维护的生效集合（故障替换后的结果）；
//   - 尚未接管：测速结果中可用的前 N 名；
//   - 重启后内存里没有任何结果：回退到上次成功写入时持久化的集合。
func (s *Server) ipsToWrite() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.activeIPs) > 0 {
		return append([]string(nil), s.activeIPs...)
	}
	if ips := usableIPs(s.status.Results, s.cfg.EffectiveWriteCount()); len(ips) > 0 {
		return ips
	}
	return append([]string(nil), s.cfg.LastResultIPs...)
}

// knownEdgeIP 返回一个已知的 Cloudflare 节点 IP（当前最优 / 最近写入的 IP）；没有时返回空串。
func (s *Server) knownEdgeIP() string {
	if ips := s.ipsToWrite(); len(ips) > 0 {
		return ips[0]
	}
	return ""
}

// containsString 判断列表中是否含有该值。
func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
