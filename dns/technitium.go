package dns

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/neon9809/cf-dns-select/config"
)

// managedRecordComment 本工具写入的 Technitium 记录的注释标记，用于与用户自己的记录区分。
const managedRecordComment = "cf-dns-select"

// thisServerForwarder zones/create 的 forwarder 特殊值：zone 里没有记录覆盖的名字
// 交由本服务器照常解析。
const thisServerForwarder = "this-server"

// technitiumClient Technitium DNS Server 的 Provider 实现。在线管理型：HTTP API 增删记录，动态生效。
//
// Technitium 没有「DNS 重写」接口。要覆盖一个域名的解析结果、又不能影响它下面的其他名字，
// 用的是官方文档 zones/create 里说明的办法：为该域名建一个 Conditional Forwarder zone，
// forwarder 指定为特殊值 this-server——zone 里的记录用于覆盖应答，其余名字照常由本服务器解析。
// （旧版本把域名改写成 openrouter-ai 这样的名字记在一个固定 zone 里，客户端解析 openrouter.ai
// 根本用不上那条记录，实际不起作用。）
//
// 名字 → 记录的落点：
//   - 服务器上已有 zone 是该名字本身或它的上级域名：直接在这个 zone 里加记录（用户自己的 zone）；
//   - 否则新建一个与名字同名的 this-server 条件转发 zone。
//
// 每个名字只维护 A / AAAA 记录：缺的补上、多的删掉；本工具写的记录带注释标记。
// 名字上已有不是本工具写的地址记录时，未经用户确认（Adopted）不改动，直接报错。
//
// 接口参数与响应结构以官方 APIDOCS.md 为准（全部为 GET + query 参数）：
//   - zones/list                                                 → response.zones[].{name,type,internal,disabled}
//   - zones/create?zone=&type=Forwarder&initializeForwarder=true&forwarder=this-server&dnssecValidation=false
//   - zones/records/get?domain=&zone=&listZone=true              → response.records[].{name,type,disabled,comments,rData.ipAddress,rData.forwarder}
//   - zones/records/add?domain=&zone=&type=A|AAAA&ipAddress=&ttl=&comments=（overwrite 缺省为 false：并入已有记录集）
//   - zones/records/delete?domain=&zone=&type=A|AAAA&ipAddress=
type technitiumClient struct {
	url     string
	token   string
	adopted bool // 用户已确认替换该实例上不是本工具创建的同名地址记录
	http    *http.Client
}

// NewTechnitium 创建 Technitium DNS provider。inst.URL 形如 http://192.168.1.2:5380，
// inst.Password 存放 API Token。旧版本允许在地址后用 ?zone=xxx 指定承载记录的 zone，
// 现在记录按域名落到各自的 zone，该参数已无意义，出现时忽略。
func NewTechnitium(inst config.AdguardInstance) Provider {
	u := normalizeAPIURL(inst.URL)
	if i := strings.Index(u, "?"); i >= 0 {
		u = u[:i]
	}
	return &technitiumClient{
		url:     u,
		token:   inst.Password,
		adopted: inst.Adopted,
		http:    &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *technitiumClient) Name() string { return "technitium" }

func (c *technitiumClient) TestConnection() error {
	_, err := c.zones()
	return err
}

// tZone zones/list 返回的一个 zone。
type tZone struct {
	Name     string `json:"name"`
	Type     string `json:"type"` // Primary / Secondary / Stub / Forwarder / ...
	Internal bool   `json:"internal"`
	Disabled bool   `json:"disabled"`
}

// tRecord zones/records/get 返回的一条记录（只取本工具用到的字段）。
type tRecord struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Disabled bool   `json:"disabled"`
	Comments string `json:"comments"`
	RData    struct {
		IPAddress string `json:"ipAddress"` // A / AAAA
		Forwarder string `json:"forwarder"` // FWD
	} `json:"rData"`
}

// api 调用 Technitium HTTP API（全部为 GET + query 参数）。
func (c *technitiumClient) api(path string, params map[string]string) (map[string]any, error) {
	req, err := http.NewRequest(http.MethodGet, c.url+path, nil)
	if err != nil {
		return nil, err
	}
	q := req.URL.Query()
	q.Set("token", c.token)
	for k, v := range params {
		q.Set(k, v)
	}
	req.URL.RawQuery = q.Encode()

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("technitium 响应解析失败 (HTTP %d): %w", resp.StatusCode, err)
	}
	if status, _ := out["status"].(string); status != "ok" {
		return out, &APIError{Method: http.MethodGet, Path: path, StatusCode: resp.StatusCode, Body: fmt.Sprint(out["errorMessage"])}
	}
	return out, nil
}

// zones 列出服务器上的全部 zone。
func (c *technitiumClient) zones() ([]tZone, error) {
	out, err := c.api("/api/zones/list", nil)
	if err != nil {
		return nil, err
	}
	// 不带分页参数时，response 可能是数组，也可能是带 zones 字段的对象，两种都兼容
	data, _ := json.Marshal(out["response"])
	var list []tZone
	if len(data) > 0 && data[0] == '[' {
		_ = json.Unmarshal(data, &list)
	} else {
		var page struct {
			Zones []tZone `json:"zones"`
		}
		_ = json.Unmarshal(data, &page)
		list = page.Zones
	}
	return list, nil
}

// dnsName 统一域名的比较写法：小写、去掉末尾的点。
func dnsName(s string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
}

// dedupeNames 去重（不分大小写）并按字典序排序。
func dedupeNames(names []string) []string {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" || seen[dnsName(n)] {
			continue
		}
		seen[dnsName(n)] = true
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// findZone 在 zones 里找承载 name 的现有 zone：name 本身或它的上级域名中最长的一个。
// 服务器内置的 zone（localhost、反向解析等）不参与匹配。
func findZone(zones []tZone, name string) (tZone, bool) {
	name = dnsName(name)
	var best tZone
	for _, z := range zones {
		zn := dnsName(z.Name)
		if z.Internal || zn == "" || (name != zn && !strings.HasSuffix(name, "."+zn)) {
			continue
		}
		if best.Name == "" || len(zn) > len(dnsName(best.Name)) {
			best = z
		}
	}
	return best, best.Name != ""
}

// ensureZone 返回承载 name 的 zone：有现成的（名字本身或上级域名的 zone）就直接用，
// 否则新建一个与名字同名的 this-server 条件转发 zone。新建的 zone 会记到 zones 里供后面的名字复用。
func (c *technitiumClient) ensureZone(name string, zones *[]tZone) (tZone, error) {
	if z, ok := findZone(*zones, name); ok {
		if z.Disabled {
			// 被停用的 zone 不会应答，记录写进去也不生效
			if _, err := c.api("/api/zones/enable", map[string]string{"zone": z.Name}); err != nil {
				return z, err
			}
			z.Disabled = false
		}
		return z, nil
	}
	zoneName := strings.TrimPrefix(name, "*.")
	if _, err := c.api("/api/zones/create", map[string]string{
		"zone":                zoneName,
		"type":                "Forwarder",
		"initializeForwarder": "true",
		"forwarder":           thisServerForwarder,
		"dnssecValidation":    "false",
	}); err != nil {
		return tZone{}, err
	}
	z := tZone{Name: zoneName, Type: "Forwarder"}
	*zones = append(*zones, z)
	return z, nil
}

// zoneRecords 列出 zone 内的全部记录。
func (c *technitiumClient) zoneRecords(zone string) ([]tRecord, error) {
	out, err := c.api("/api/zones/records/get", map[string]string{
		"domain":   zone,
		"zone":     zone,
		"listZone": "true",
	})
	if err != nil {
		return nil, err
	}
	data, _ := json.Marshal(out["response"])
	var resp struct {
		Records []tRecord `json:"records"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("technitium 响应解析失败: %w", err)
	}
	return resp.Records, nil
}

// isAddressRecordAt 判断记录是否为落在名字 name 上的地址记录（A / AAAA）。
func isAddressRecordAt(r tRecord, name string) bool {
	return (r.Type == "A" || r.Type == "AAAA") && r.RData.IPAddress != "" && dnsName(r.Name) == dnsName(name)
}

// ours 判断一条记录是否由本工具写入。
func ours(r tRecord) bool {
	return strings.Contains(r.Comments, managedRecordComment)
}

// isOverrideZone 判断 zone 是否为「条件转发到本服务器」的覆盖 zone（本工具建的那种）。
func isOverrideZone(zone tZone, records []tRecord) bool {
	if zone.Type != "Forwarder" {
		return false
	}
	for _, r := range records {
		if r.Type == "FWD" && strings.EqualFold(r.RData.Forwarder, thisServerForwarder) {
			return true
		}
	}
	return false
}

// hasOtherRecords 判断 zone 里除了 SOA / NS / FWD 之外是否还有没被删除的记录。
func hasOtherRecords(records []tRecord, removed []bool) bool {
	for i, r := range records {
		if removed[i] || r.Type == "SOA" || r.Type == "NS" || r.Type == "FWD" {
			continue
		}
		return true
	}
	return false
}

// recordType 按地址族选择记录类型：IPv4 → A，IPv6 → AAAA。
func recordType(ip string) string {
	if parsed := net.ParseIP(ip); parsed != nil && parsed.To4() == nil {
		return "AAAA"
	}
	return "A"
}

func (c *technitiumClient) addRecord(zone, name, ip string) error {
	_, err := c.api("/api/zones/records/add", map[string]string{
		"domain": name, "zone": zone, "type": recordType(ip), "ipAddress": ip,
		"ttl": "60", "comments": managedRecordComment,
	})
	return err
}

func (c *technitiumClient) deleteRecord(zone, name, ip string) error {
	_, err := c.api("/api/zones/records/delete", map[string]string{
		"domain": name, "zone": zone, "type": recordType(ip), "ipAddress": ip,
	})
	return err
}

// namedRecord 一条落在某个名字上的地址记录。
type namedRecord struct {
	name string
	rec  tRecord
}

// recordsAt 返回给定名字上的全部地址记录（本工具写的与用户自己的都包含）。
// 名字上没有可承载的 zone（zone 不存在）时视为没有记录。
func (c *technitiumClient) recordsAt(names []string) ([]namedRecord, error) {
	zones, err := c.zones()
	if err != nil {
		return nil, err
	}
	cache := map[string][]tRecord{}
	var out []namedRecord
	for _, name := range dedupeNames(names) {
		z, ok := findZone(zones, name)
		if !ok {
			continue
		}
		records, hit := cache[z.Name]
		if !hit {
			if records, err = c.zoneRecords(z.Name); err != nil {
				return nil, fmt.Errorf("读取 zone %s 的记录失败: %w", z.Name, err)
			}
			cache[z.Name] = records
		}
		for _, r := range records {
			if isAddressRecordAt(r, name) {
				out = append(out, namedRecord{name: name, rec: r})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].name != out[j].name {
			return out[i].name < out[j].name
		}
		return out[i].rec.RData.IPAddress < out[j].rec.RData.IPAddress
	})
	return out, nil
}

// ListRewritesFor 列出给定名字上的地址记录（本工具写的与用户自己的都列出）。
func (c *technitiumClient) ListRewritesFor(names []string) ([]RewriteEntry, error) {
	found, err := c.recordsAt(names)
	if err != nil {
		return nil, err
	}
	entries := make([]RewriteEntry, 0, len(found))
	for _, nr := range found {
		entries = append(entries, RewriteEntry{Domain: nr.name, Answer: nr.rec.RData.IPAddress, Enabled: !nr.rec.Disabled})
	}
	return entries, nil
}

// ListRewrites 不带名字无法定位记录：Technitium 的重写记录分布在各域名对应的 zone 里，
// 调用方应使用 DomainAware 的 ListRewritesFor。
func (c *technitiumClient) ListRewrites() ([]RewriteEntry, error) {
	return nil, fmt.Errorf("technitium 需要知道要查询的域名（ListRewritesFor）")
}

// NeedsAdoption 不带名字无法检查，调用方应使用 DomainAware 的 NeedsAdoptionFor。
func (c *technitiumClient) NeedsAdoption() (bool, []RewriteEntry, error) {
	return false, nil, nil
}

// NeedsAdoptionFor 检查给定名字上是否已有不是本工具创建的地址记录：有则添加实例前需要用户确认
// （确认后这些记录会被替换为测速选出的 IP）。已停用的记录不参与解析，不算。
func (c *technitiumClient) NeedsAdoptionFor(names []string) (bool, []RewriteEntry, error) {
	found, err := c.recordsAt(names)
	if err != nil {
		return false, nil, err
	}
	var foreign []RewriteEntry
	for _, nr := range found {
		if !ours(nr.rec) && !nr.rec.Disabled {
			foreign = append(foreign, RewriteEntry{Domain: nr.name, Answer: nr.rec.RData.IPAddress, Enabled: true})
		}
	}
	return len(foreign) > 0, foreign, nil
}

// ReplaceRewrites 把 want 中每个名字上的地址记录收敛到期望的 IP 集合
// （同一名字可有多条 A / AAAA 记录：多 IP 写入、IPv6 结果）；期望为空的名字删掉本工具写的记录。
// 不在 want 里的名字一律不碰——zone 往往还承载着用户自己的其他记录。
func (c *technitiumClient) ReplaceRewrites(want map[string]map[string]bool) (SyncStats, error) {
	var stats SyncStats

	zones, err := c.zones()
	if err != nil {
		return stats, fmt.Errorf("获取 zone 列表失败: %w", err)
	}

	for _, name := range sortedDomains(want) {
		desired := want[name]
		if _, ok := findZone(zones, name); !ok && len(desired) == 0 {
			continue // 没有可承载的 zone 也没有记录要写：不用为它新建 zone
		}
		zone, err := c.ensureZone(name, &zones)
		if err != nil {
			return stats, fmt.Errorf("准备 zone 失败 (%s): %w", name, err)
		}
		records, err := c.zoneRecords(zone.Name)
		if err != nil {
			return stats, fmt.Errorf("读取 zone %s 的记录失败: %w", zone.Name, err)
		}

		// 名字上已有不是本工具写的地址记录：未经确认不动它们，而与它们并存会让解析结果不确定，所以拒绝写入
		if !c.adopted {
			var foreign []string
			for _, r := range records {
				if isAddressRecordAt(r, name) && !ours(r) && !r.Disabled {
					foreign = append(foreign, r.RData.IPAddress)
				}
			}
			if len(foreign) > 0 {
				return stats, fmt.Errorf("%s 上已有不是本工具创建的地址记录（%s），未改动；请重新添加该实例并确认接管",
					name, strings.Join(foreign, ", "))
			}
		}

		removed := make([]bool, len(records))
		kept := make(map[string]bool, len(desired))
		for i, r := range records {
			if !isAddressRecordAt(r, name) {
				continue
			}
			if !ours(r) && !c.adopted {
				continue // 不是本工具写的记录（这里只可能是已停用的），不动
			}
			// 本工具写的、仍被需要的启用记录原样保留；其余记录删掉，需要的稍后重新写入——
			// 这样被手工停用或改过的记录也会恢复成期望状态
			if ours(r) && !r.Disabled && desired[r.RData.IPAddress] {
				kept[r.RData.IPAddress] = true
				continue
			}
			if err := c.deleteRecord(zone.Name, name, r.RData.IPAddress); err != nil {
				return stats, fmt.Errorf("删除记录失败 (%s → %s): %w", name, r.RData.IPAddress, err)
			}
			removed[i] = true
			stats.Removed++
		}
		for _, ip := range sortedAnswers(desired) {
			if kept[ip] {
				continue
			}
			if err := c.addRecord(zone.Name, name, ip); err != nil {
				return stats, fmt.Errorf("新增记录失败 (%s → %s): %w", name, ip, err)
			}
			stats.Written++
		}

		// 这个名字不再需要记录：若它是 this-server 覆盖 zone 且里面已没有其他记录，顺手把 zone 删掉。
		// 删除失败不影响结果：空的覆盖 zone 里，名字照常由本服务器解析。
		if len(desired) == 0 && isOverrideZone(zone, records) && !hasOtherRecords(records, removed) {
			_, _ = c.api("/api/zones/delete", map[string]string{"zone": zone.Name})
		}
	}
	return stats, nil
}
