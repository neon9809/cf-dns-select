package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 回归：真实走一遍 Load()。默认配置里的 ip_version 是「双栈」，旧配置文件没有这个字段时
// 不能让默认值盖掉用户原来的 test_ipv6=false（否则只测 IPv4 的用户升级后开始测 IPv6）。
func TestLoadMigratesLegacyIPVersion(t *testing.T) {
	cases := []struct {
		name string
		json string
		want string
	}{
		{"旧配置仅 IPv4", `{"test_ipv6":false}`, IPVersion4},
		{"旧配置双栈", `{"test_ipv6":true}`, IPVersionDual},
		{"更早的配置两个字段都没有", `{}`, IPVersionDual},
		{"新配置显式仅 IPv6", `{"ip_version":"ipv6"}`, IPVersion6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(tc.json), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Setenv("DSA_CONFIG", path)
			c, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if c.IPVersion != tc.want || c.TestsIPv6() != (tc.want != IPVersion4) {
				t.Errorf("应迁移为 %s（TestsIPv6=%v），实际 %q（TestsIPv6=%v）",
					tc.want, tc.want != IPVersion4, c.IPVersion, c.TestsIPv6())
			}
			if c.IntervalMinutes != 60 || c.WriteCount != MinWriteCount {
				t.Errorf("文件里没有的字段应保持默认值，实际 interval=%d write_count=%d", c.IntervalMinutes, c.WriteCount)
			}
		})
	}
}

// 回归：用 issue #2 里用户的真实旧配置走一遍 Load()——文件型实例没有 id、只有单个最优 IP。
func TestLoadLegacyFileInstanceConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	legacy := `{
	  "adguard_instances": [
	    {"name": "SyncSmartDNS", "type": "smartdns", "url": "", "username": "", "password": "",
	     "rules_file": "/etc/smartdns/cf-dns-select.conf"}
	  ],
	  "ip_file": "ip.txt", "port": 443, "httping": false, "test_count": 10, "ping_times": 4, "routines": 200,
	  "interval_minutes": 60, "run_on_start": false,
	  "custom_domains": ["www.pixiv.net"],
	  "test_ipv6": false,
	  "last_result_ip": "104.25.161.181",
	  "last_result_time": "2026-12-01 12:59:32"
	}`
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DSA_CONFIG", path)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.IPVersion != IPVersion4 || c.TestsIPv6() {
		t.Errorf("旧配置是仅 IPv4，迁移后应为 %s，实际 %q", IPVersion4, c.IPVersion)
	}
	if len(c.LastResultIPs) != 1 || c.LastResultIPs[0] != "104.25.161.181" {
		t.Errorf("单个最优 IP 应补出集合，实际 %v", c.LastResultIPs)
	}
	if len(c.AdguardInstances) != 1 {
		t.Fatalf("应有 1 个实例，实际 %d", len(c.AdguardInstances))
	}
	inst := c.AdguardInstances[0]
	if inst.ID == "" || inst.EffectiveType() != ProviderSmartDNS || !inst.IsFileBased() {
		t.Errorf("实例应补齐 id 并按 smartdns 类型生效，实际 %+v", inst)
	}
	if err := inst.Validate(); err != "" {
		t.Errorf("旧实例迁移后应能通过校验，实际 %q", err)
	}
}

// 旧配置只有 test_ipv6 开关、没有 ip_version：加载时应据旧开关补出新字段，之后两个字段保持一致。
func TestIPVersionMigrationFromLegacySwitch(t *testing.T) {
	cases := []struct {
		legacy   bool
		expected string
	}{
		{true, IPVersionDual},
		{false, IPVersion4},
	}
	for _, tc := range cases {
		c := Default()
		c.IPVersion, c.TestIPv6 = "", tc.legacy
		c.normalizeLegacyFields()
		if c.IPVersion != tc.expected {
			t.Errorf("test_ipv6=%v 应迁移为 %s，实际 %q", tc.legacy, tc.expected, c.IPVersion)
		}
		if want := tc.expected != IPVersion4; c.TestIPv6 != want {
			t.Errorf("旧开关应与新字段保持一致：%s → test_ipv6=%v，实际 %v", c.IPVersion, want, c.TestIPv6)
		}
	}
}

// 新界面提交 ip_version；旧界面（或旧脚本）只提交 test_ipv6，两种写法都要生效且互不冲突。
func TestIPVersionUpdateAcceptsBothFields(t *testing.T) {
	c := Default()
	c.IPVersion, c.TestIPv6 = IPVersion4, false

	c.ApplyUpdateFields(Config{IPVersion: IPVersion6}, map[string]bool{"ip_version": true})
	if c.IPVersion != IPVersion6 || !c.TestsIPv6() || !c.IPv6Only() {
		t.Fatalf("提交 ip_version=ipv6 应进入仅 IPv6 模式，实际 %q", c.IPVersion)
	}

	// 旧界面只提交开关：false 即仅 IPv4
	c.ApplyUpdateFields(Config{TestIPv6: false}, map[string]bool{"test_ipv6": true})
	if c.IPVersion != IPVersion4 || c.TestsIPv6() {
		t.Fatalf("旧界面提交 test_ipv6=false 应回到仅 IPv4，实际 %q", c.IPVersion)
	}

	// 两个都提交且相互矛盾：新字段优先
	c.ApplyUpdateFields(Config{IPVersion: IPVersionDual, TestIPv6: false},
		map[string]bool{"ip_version": true, "test_ipv6": true})
	if c.IPVersion != IPVersionDual || !c.TestIPv6 {
		t.Fatalf("新旧字段同时提交时应以 ip_version 为准，实际 %q test_ipv6=%v", c.IPVersion, c.TestIPv6)
	}

	// 非法值不覆盖现有配置
	c.ApplyUpdateFields(Config{IPVersion: "foo"}, map[string]bool{"ip_version": true})
	if c.IPVersion != IPVersionDual {
		t.Fatalf("非法的 ip_version 不应生效，实际 %q", c.IPVersion)
	}

	// 未提交相关字段时保持不变
	c.ApplyUpdateFields(Config{IPVersion: IPVersion4}, map[string]bool{"port": true})
	if c.IPVersion != IPVersionDual {
		t.Fatalf("提交其他字段不应改动 ip_version，实际 %q", c.IPVersion)
	}
}

// 旧配置没有 write_count（为 0）：按 1 个 IP 写入；越界值收敛到范围内。
func TestEffectiveWriteCount(t *testing.T) {
	cases := []struct{ in, want int }{{0, 1}, {1, 1}, {3, 3}, {5, 5}, {99, MaxWriteCount}, {-2, MinWriteCount}}
	for _, tc := range cases {
		c := Default()
		c.WriteCount = tc.in
		if got := c.EffectiveWriteCount(); got != tc.want {
			t.Errorf("write_count=%d 应生效为 %d，实际 %d", tc.in, tc.want, got)
		}
	}
}

// 旧配置的实例没有 id：补齐后应全部非空且互不重复，已有 id 保持不变。
func TestEnsureInstanceIDs(t *testing.T) {
	c := Default()
	c.AdguardInstances = []AdguardInstance{
		{ID: "keepme", Name: "a"},
		{Name: "b"},
		{Name: "c"},
		{ID: "keepme", Name: "d"}, // 与已有 id 重复，应重新生成
	}
	c.ensureInstanceIDs()
	seen := map[string]bool{}
	for i, inst := range c.AdguardInstances {
		if inst.ID == "" || seen[inst.ID] {
			t.Errorf("实例 %d 的 id 为空或重复: %q", i, inst.ID)
		}
		seen[inst.ID] = true
	}
	if c.AdguardInstances[0].ID != "keepme" || c.AdguardInstances[3].ID == "keepme" {
		t.Errorf("已有 id 应保留、重复的 id 应重新生成，实际 %q / %q", c.AdguardInstances[0].ID, c.AdguardInstances[3].ID)
	}
}

// 旧配置只持久化了单个最优 IP：加载后应补出等价的 IP 集合，重启后仍按多 IP 恢复写入。
func TestLegacyLastResult(t *testing.T) {
	c := Default()
	c.LastResultIP, c.LastResultIPs = "1.1.1.1", nil
	c.normalizeLegacyFields()
	if len(c.LastResultIPs) != 1 || c.LastResultIPs[0] != "1.1.1.1" {
		t.Fatalf("应由单个最优 IP 补出集合，实际 %v", c.LastResultIPs)
	}
	// 运行状态不接受外部提交
	c.ApplyUpdateFields(Config{LastResultIP: "9.9.9.9", LastResultIPs: []string{"9.9.9.9"}}, map[string]bool{"last_result_ip": true})
	if c.LastResultIP != "1.1.1.1" || len(c.LastResultIPs) != 1 {
		t.Errorf("外部提交不应改写运行状态，实际 %q %v", c.LastResultIP, c.LastResultIPs)
	}
}

// 实例按类型校验：API 型必须有地址，文件型必须有容器内的绝对路径。
func TestInstanceValidateByType(t *testing.T) {
	cases := []struct {
		inst    AdguardInstance
		wantErr string
	}{
		{AdguardInstance{Type: ProviderAdguard}, "缺少实例地址"},
		{AdguardInstance{}, "缺少实例地址"}, // 旧配置没有 type，视为 AdGuard
		{AdguardInstance{Type: ProviderTechnitium, URL: "http://a:5380"}, ""},
		{AdguardInstance{Type: ProviderSmartDNS}, "缺少受管规则文件路径"},
		{AdguardInstance{Type: ProviderSmartDNS, RulesFile: "etc/a.conf"}, "绝对路径"},
		{AdguardInstance{Type: ProviderSmartDNS, RulesFile: "/etc/a.conf"}, ""},
		{AdguardInstance{Type: ProviderMosDNS, RulesFile: "/etc/a.hosts"}, ""},
		{AdguardInstance{Type: "nope", URL: "http://a"}, "未知的 DNS 实例类型"},
	}
	for _, tc := range cases {
		if got := tc.inst.Validate(); (got == "") != (tc.wantErr == "") || (tc.wantErr != "" && !strings.Contains(got, tc.wantErr)) {
			t.Errorf("%+v 校验结果应为 %q，实际 %q", tc.inst, tc.wantErr, got)
		}
	}
}
