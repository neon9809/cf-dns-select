package config

import (
	"testing"
)

func TestApplyUpdatePasswordPreservation(t *testing.T) {
	c := &Config{
		AdguardInstances: []AdguardInstance{
			{Name: "主", URL: "http://a:3000", Username: "admin", Password: "secret1"},
			{Name: "备", URL: "http://b:3000", Username: "admin", Password: "secret2"},
		},
		Port: 443,
	}

	in := Config{
		AdguardInstances: []AdguardInstance{
			{Name: "主", URL: "http://a:3000", Username: "admin", Password: "********"},
			{Name: "备", URL: "http://b:3000", Username: "admin", Password: ""},
			{Name: "新", URL: "http://c:3000", Username: "admin", Password: "newpass"},
		},
	}
	c.ApplyUpdate(in)

	if c.AdguardInstances[0].Password != "secret1" {
		t.Errorf("掩码密码应保留旧值, got %q", c.AdguardInstances[0].Password)
	}
	if c.AdguardInstances[1].Password != "secret2" {
		t.Errorf("空密码应保留旧值, got %q", c.AdguardInstances[1].Password)
	}
	if c.AdguardInstances[2].Password != "newpass" {
		t.Errorf("新密码应被采用, got %q", c.AdguardInstances[2].Password)
	}
}

// TestApplyUpdateNilInstancesPreserved 回归测试（R-1）：
// Dashboard 保存常规配置时提交的 body 不含 adguard_instances（解码后为 nil），
// 此时必须保留旧实例列表，而不是把全部实例及凭据抹掉。
func TestApplyUpdateNilInstancesPreserved(t *testing.T) {
	c := &Config{
		AdguardInstances: []AdguardInstance{
			{Name: "主", URL: "http://a:3000", Username: "admin", Password: "secret1"},
			{Name: "备", URL: "http://b:3000", Username: "admin", Password: "secret2"},
		},
		Port:      443,
		TestCount: 10,
	}

	// 模拟前端 saveConfig() 的 body：不含实例字段
	in := Config{Port: 443, IntervalMinutes: 30}
	c.ApplyUpdate(in)

	if len(c.AdguardInstances) != 2 {
		t.Fatalf("nil 实例列表应保留旧值（期望 2 个实例），实际 %d 个", len(c.AdguardInstances))
	}
	if c.AdguardInstances[0].Password != "secret1" || c.AdguardInstances[1].Password != "secret2" {
		t.Errorf("保留的实例密码不应丢失: %+v", c.AdguardInstances)
	}
}

// TestApplyUpdateExplicitEmptyInstances 显式提交空数组表示清空全部实例。
func TestApplyUpdateExplicitEmptyInstances(t *testing.T) {
	c := &Config{
		AdguardInstances: []AdguardInstance{{Name: "主", URL: "http://a:3000", Password: "p"}},
	}
	in := Config{AdguardInstances: []AdguardInstance{}}
	c.ApplyUpdate(in)
	if len(c.AdguardInstances) != 0 {
		t.Errorf("显式空数组应清空实例列表，实际 %d 个", len(c.AdguardInstances))
	}
}

func TestSanitized(t *testing.T) {
	c := &Config{
		AdguardInstances: []AdguardInstance{{Name: "主", URL: "http://a:3000", Password: "secret"}},
	}
	s := c.Sanitized()
	if s.AdguardInstances[0].Password != "********" {
		t.Errorf("脱敏失败: %q", s.AdguardInstances[0].Password)
	}
	if c.AdguardInstances[0].Password != "secret" {
		t.Errorf("原配置不应被修改")
	}
}

func TestCloneDeepCopy(t *testing.T) {
	c := &Config{
		CustomDomains:    []string{"a.com"},
		AdguardInstances: []AdguardInstance{{Name: "x"}},
	}
	cp := c.Clone()
	cp.CustomDomains[0] = "changed"
	cp.AdguardInstances[0].Name = "changed"
	if c.CustomDomains[0] != "a.com" || c.AdguardInstances[0].Name != "x" {
		t.Errorf("Clone 不是深拷贝")
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DSA_CONFIG", dir+"/config.json")

	c := Default()
	c.AdguardInstances = []AdguardInstance{{Name: "主", URL: "http://192.168.1.2:3000", Password: "p"}}
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.AdguardInstances) != 1 || loaded.AdguardInstances[0].URL != "http://192.168.1.2:3000" {
		t.Errorf("round trip 失败: %+v", loaded.AdguardInstances)
	}
}
