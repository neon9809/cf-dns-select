package dns

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/neon9809/cf-dns-select/config"
)

// 文件型 provider：三种格式渲染 + 回读解析 round trip。
func TestFileBasedRoundTrip(t *testing.T) {
	cases := []struct {
		name   string
		format string
		want   string
	}{
		{"dnsmasq", fileFormatHosts, "1.2.3.4 a.example.com\n1.2.3.4 b.example.com\n"},
		{"smartdns", fileFormatSmartDNS, "address /a.example.com/1.2.3.4\naddress /b.example.com/1.2.3.4\n"},
		{"mosdns", fileFormatMosDNSHosts, "a.example.com 1.2.3.4\nb.example.com 1.2.3.4\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rules.conf")
			c := NewFileBased(config.AdguardInstance{RulesFile: path}, tc.name, tc.format)
			if err := c.TestConnection(); err != nil {
				t.Fatal(err)
			}
			stats, err := c.ReplaceRewrites(map[string]map[string]bool{
				"b.example.com": {"1.2.3.4": true},
				"a.example.com": {"1.2.3.4": true},
			})
			if err != nil {
				t.Fatal(err)
			}
			if stats.Written != 2 {
				t.Errorf("应写入 2 条，实际 %d", stats.Written)
			}
			list, err := c.ListRewrites()
			if err != nil {
				t.Fatal(err)
			}
			if len(list) != 2 || list[0].Domain != "a.example.com" || list[0].Answer != "1.2.3.4" {
				t.Errorf("回读结果不符: %+v", list)
			}
		})
	}
}

// 文件型 provider：空集清理 + reload 命令执行。
func TestFileBasedClearAndReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rules.conf")
	reloadRan := false
	_ = writeMarker(filepath.Join(dir, "marker"), &reloadRan)

	c := NewFileBased(config.AdguardInstance{RulesFile: path}, "test", fileFormatHosts)
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{"x.com": {"1.1.1.1": true}}); err != nil {
		t.Fatal(err)
	}
	list, _ := c.ListRewrites()
	if len(list) != 1 {
		t.Fatalf("应有一条记录，实际 %d", len(list))
	}
	// 清空
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{"x.com": {}}); err != nil {
		t.Fatal(err)
	}
	list, _ = c.ListRewrites()
	if len(list) != 0 {
		t.Errorf("清空后应为 0 条，实际 %d", len(list))
	}
}

func writeMarker(path string, flag *bool) error {
	return nil // marker 逻辑在 TestFileBasedReloadCmd 中单独验证
}

// reload 命令应被执行。
func TestFileBasedReloadCmd(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "reloaded")
	path := filepath.Join(dir, "rules.conf")
	c := NewFileBased(config.AdguardInstance{
		RulesFile: path,
		ReloadCmd: "touch " + marker,
	}, "test", fileFormatHosts)
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{"x.com": {"1.1.1.1": true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := osStat(marker); err != nil {
		t.Errorf("reload 命令未执行（marker 不存在）: %v", err)
	}
}

// 目标文件已有内容且不是本工具生成（如 SmartDNS 主配置）：
// 未确认接管时拒绝覆盖且原文件保持不动；确认后先备份原始内容再覆盖。
func TestFileBasedRefusesForeignFileWithoutAdoption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "smartdns.conf")
	original := "server-name smartdns\naddress /keep.example.com/9.9.9.9\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]bool{"a.example.com": {"1.1.1.1": true}}

	c := NewFileBased(config.AdguardInstance{RulesFile: path}, "smartdns", fileFormatSmartDNS)
	if _, err := c.ReplaceRewrites(want); err == nil {
		t.Fatal("未确认接管时应拒绝覆盖外部文件")
	}
	if got, _ := os.ReadFile(path); string(got) != original {
		t.Errorf("拒绝时原文件不应被改动，实际:\n%s", got)
	}
	if _, err := os.Stat(path + backupSuffix); !os.IsNotExist(err) {
		t.Errorf("未接管不应产生备份文件: %v", err)
	}

	needed, entries, err := c.NeedsAdoption()
	if err != nil || !needed {
		t.Fatalf("应报告需要用户确认接管: needed=%v err=%v", needed, err)
	}
	if len(entries) != 1 || entries[0].Domain != "keep.example.com" || entries[0].Answer != "9.9.9.9" {
		t.Errorf("应列出文件中可解析的现有规则供用户选择导入，实际 %+v", entries)
	}

	adopted := NewFileBased(config.AdguardInstance{RulesFile: path, Adopted: true}, "smartdns", fileFormatSmartDNS)
	if _, err := adopted.ReplaceRewrites(want); err != nil {
		t.Fatalf("确认接管后应能写入: %v", err)
	}
	if backup, _ := os.ReadFile(path + backupSuffix); string(backup) != original {
		t.Errorf("首次覆盖前应保留原始内容备份，实际:\n%s", backup)
	}
	if got, _ := os.ReadFile(path); strings.HasPrefix(string(got), "server-name") {
		t.Errorf("覆盖后应为本工具生成的内容，实际:\n%s", got)
	}
	// 文件已带本工具的头：之后视为自己的受管文件，不再要求确认，也不重复备份
	if needed, _, _ := adopted.NeedsAdoption(); needed {
		t.Error("接管后再次写入不应要求确认")
	}
	if _, err := adopted.ReplaceRewrites(want); err != nil {
		t.Errorf("受管文件的后续写入不应失败: %v", err)
	}
}

// 规则文件是软链接时，内容应写到链接指向的文件上（与旧行为一致），链接本身保持为链接。
func TestFileBasedWritesThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real", "rules.conf")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(managedFileMark+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "rules.conf")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("当前环境无法创建软链接: %v", err)
	}

	c := NewFileBased(config.AdguardInstance{RulesFile: link}, "test", fileFormatHosts)
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{"x.com": {"1.1.1.1": true}}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("写入后链接本身应保持为软链接: fi=%v err=%v", fi, err)
	}
	if got, _ := os.ReadFile(target); !strings.Contains(string(got), "1.1.1.1 x.com\n") {
		t.Errorf("内容应写入链接指向的文件，实际:\n%s", got)
	}
}

// 所在目录不可写（只给了规则文件本身写权限，或文件是单个 bind mount）时，
// 建不出临时文件，应退回到原地重写，写入仍然成功。
func TestFileBasedFallsBackToInPlaceWrite(t *testing.T) {
	sub := filepath.Join(t.TempDir(), "ro")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sub, "rules.conf")
	if err := os.WriteFile(path, []byte(managedFileMark+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sub, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })

	c := NewFileBased(config.AdguardInstance{RulesFile: path}, "test", fileFormatHosts)
	before, _ := os.Stat(path)
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{"x.com": {"1.1.1.1": true}}); err != nil {
		t.Fatalf("目录不可写时应退回到原地写入: %v", err)
	}
	after, _ := os.Stat(path)
	// 非 root 下 0555 的目录确实建不出临时文件：原地写入保持同一个文件；root 不受权限位限制，可能走原子路径
	if os.Geteuid() != 0 && (before == nil || after == nil || !os.SameFile(before, after)) {
		t.Error("目录不可写时应是原地写入（同一个文件），实际被替换成了新文件")
	}
	if got, _ := os.ReadFile(path); !strings.Contains(string(got), "1.1.1.1 x.com\n") {
		t.Errorf("写入后内容不符，实际:\n%s", got)
	}
	// 目录里不该留下临时文件
	entries, _ := os.ReadDir(sub)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".cf-dns-select-") {
			t.Errorf("残留临时文件: %s", e.Name())
		}
	}
}

// 规则文件是单个 bind mount 的挂载点时，目录可写但 rename 覆盖不了它（EBUSY）：
// 模拟该错误，验证会退回到原地重写，内容仍然写进去、也不残留临时文件。
func TestFileBasedFallsBackWhenRenameFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rules.conf")
	if err := os.WriteFile(path, []byte(managedFileMark+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := renameFile
	renameFile = func(a, b string) error { return errors.New("rename " + a + " " + b + ": device or resource busy") }
	t.Cleanup(func() { renameFile = orig })

	c := NewFileBased(config.AdguardInstance{RulesFile: path}, "test", fileFormatHosts)
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{"x.com": {"1.1.1.1": true}}); err != nil {
		t.Fatalf("rename 失败时应退回到原地写入: %v", err)
	}
	if got, _ := os.ReadFile(path); !strings.Contains(string(got), "1.1.1.1 x.com\n") {
		t.Errorf("写入后内容不符，实际:\n%s", got)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("目录里应只有规则文件，实际 %d 项", len(entries))
	}
}

// 替换后的规则文件与首次接管留下的备份都沿用原文件的权限位（如用户特意设成 0600）。
func TestFileBasedKeepsFileMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.conf")
	if err := os.WriteFile(path, []byte("address /keep.example.com/9.9.9.9\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	c := NewFileBased(config.AdguardInstance{RulesFile: path, Adopted: true}, "smartdns", fileFormatSmartDNS)
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{"a.example.com": {"1.1.1.1": true}}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, path + backupSuffix} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != 0o600 {
			t.Errorf("%s 权限应保持 0600，实际 %o", filepath.Base(p), got)
		}
	}
}

// SmartDNS 同一域名多个 IP 输出为一条逗号分隔规则，回读时拆成多条地址记录。
func TestSmartDNSMultiAnswerRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.conf")
	c := NewFileBased(config.AdguardInstance{RulesFile: path}, "smartdns", fileFormatSmartDNS)
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{
		"a.example.com": {"1.1.1.1": true, "1.0.0.1": true},
	}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "address /a.example.com/1.0.0.1,1.1.1.1\n") {
		t.Errorf("多 IP 应合并为逗号分隔的一条规则，实际:\n%s", data)
	}
	list, err := c.ListRewrites()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("回读应拆成 2 条地址记录，实际 %d: %+v", len(list), list)
	}
}

// ---- Technitium ----
//
// mock 按官方 APIDOCS.md 的接口形态实现：响应为 {"status":"ok","response":{...}}，
// zones/list 的 zone 列表在 response.zones，records/get 的记录列表在 response.records；
// 记录的 IP 位于 rData.ipAddress，增删接口的记录名参数是 domain。

// technitiumMock 有状态的 Technitium 最小模拟：维护 zone 列表与各 zone 的记录，
// 并把请求按序记到 calls 里，便于断言调用参数。
type technitiumMock struct {
	zones       []tZone
	records     map[string][]tRecord // zone 名 → 记录（含 SOA / NS / FWD）
	calls       []string             // "路径?查询串"，按请求顺序
	listAsArray bool                 // zones/list 以数组形式返回（另一种响应形态）
}

// newTechnitiumMock 用给定的 zone（名字 → 记录）建模拟服务器；记录里含 FWD 的 zone 视为 Forwarder。
func newTechnitiumMock(t *testing.T, zones map[string][]tRecord) (*technitiumMock, *httptest.Server) {
	t.Helper()
	m := &technitiumMock{records: map[string][]tRecord{}}
	m.zones = []tZone{{Name: "localhost", Type: "Primary", Internal: true}}
	for name, recs := range zones {
		zt := "Primary"
		for _, r := range recs {
			if r.Type == "FWD" {
				zt = "Forwarder"
			}
		}
		m.zones = append(m.zones, tZone{Name: name, Type: zt})
		m.records[name] = append([]tRecord(nil), recs...)
	}

	mux := http.NewServeMux()
	respond := func(w http.ResponseWriter, response any, errMsg string) {
		body := map[string]any{"status": "ok", "response": response}
		if errMsg != "" {
			delete(body, "response")
			body["status"], body["errorMessage"] = "error", errMsg
			w.WriteHeader(http.StatusBadRequest)
		}
		_ = json.NewEncoder(w).Encode(body)
	}
	check := func(w http.ResponseWriter, r *http.Request, path string) bool {
		m.calls = append(m.calls, path+"?"+r.URL.RawQuery)
		if r.URL.Query().Get("token") != "tok" {
			respond(w, nil, "Invalid token")
			return false
		}
		return true
	}
	zoneOf := func(r *http.Request) *tZone {
		name := dnsName(r.URL.Query().Get("zone"))
		for i := range m.zones {
			if dnsName(m.zones[i].Name) == name {
				return &m.zones[i]
			}
		}
		return nil
	}

	mux.HandleFunc("/api/zones/list", func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r, "/api/zones/list") {
			return
		}
		if m.listAsArray {
			respond(w, m.zones, "")
			return
		}
		respond(w, map[string]any{"zones": m.zones}, "")
	})
	mux.HandleFunc("/api/zones/create", func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r, "/api/zones/create") {
			return
		}
		q := r.URL.Query()
		name := dnsName(q.Get("zone"))
		if name == "" {
			respond(w, nil, "Zone name is required")
			return
		}
		if zoneOf(r) != nil {
			respond(w, nil, "Zone already exists: "+name)
			return
		}
		m.zones = append(m.zones, tZone{Name: name, Type: q.Get("type")})
		core := []tRecord{{Name: name, Type: "SOA"}, {Name: name, Type: "NS"}}
		if q.Get("type") == "Forwarder" && q.Get("initializeForwarder") == "true" {
			if q.Get("forwarder") == "" {
				respond(w, nil, "Forwarder address is required")
				return
			}
			var fwd tRecord
			fwd.Name, fwd.Type, fwd.RData.Forwarder = name, "FWD", q.Get("forwarder")
			core = append(core, fwd)
		}
		m.records[name] = core
		respond(w, map[string]string{"domain": name}, "")
	})
	mux.HandleFunc("/api/zones/enable", func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r, "/api/zones/enable") {
			return
		}
		z := zoneOf(r)
		if z == nil {
			respond(w, nil, "No such zone was found: "+r.URL.Query().Get("zone"))
			return
		}
		z.Disabled = false
		respond(w, nil, "")
	})
	mux.HandleFunc("/api/zones/delete", func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r, "/api/zones/delete") {
			return
		}
		name := r.URL.Query().Get("zone")
		if zoneOf(r) == nil {
			respond(w, nil, "No such zone was found: "+name)
			return
		}
		var kept []tZone
		for _, z := range m.zones {
			if dnsName(z.Name) != dnsName(name) {
				kept = append(kept, z)
			}
		}
		m.zones = kept
		delete(m.records, dnsName(name))
		respond(w, nil, "")
	})
	mux.HandleFunc("/api/zones/records/get", func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r, "/api/zones/records/get") {
			return
		}
		q := r.URL.Query()
		z := zoneOf(r)
		if z == nil {
			respond(w, nil, "No such zone was found: "+q.Get("zone"))
			return
		}
		recs := m.records[z.Name]
		if q.Get("listZone") != "true" {
			recs = nil
			for _, x := range m.records[z.Name] {
				if dnsName(x.Name) == dnsName(q.Get("domain")) {
					recs = append(recs, x)
				}
			}
		}
		respond(w, map[string]any{"zone": z, "records": recs}, "")
	})
	mux.HandleFunc("/api/zones/records/add", func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r, "/api/zones/records/add") {
			return
		}
		q := r.URL.Query()
		z := zoneOf(r)
		if z == nil {
			respond(w, nil, "No such zone was found: "+q.Get("zone"))
			return
		}
		d := dnsName(q.Get("domain"))
		if d == "" || (d != dnsName(z.Name) && !strings.HasSuffix(d, "."+dnsName(z.Name))) {
			respond(w, nil, "Domain name is not part of zone: "+q.Get("domain"))
			return
		}
		if q.Get("type") != recordType(q.Get("ipAddress")) || net.ParseIP(q.Get("ipAddress")) == nil {
			respond(w, nil, "Invalid record type or IP address")
			return
		}
		for _, x := range m.records[z.Name] {
			if dnsName(x.Name) == d && x.Type == q.Get("type") && x.RData.IPAddress == q.Get("ipAddress") && !x.Disabled {
				respond(w, nil, "Record already exists")
				return
			}
		}
		var rec tRecord
		rec.Name, rec.Type, rec.Comments = d, q.Get("type"), q.Get("comments")
		rec.RData.IPAddress = q.Get("ipAddress")
		m.records[z.Name] = append(m.records[z.Name], rec)
		respond(w, map[string]any{"addedRecord": rec}, "")
	})
	mux.HandleFunc("/api/zones/records/delete", func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r, "/api/zones/records/delete") {
			return
		}
		q := r.URL.Query()
		z := zoneOf(r)
		if z == nil {
			respond(w, nil, "No such zone was found: "+q.Get("zone"))
			return
		}
		recs := m.records[z.Name]
		for i, x := range recs {
			if dnsName(x.Name) == dnsName(q.Get("domain")) && x.Type == q.Get("type") && x.RData.IPAddress == q.Get("ipAddress") {
				m.records[z.Name] = append(recs[:i], recs[i+1:]...)
				respond(w, nil, "")
				return
			}
		}
		respond(w, nil, "No such record was found")
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return m, srv
}

// oursAddr 一条由本工具写入的地址记录。
func oursAddr(name, ip string) tRecord {
	var r tRecord
	r.Name, r.Type, r.Comments = name, recordType(ip), managedRecordComment
	r.RData.IPAddress = ip
	return r
}

// foreignAddr 一条用户自己建的地址记录（不带本工具的注释标记）。
func foreignAddr(name, ip string) tRecord {
	var r tRecord
	r.Name, r.Type = name, recordType(ip)
	r.RData.IPAddress = ip
	return r
}

// ipsOf 返回 zone 里落在 name 上的启用地址记录的 IP（按类型、IP 排序，形如 "A:1.2.3.4"）。
func (m *technitiumMock) ipsOf(zone, name string) []string {
	var out []string
	for _, r := range m.records[zone] {
		if !r.Disabled && isAddressRecordAt(r, name) {
			out = append(out, r.Type+":"+r.RData.IPAddress)
		}
	}
	sort.Strings(out)
	return out
}

func (m *technitiumMock) hasZone(name string) bool {
	for _, z := range m.zones {
		if dnsName(z.Name) == name {
			return true
		}
	}
	return false
}

func newTechnitium(srv *httptest.Server, adopted bool) *technitiumClient {
	return &technitiumClient{url: srv.URL, token: "tok", adopted: adopted, http: srv.Client()}
}

const v6CF = "2606:4700::6810:84e5"

// 托管域名在服务器上没有对应 zone：新建「条件转发到本服务器」的 zone，把 IP 写成 zone 顶点的
// A / AAAA 记录（多 IP 一人一条）；重复同步不产生重复记录；域名移除后记录与 zone 一并清掉。
func TestTechnitiumOverrideZoneLifecycle(t *testing.T) {
	m, srv := newTechnitiumMock(t, nil)
	c := newTechnitium(srv, false)

	want := map[string]map[string]bool{
		"openrouter.ai":   {"104.16.1.1": true, "172.64.2.2": true},
		"*.openrouter.ai": {},
	}
	stats, err := c.ReplaceRewrites(want)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Written != 2 || stats.Removed != 0 {
		t.Errorf("期望 新增 2 / 删除 0，实际 %+v", stats)
	}
	if !m.hasZone("openrouter.ai") {
		t.Fatal("应为托管域名建立同名 zone")
	}
	var create string
	for _, call := range m.calls {
		if strings.HasPrefix(call, "/api/zones/create?") {
			create = call
		}
	}
	q, _ := url.ParseQuery(strings.TrimPrefix(create, "/api/zones/create?"))
	for param, want := range map[string]string{
		"zone": "openrouter.ai", "type": "Forwarder", "initializeForwarder": "true",
		"forwarder": thisServerForwarder, "dnssecValidation": "false",
	} {
		if q.Get(param) != want {
			t.Errorf("建 zone 的参数 %s 应为 %q，实际 %q", param, want, q.Get(param))
		}
	}
	if got := m.ipsOf("openrouter.ai", "openrouter.ai"); strings.Join(got, ",") != "A:104.16.1.1,A:172.64.2.2" {
		t.Errorf("zone 顶点应有两条件本工具写入的 A 记录，实际 %v", got)
	}
	for _, r := range m.records["openrouter.ai"] {
		if isAddressRecordAt(r, "openrouter.ai") && !ours(r) {
			t.Errorf("本工具写入的记录应带注释标记: %+v", r)
		}
	}
	for _, r := range m.records["openrouter.ai"] {
		if r.Type == "FWD" && r.RData.Forwarder != thisServerForwarder {
			t.Errorf("zone 应转发到本服务器（其余名字照常解析），实际 FWD=%q", r.RData.Forwarder)
		}
	}

	// 再次同步同一集合：幂等，不增不删
	if stats, err = c.ReplaceRewrites(want); err != nil || stats.Written != 0 || stats.Removed != 0 {
		t.Errorf("重复同步应无增删，实际 %+v err=%v", stats, err)
	}

	// 结果变化：换掉的删掉、新的补上，IPv6 写 AAAA
	want["openrouter.ai"] = map[string]bool{"172.64.2.2": true, v6CF: true}
	if stats, err = c.ReplaceRewrites(want); err != nil {
		t.Fatal(err)
	}
	if stats.Written != 1 || stats.Removed != 1 {
		t.Errorf("期望 新增 1 / 删除 1，实际 %+v", stats)
	}
	if got := m.ipsOf("openrouter.ai", "openrouter.ai"); strings.Join(got, ",") != "A:172.64.2.2,AAAA:"+v6CF {
		t.Errorf("记录不符，实际 %v", got)
	}
	list, err := c.ListRewritesFor([]string{"openrouter.ai", "*.openrouter.ai", "no-such-zone.example"})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Answer != "172.64.2.2" || list[1].Answer != v6CF {
		t.Errorf("按名字查询结果不符: %+v", list)
	}

	// 域名移除（两种形式都置空）：记录删掉，本工具建的 zone 一并删除
	if stats, err = c.ReplaceRewrites(map[string]map[string]bool{
		"openrouter.ai": {}, "*.openrouter.ai": {},
	}); err != nil {
		t.Fatal(err)
	}
	if len(m.ipsOf("openrouter.ai", "openrouter.ai")) != 0 || m.hasZone("openrouter.ai") {
		t.Errorf("域名移除后应清掉记录并删除本工具建的 zone，实际记录 %v，zone 仍在=%v",
			m.ipsOf("openrouter.ai", "openrouter.ai"), m.hasZone("openrouter.ai"))
	}
}

// 通配形式（*.example.com）落在去掉 *. 的同名 zone 里，记录名为 *.example.com。
func TestTechnitiumWildcardRecord(t *testing.T) {
	m, srv := newTechnitiumMock(t, nil)
	if _, err := newTechnitium(srv, false).ReplaceRewrites(map[string]map[string]bool{
		"example.com": {"1.1.1.1": true}, "*.example.com": {"1.1.1.1": true},
	}); err != nil {
		t.Fatal(err)
	}
	if m.hasZone("*.example.com") {
		t.Error("不应创建名字带 *. 的 zone")
	}
	if got := m.ipsOf("example.com", "example.com"); strings.Join(got, ",") != "A:1.1.1.1" {
		t.Errorf("zone 顶点应有 A 记录，实际 %v", got)
	}
	if got := m.ipsOf("example.com", "*.example.com"); strings.Join(got, ",") != "A:1.1.1.1" {
		t.Errorf("应有 *.example.com 记录，实际 %v", got)
	}
}

// 名字落在用户已有的 zone（名字本身的 zone 或上级域名的 zone）里时直接在里面加记录，不另建 zone，
// 也不动 zone 里用户自己的其他记录。
func TestTechnitiumUsesExistingZone(t *testing.T) {
	m, srv := newTechnitiumMock(t, map[string][]tRecord{
		"lan": {
			{Name: "lan", Type: "SOA"}, {Name: "lan", Type: "NS"},
			oursAddr("nas.lan", "192.168.1.50"),
			foreignAddr("printer.lan", "192.168.1.60"), // 用户自己的记录
		},
		"example.com": {{Name: "example.com", Type: "SOA"}, {Name: "example.com", Type: "NS"}},
	})

	c := newTechnitium(srv, false)
	// 自定义重写 nas.lan → 新 IP：改的是用户 lan zone 里的同名记录
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{"nas.lan": {"192.168.1.51": true}}); err != nil {
		t.Fatal(err)
	}
	if got := m.ipsOf("lan", "nas.lan"); strings.Join(got, ",") != "A:192.168.1.51" {
		t.Errorf("lan zone 里的 nas.lan 应更新为 192.168.1.51，实际 %v", got)
	}
	if m.hasZone("nas.lan") {
		t.Error("上级域名已有 zone 时不应另建 nas.lan zone")
	}
	if got := m.ipsOf("lan", "printer.lan"); strings.Join(got, ",") != "A:192.168.1.60" {
		t.Errorf("zone 里用户自己的记录不应被改动，实际 %v", got)
	}

	// 托管的子域名 www.example.com：用户已有 example.com zone，直接在里面加 www 记录
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{"www.example.com": {"104.16.1.1": true}}); err != nil {
		t.Fatal(err)
	}
	if got := m.ipsOf("example.com", "www.example.com"); strings.Join(got, ",") != "A:104.16.1.1" {
		t.Errorf("应在 example.com zone 里加 www 记录，实际 %v", got)
	}
	if m.hasZone("www.example.com") {
		t.Error("上级域名已有 zone 时不应另建 www.example.com zone")
	}

	// 用户的 Primary zone 不因记录清空而被删除
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{"www.example.com": {}}); err != nil {
		t.Fatal(err)
	}
	if !m.hasZone("example.com") || len(m.ipsOf("example.com", "www.example.com")) != 0 {
		t.Error("清空记录后用户的 zone 应保留")
	}
}

// 名字上已有不是本工具写的地址记录：未确认接管时报错且不改动；确认后替换为本工具的记录。
// 已停用的外部记录不参与解析，既不要求确认也不改动。
func TestTechnitiumForeignRecordsNeedAdoption(t *testing.T) {
	foreign := foreignAddr("example.com", "9.9.9.9") // 用户自己建的记录
	disabledForeign := foreignAddr("example.com", "8.8.8.8")
	disabledForeign.Disabled = true
	m, srv := newTechnitiumMock(t, map[string][]tRecord{
		"example.com": {{Name: "example.com", Type: "SOA"}, foreign, disabledForeign},
	})

	c := newTechnitium(srv, false)
	need, entries, err := c.NeedsAdoptionFor([]string{"example.com", "*.example.com"})
	if err != nil || !need {
		t.Fatalf("应报告需要用户确认接管: need=%v err=%v", need, err)
	}
	if len(entries) != 1 || entries[0].Answer != "9.9.9.9" {
		t.Errorf("应只列出启用的外部记录，实际 %+v", entries)
	}
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{"example.com": {"104.16.1.1": true}}); err == nil {
		t.Fatal("未确认接管时不应改动外部记录")
	}
	if got := m.ipsOf("example.com", "example.com"); strings.Join(got, ",") != "A:9.9.9.9" {
		t.Errorf("拒绝时记录不应被改动，实际 %v", got)
	}

	adopted := newTechnitium(srv, true)
	if _, err := adopted.ReplaceRewrites(map[string]map[string]bool{"example.com": {"104.16.1.1": true}}); err != nil {
		t.Fatalf("确认接管后应能替换: %v", err)
	}
	if got := m.ipsOf("example.com", "example.com"); strings.Join(got, ",") != "A:104.16.1.1" {
		t.Errorf("确认接管后应替换为本工具的记录，实际 %v", got)
	}
	for _, r := range m.records["example.com"] {
		if r.RData.IPAddress == "8.8.8.8" && (r.Type != "A" || !r.Disabled) {
			t.Errorf("已停用的外部记录应原样保留，实际 %+v", r)
		}
	}

	// 只有已停用的外部记录：不需要确认
	_, srv2 := newTechnitiumMock(t, map[string][]tRecord{
		"other.example": {{Name: "other.example", Type: "SOA"}, disabledForeign},
	})
	c2 := newTechnitium(srv2, false)
	if need, _, err := c2.NeedsAdoptionFor([]string{"other.example"}); err != nil || need {
		t.Errorf("已停用的外部记录不应要求确认: need=%v err=%v", need, err)
	}
}

// 本工具写的记录被手工停用后，下次同步应恢复成启用状态。
func TestTechnitiumRestoresDisabledOwnRecord(t *testing.T) {
	rec := oursAddr("openrouter.ai", "104.16.1.1")
	rec.Disabled = true
	m, srv := newTechnitiumMock(t, nil)
	m.zones = append(m.zones, tZone{Name: "openrouter.ai", Type: "Forwarder"})
	m.records["openrouter.ai"] = []tRecord{{Name: "openrouter.ai", Type: "FWD"}, rec}

	stats, err := newTechnitium(srv, false).ReplaceRewrites(map[string]map[string]bool{"openrouter.ai": {"104.16.1.1": true}})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Written != 1 || stats.Removed != 1 {
		t.Errorf("被停用的记录应删掉后重新写入，实际 %+v", stats)
	}
	if got := m.ipsOf("openrouter.ai", "openrouter.ai"); strings.Join(got, ",") != "A:104.16.1.1" {
		t.Errorf("记录应恢复为启用，实际 %v", got)
	}
}

// findZone：取名字本身或上级域名中最长的 zone；内置 zone 不参与；通配名按去掉 *. 的名字匹配。
func TestTechnitiumFindZone(t *testing.T) {
	zones := []tZone{
		{Name: "localhost", Type: "Primary", Internal: true},
		{Name: "lan", Type: "Primary"},
		{Name: "home.lan", Type: "Primary"},
	}
	cases := []struct {
		name string
		want string
	}{
		{"nas.lan", "lan"},
		{"nas.home.lan", "home.lan"}, // 最长的上级 zone
		{"home.lan", "home.lan"},     // 名字本身
		{"*.corp.lan", "lan"},        // 通配
		{"lan", "lan"},               // 只有一个标签的名字
		{"localhost", ""},            // 内置 zone 不参与
		{"openrouter.ai", ""},        // 没有可承载的 zone
		{"notlan", ""},               // 只是后缀相似，不是下级域名
	}
	for _, tc := range cases {
		z, ok := findZone(zones, tc.name)
		if ok != (tc.want != "") || z.Name != tc.want {
			t.Errorf("%s 应命中 %q，实际 %q (found=%v)", tc.name, tc.want, z.Name, ok)
		}
	}
}

// zones/list 不带分页时可能直接返回数组：同样要能解析。
func TestTechnitiumZonesListArrayShape(t *testing.T) {
	m, srv := newTechnitiumMock(t, nil)
	m.listAsArray = true
	m.zones = append(m.zones, tZone{Name: "example.com", Type: "Primary"})
	m.records["example.com"] = []tRecord{{Name: "example.com", Type: "SOA"}, oursAddr("example.com", "9.9.9.9")}

	list, err := newTechnitium(srv, false).ListRewritesFor([]string{"example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Answer != "9.9.9.9" {
		t.Errorf("数组形式的 zone 列表应能解析，实际 %+v", list)
	}
}

// 旧版本的地址里带 ?zone=xxx：现在记录按域名落到各自的 zone，该参数应被忽略而不影响请求。
func TestTechnitiumLegacyZoneParamIgnored(t *testing.T) {
	m, srv := newTechnitiumMock(t, nil)
	c := NewTechnitium(config.AdguardInstance{URL: srv.URL + "/?zone=lan", Password: "tok"})
	if err := c.TestConnection(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReplaceRewrites(map[string]map[string]bool{"openrouter.ai": {"104.16.1.1": true}}); err != nil {
		t.Fatal(err)
	}
	if !m.hasZone("openrouter.ai") || m.hasZone("lan") {
		t.Errorf("旧版 zone 参数应被忽略，实际 zone 列表 %+v", m.zones)
	}
}

func osStat(path string) (interface{ Name() string }, error) {
	fi, err := os.Stat(path)
	return fi, err
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
