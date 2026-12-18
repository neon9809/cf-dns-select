package web

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neon9809/cf-dns-select/config"
	"github.com/neon9809/cf-dns-select/speedtest"
)

// ---- 测试辅助 ----

// stubProbe 用假探测函数替换真实的网络探测，测试结束后恢复。
func stubProbe(t *testing.T, fn func(ip, domain string) probeResult) {
	t.Helper()
	old := probeFn
	probeFn = func(_ int, ip, domain string, _ time.Duration) probeResult { return fn(ip, domain) }
	t.Cleanup(func() { probeFn = old })
}

func passed() probeResult { return probeResult{state: serveOK} }

func rejected1034() probeResult {
	return probeResult{state: serveRejected, code: "1034", detail: "Cloudflare 错误 1034"}
}

func unreachable() probeResult {
	return probeResult{state: serveUnreachable, detail: "超时"}
}

// mkResults 生成 n 条结果，IP 依次为 10.0.0.1、10.0.0.2 ...
func mkResults(n int) []speedtest.Result {
	out := make([]speedtest.Result, n)
	for i := range out {
		out[i] = speedtest.Result{IP: fmt.Sprintf("10.0.0.%d", i+1)}
	}
	return out
}

func ipList(results []speedtest.Result) []string {
	out := make([]string, 0, len(results))
	for _, r := range results {
		out = append(out, r.IP)
	}
	return out
}

func newValidatingServer(t *testing.T) *Server {
	t.Helper()
	s, err := New(newTestConfig(), "password123", mustParseCIDRs(t))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// ---- 域名校验 ----

// 错误码识别覆盖 Cloudflare 的两种错误页形态；正文样例取自真实响应。
func TestCloudflareErrorCode(t *testing.T) {
	cases := []struct{ body, want string }{
		{"error code: 1034\n", "1034"},                        // 非浏览器客户端：纯文本
		{"error-code: 1001", "1001"},                          // 纯文本的另一种写法
		{"<span class=\"cf-error-code\">1020</span>", "1020"}, // HTML 错误页
		{"<title>Edge IP Restricted | 1034</title>", "1034"},
		{"fl=abc\nh=example.com\ncolo=HKG\n", ""}, // 正常的 trace 输出
		{"", ""},
	}
	for _, tc := range cases {
		if got := cloudflareErrorCode(tc.body); got != tc.want {
			t.Errorf("正文 %q 应识别出 %q，实际 %q", tc.body, tc.want, got)
		}
	}
}

// 界面展示用的错误短语：DNS / 超时 / 证书问题归类成中文，其余取错误串最后一段；超长按字符截断。
func TestConciseErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"域名不存在", &net.DNSError{Err: "no such host", Name: "x.invalid", IsNotFound: true}, "域名无法解析"},
		{"解析超时", &net.DNSError{Err: "i/o timeout", Name: "x.com", IsTimeout: true}, "域名解析超时"},
		{"DNS 故障", &net.DNSError{Err: "server misbehaving", Name: "x.com"}, "域名解析失败"},
		{"连接超时", context.DeadlineExceeded, "超时"},
		{"证书域名不符", x509.HostnameError{Host: "a.com"}, "TLS 证书校验失败"},
		{"自签证书", x509.UnknownAuthorityError{}, "TLS 证书校验失败"},
		{"连接被拒", errors.New(`Head "https://1.2.3.4": dial tcp 1.2.3.4:443: connect: connection refused`), "connection refused"},
		{"超长截断", errors.New("x: " + strings.Repeat("错", 80)), strings.Repeat("错", 60) + "…"},
	}
	for _, tc := range cases {
		if got := conciseErr(tc.err); got != tc.want {
			t.Errorf("%s: 应为 %q，实际 %q", tc.name, tc.want, got)
		}
	}
}

// 1034 的 IP 应排到可用 IP 之后并标记原因；连接失败的 IP 在有可用候选时同样剔除。
func TestValidateServedMovesRejectedBehindUsable(t *testing.T) {
	s := newValidatingServer(t)
	stubProbe(t, func(ip, _ string) probeResult {
		switch ip {
		case "10.0.0.2":
			return rejected1034()
		case "10.0.0.4":
			return probeResult{state: serveRejected, detail: "HTTP 403"}
		case "10.0.0.5":
			return unreachable()
		}
		return passed()
	})
	results := mkResults(5)

	got, unverifiable := s.validateServed(results, []string{"example.com"}, nil)

	if want := []string{"10.0.0.1", "10.0.0.3", "10.0.0.2", "10.0.0.4", "10.0.0.5"}; strings.Join(ipList(got), ",") != strings.Join(want, ",") {
		t.Fatalf("结果顺序应为「可用的在前」，实际 %v", ipList(got))
	}
	if len(unverifiable) != 0 {
		t.Errorf("有候选通过校验时不应有无法校验的域名，实际 %v", unverifiable)
	}
	if u := usableIPs(got, 5); strings.Join(u, ",") != "10.0.0.1,10.0.0.3" {
		t.Errorf("可用 IP 应为 10.0.0.1,10.0.0.3，实际 %v", u)
	}
	if got[2].Served == nil || *got[2].Served || got[2].ServeErr != "example.com：Cloudflare 错误 1034" {
		t.Errorf("1034 的 IP 应标记为不可用并写明原因，实际 served=%v err=%q", got[2].Served, got[2].ServeErr)
	}
	if note := validationNote(got, unverifiable); !strings.Contains(note, "已剔除 3 个") {
		t.Errorf("校验摘要应说明剔除了 3 个 IP，实际 %q", note)
	}
}

// 所有候选都探测失败说明问题不在具体 IP（如容器网络不通）：不剔除任何结果。
func TestValidateServedKeepsEverythingWhenProbesAllFail(t *testing.T) {
	s := newValidatingServer(t)
	stubProbe(t, func(_, _ string) probeResult { return unreachable() })
	results := mkResults(3)

	got, unverifiable := s.validateServed(results, []string{"example.com"}, nil)

	if strings.Join(ipList(got), ",") != strings.Join(ipList(results), ",") {
		t.Errorf("不应剔除或重排任何结果，实际 %v", ipList(got))
	}
	for _, r := range got {
		if r.Served != nil {
			t.Errorf("没有结论时不应给结果下判断，实际 %s served=%v", r.IP, *r.Served)
		}
	}
	if !unverifiable["example.com"] {
		t.Errorf("应把探测不出结论的域名记为无法校验，实际 %v", unverifiable)
	}
}

// 探测失败（超时/连接失败）可能只是一次网络抖动：重试一次，第二次通过就保持可用；
// 边缘明确拒绝（如 1034）已有结论，不重试。
func TestValidateServedRetriesTransientFailure(t *testing.T) {
	s := newValidatingServer(t)
	var calls atomic.Int64
	stubProbe(t, func(ip, _ string) probeResult {
		if ip != "10.0.0.1" {
			return passed()
		}
		if calls.Add(1) == 1 {
			return unreachable()
		}
		return passed()
	})

	got, _ := s.validateServed(mkResults(3), []string{"example.com"}, nil)
	if u := usableIPs(got, 3); len(u) != 3 || u[0] != "10.0.0.1" {
		t.Errorf("瞬时失败的候选重试通过后应保持可用，实际 %v", u)
	}

	calls.Store(0)
	stubProbe(t, func(_, _ string) probeResult {
		calls.Add(1)
		return rejected1034()
	})
	s.validateServed(mkResults(3), []string{"example.com"}, nil)
	if calls.Load() != 3 {
		t.Errorf("边缘明确拒绝的候选不应重试，实际探测 %d 次", calls.Load())
	}
}

// 域名自身的访问策略导致的错误码与 IP 无关，不能据此剔除 IP。
func TestValidateServedDomainLevelErrorIsNotIPProblem(t *testing.T) {
	s := newValidatingServer(t)
	stubProbe(t, func(_, _ string) probeResult {
		return probeResult{state: serveRejected, code: "1020", detail: "Cloudflare 错误 1020"}
	})
	results := mkResults(3)

	got, unverifiable := s.validateServed(results, []string{"example.com"}, nil)
	if strings.Join(ipList(got), ",") != strings.Join(ipList(results), ",") || !unverifiable["example.com"] {
		t.Errorf("域名级错误不应导致剔除，实际结果 %v，无法校验 %v", ipList(got), unverifiable)
	}
}

// 靠前的候选全部被 IP 级错误拒绝时，自动向后扩大校验范围找出可用的 IP。
func TestValidateServedWidensRangeWhenTopCandidatesRejected(t *testing.T) {
	s := newValidatingServer(t)
	var calls atomic.Int64
	stubProbe(t, func(ip, _ string) probeResult {
		calls.Add(1)
		var n int
		fmt.Sscanf(ip, "10.0.0.%d", &n)
		if n <= 15 {
			return rejected1034()
		}
		return passed()
	})

	got, _ := s.validateServed(mkResults(30), []string{"example.com"}, nil)

	if u := usableIPs(got, 30); len(u) != 15 || u[0] != "10.0.0.16" {
		t.Errorf("应从后面的候选里找出 15 个可用 IP，实际 %d 个，首个 %v", len(u), u)
	}
	if n := calls.Load(); n != 10+30 {
		t.Errorf("应先探测前 10 名，全部不可用后再探测全部 30 名，实际探测 %d 次", n)
	}
}

// 候选必须能为每个可校验的域名服务。
func TestValidateServedRequiresAllDomains(t *testing.T) {
	s := newValidatingServer(t)
	stubProbe(t, func(ip, domain string) probeResult {
		if ip == "10.0.0.1" && domain == "b.example.com" {
			return rejected1034()
		}
		return passed()
	})

	got, _ := s.validateServed(mkResults(2), []string{"a.example.com", "b.example.com"}, nil)

	if u := usableIPs(got, 2); len(u) != 1 || u[0] != "10.0.0.2" {
		t.Errorf("只能为一个域名服务的 IP 不可用，实际可用 %v", u)
	}
	if !strings.HasPrefix(got[1].ServeErr, "b.example.com：") {
		t.Errorf("原因应指明是哪个域名不可用，实际 %q", got[1].ServeErr)
	}
}

// 范围外的 IP 没有经过校验：已有剔除结论时不能让它们混进写入集合。
func TestValidateServedExcludesUncheckedResults(t *testing.T) {
	s := newValidatingServer(t)
	stubProbe(t, func(ip, _ string) probeResult {
		if ip == "10.0.0.1" {
			return rejected1034()
		}
		return passed()
	})

	got, _ := s.validateServed(mkResults(15), []string{"example.com"}, nil)

	// 前 10 名里 9 个通过；第 11~15 名未经校验，不能补位
	if u := usableIPs(got, 5); len(u) != 5 || u[0] != "10.0.0.2" || u[4] != "10.0.0.6" {
		t.Errorf("写入集合应只含通过校验的 IP，实际 %v", u)
	}
	if last := got[len(got)-1]; last.Served == nil || *last.Served || last.ServeErr != errUnchecked {
		t.Errorf("范围外的结果应标记为未校验，实际 served=%v err=%q", last.Served, last.ServeErr)
	}
}

// 全部候选都被 IP 级错误拒绝：没有任何 IP 可写（由调用方保留上一次的写入并报错）。
func TestValidateServedAllRejectedYieldsNoUsableIP(t *testing.T) {
	s := newValidatingServer(t)
	stubProbe(t, func(_, _ string) probeResult { return rejected1034() })

	got, unverifiable := s.validateServed(mkResults(3), []string{"example.com"}, nil)

	if u := usableIPs(got, 1); len(u) != 0 || len(unverifiable) != 0 {
		t.Errorf("全部被拒绝时不应有可用 IP，也不应把域名记为无法校验，实际可用 %v，无法校验 %v", u, unverifiable)
	}
}

// ---- 守护协程 ----

// 生效 IP 不能再为托管域名服务（如 1034）时，用通过校验的候选替换并写入实例。
func TestWatchdogReplacesUnusableIP(t *testing.T) {
	s := newValidatingServer(t)
	s.cfg.CustomDomains = []string{"example.com"}
	s.status.Results = mkResults(4)
	s.activeIPs = []string{"10.0.0.1"}
	stubProbe(t, func(ip, domain string) probeResult {
		if domain != "example.com" {
			t.Errorf("应以托管域名做校验，实际 %q", domain)
		}
		switch ip {
		case "10.0.0.1", "10.0.0.2":
			return rejected1034()
		}
		return passed()
	})

	s.watchdogOnce()

	s.mu.Lock()
	active := append([]string(nil), s.activeIPs...)
	streak := s.failStreak
	s.mu.Unlock()
	if strings.Join(active, ",") != "10.0.0.3" || streak != 0 {
		t.Errorf("应替换为第一个可用的候选 10.0.0.3，实际生效 %v，failStreak=%d", active, streak)
	}
}

// 每个域名写入多个 IP 时：只替换失效的，其余保留，并补足到配置的数量。
func TestWatchdogReplacesOnlyDeadAndFillsUp(t *testing.T) {
	s := newValidatingServer(t)
	s.cfg.CustomDomains = []string{"example.com"}
	s.cfg.WriteCount = 2
	s.status.Results = mkResults(4)
	s.activeIPs = []string{"10.0.0.1", "10.0.0.2"}
	stubProbe(t, func(ip, _ string) probeResult {
		switch ip {
		case "10.0.0.2", "10.0.0.3":
			return rejected1034()
		}
		return passed()
	})

	s.watchdogOnce()

	s.mu.Lock()
	active := append([]string(nil), s.activeIPs...)
	s.mu.Unlock()
	if strings.Join(active, ",") != "10.0.0.1,10.0.0.4" {
		t.Errorf("应保留仍可用的 10.0.0.1 并用 10.0.0.4 补位，实际生效 %v", active)
	}
}

// 守护探测的判定：只有「边缘明确拒绝为域名服务」或「探测没成功且端口不通」才算不可用。
// 网络抖动、域名自身访问策略（1010/1020）这类得不出结论的情况，端口通就保持不动，避免误替换。
func TestWatchdogProbeUsableVerdicts(t *testing.T) {
	s := newValidatingServer(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	alivePort := ln.Addr().(*net.TCPAddr).Port
	// 取一个确定没有监听的端口：先监听再关掉
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadPort := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	cases := []struct {
		name   string
		res    probeResult
		port   int
		usable bool
	}{
		{"正常应答", passed(), alivePort, true},
		{"1034 明确拒绝（端口通也不可用）", rejected1034(), alivePort, false},
		{"1020 域名访问策略，端口通则保持", probeResult{state: serveRejected, code: "1020"}, alivePort, true},
		{"无错误码的异常应答，端口通则保持", probeResult{state: serveRejected, detail: "HTTP 502"}, alivePort, true},
		{"探测超时但端口通（网络抖动）", unreachable(), alivePort, true},
		{"探测失败且端口不通", unreachable(), deadPort, false},
		{"1020 且端口不通", probeResult{state: serveRejected, code: "1020"}, deadPort, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubProbe(t, func(_, _ string) probeResult { return tc.res })
			s.cfg.Port = tc.port
			if got := s.probeUsable("127.0.0.1", "example.com"); got != tc.usable {
				t.Errorf("判定应为 %v，实际 %v", tc.usable, got)
			}
		})
	}
}

// 域名校验对某个域名得不出结论时，守护协程对它退化为 TCP 探测，不再发起 HTTP 校验。
func TestWatchdogSkipsUnverifiableDomains(t *testing.T) {
	s := newValidatingServer(t)
	s.cfg.CustomDomains = []string{"example.com"}
	s.unverifiable = map[string]bool{"example.com": true}
	calls := 0
	stubProbe(t, func(_, _ string) probeResult {
		calls++
		return rejected1034()
	})

	if domain := s.probeDomain(1); domain != "" {
		t.Fatalf("无法校验的域名不应用于守护探测，实际 %q", domain)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s.cfg.Port = ln.Addr().(*net.TCPAddr).Port
	if !s.probeUsable("127.0.0.1", "") {
		t.Error("退化为 TCP 探测后，可达的端口应判定为可用")
	}
	if calls != 0 {
		t.Errorf("退化后不应再调用 HTTP 校验，实际调用了 %d 次", calls)
	}
}

// 多个托管域名按轮次轮流探测。
func TestProbeDomainRoundRobin(t *testing.T) {
	s := newValidatingServer(t)
	s.cfg.CustomDomains = []string{"a.example.com", "b.example.com", "*.c.example.com"}
	got := []string{s.probeDomain(1), s.probeDomain(2), s.probeDomain(3), s.probeDomain(4)}
	if strings.Join(got, ",") != "a.example.com,b.example.com,c.example.com,a.example.com" {
		t.Errorf("应按轮次轮流探测各域名，实际 %v", got)
	}
}

// ---- 写入集合 ----

// 每个域名应写入给定的全部 IP；通配域名的裸域名形式也写入同样的集合。
func TestBuildWantWritesEveryIP(t *testing.T) {
	want := buildWant([]string{"*.a.com", "b.com"}, []string{"1.1.1.1", "1.0.0.1"})
	for _, d := range []string{"*.a.com", "a.com", "b.com"} {
		if len(want[d]) != 2 || !want[d]["1.1.1.1"] || !want[d]["1.0.0.1"] {
			t.Errorf("%s 应写入两个 IP，实际 %v", d, want[d])
		}
	}
	if len(want["*.b.com"]) != 0 {
		t.Error("未包含子域的域名应清空 *. 形式")
	}
}

// ---- 实例按 id 管理（文件型实例没有地址） ----

// 文件型实例不填地址也能添加；增删查、手动重写都按 id 定位，互不串扰。
func TestFileBasedInstanceLifecycle(t *testing.T) {
	t.Setenv("DSA_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	s := newValidatingServer(t)
	dir := t.TempDir()
	fileA, fileB := filepath.Join(dir, "smartdns.conf"), filepath.Join(dir, "dnsmasq.hosts")

	tok, err := s.sessions.newSession()
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		var req *http.Request
		if body != "" {
			req = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("Authorization", "Bearer "+tok)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		out := map[string]any{}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out
	}

	// 1. 校验按类型进行
	for _, tc := range []struct{ body, wantErr string }{
		{`{"type":"smartdns"}`, "缺少受管规则文件路径"},
		{`{"type":"smartdns","rules_file":"etc/smartdns.conf"}`, "绝对路径"},
		{`{"type":"adguard"}`, "缺少实例地址"},
		{`{"type":"unknown","url":"http://a:3000"}`, "未知的 DNS 实例类型"},
	} {
		if code, out := do(http.MethodPost, "/api/instances", tc.body); code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), tc.wantErr) {
			t.Errorf("%s 应返回 400（%s），实际 %d %v", tc.body, tc.wantErr, code, out["error"])
		}
	}

	// 2. SmartDNS 实例不填地址即可添加，返回里带 id / type / rules_file
	code, out := do(http.MethodPost, "/api/instances", `{"type":"smartdns","name":"smartdns","rules_file":"`+fileA+`"}`)
	if code != http.StatusOK {
		t.Fatalf("文件型实例不填地址应能添加，实际 %d %v", code, out["error"])
	}
	idA := instanceIDByFile(t, out, fileA)
	code, _ = do(http.MethodPost, "/api/instances", `{"type":"smartdns","name":"again","rules_file":"`+fileA+`"}`)
	if code != http.StatusConflict {
		t.Errorf("同一规则文件不应重复添加，实际 %d", code)
	}
	code, out = do(http.MethodPost, "/api/instances", `{"type":"dnsmasq","name":"dnsmasq","rules_file":"`+fileB+`"}`)
	if code != http.StatusOK {
		t.Fatalf("第二个文件型实例应能添加（规则文件不同），实际 %d %v", code, out["error"])
	}
	idB := instanceIDByFile(t, out, fileB)
	if idA == "" || idB == "" || idA == idB {
		t.Fatalf("两个实例应有不同且非空的 id，实际 %q / %q", idA, idB)
	}

	// 3. 列表按类型分组展示所需的信息齐全
	_, out = do(http.MethodGet, "/api/instances", "")
	var foundA, foundB bool
	for _, item := range out["instances"].([]any) {
		m := item.(map[string]any)
		if m["id"] == idA {
			foundA = m["type"] == "smartdns" && m["rules_file"] == fileA && m["url"] == ""
		}
		if m["id"] == idB {
			foundB = m["type"] == "dnsmasq" && m["rules_file"] == fileB
		}
	}
	if !foundA || !foundB {
		t.Errorf("实例列表应带 type 与 rules_file，实际 %v", out["instances"])
	}

	// 4. 手动重写按 id 归属，不会写到别的实例上
	if code, out := do(http.MethodPost, "/api/manual-rewrites?id="+idA, `{"domain":"nas.example.com","answer":"192.168.1.50"}`); code != http.StatusOK || len(out["rewrites"].([]any)) != 1 {
		t.Fatalf("按 id 添加手动重写失败：%d %v", code, out)
	}
	s.mu.Lock()
	manualB := len(s.cfg.AdguardInstances[1].ManualRewrites)
	s.mu.Unlock()
	if manualB != 0 {
		t.Errorf("实例 A 的手动重写不应出现在实例 B 上，实际 B 有 %d 条", manualB)
	}
	if code, _ := do(http.MethodGet, "/api/rewrites?id="+idB, ""); code != http.StatusOK {
		t.Errorf("按 id 查看实例 B 的重写失败：%d", code)
	}

	// 5. 按 id 删除只影响该实例
	if code, _ := do(http.MethodDelete, "/api/instances/"+idB, ""); code != http.StatusOK {
		t.Fatalf("按 id 删除实例失败：%d", code)
	}
	if n := len(s.instances()); n != 1 || s.instances()[0].ID != idA {
		t.Errorf("删除 B 后应只剩 A，实际 %d 个实例", n)
	}
	if code, _ := do(http.MethodDelete, "/api/instances", `{"id":"no-such-id"}`); code != http.StatusNotFound {
		t.Errorf("删除不存在的实例应返回 404，实际 %d", code)
	}
}

// instanceIDByFile 在实例列表响应里按规则文件找到实例并返回其 id。
// 列表是并发生成的，顺序不固定，不能按下标取。
func instanceIDByFile(t *testing.T, out map[string]any, rulesFile string) string {
	t.Helper()
	items, _ := out["instances"].([]any)
	for _, item := range items {
		m, _ := item.(map[string]any)
		if r, _ := m["rules_file"].(string); r == rulesFile {
			id, _ := m["id"].(string)
			if id == "" {
				t.Fatalf("实例 %s 没有 id: %v", rulesFile, m)
			}
			return id
		}
	}
	t.Fatalf("响应里找不到规则文件为 %s 的实例: %v", rulesFile, out)
	return ""
}

// 添加域名后立即把它写入各实例（已有测速结果时），不必等到下一次测速。
func TestAddDomainWritesImmediately(t *testing.T) {
	t.Setenv("DSA_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	s := newValidatingServer(t)
	file := filepath.Join(t.TempDir(), "rules.conf")
	s.cfg.AdguardInstances = []config.AdguardInstance{{ID: "f1", Type: config.ProviderSmartDNS, Name: "f", RulesFile: file}}
	s.cfg.WriteCount = 1
	s.status.Results = []speedtest.Result{{IP: "104.16.1.1"}, {IP: "104.16.1.2"}}

	tok, err := s.sessions.newSession()
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/domains", strings.NewReader(`{"domain":"example.com"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer "+tok)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}

	// 写入在后台进行：等规则文件里出现新域名的记录
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, _ := os.ReadFile(file)
		if strings.Contains(string(data), "address /example.com/104.16.1.1\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("添加域名后应立即写入实例，规则文件内容:\n%s", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// 删除域名只清掉该域名的记录：文件型实例里其余域名与自定义重写必须原样保留。
// 回归：曾以「仅含该域名的期望集合」整表重发，把文件型实例的其余规则一并清空，直到下次测速才恢复。
func TestRemoveDomainKeepsOtherRules(t *testing.T) {
	t.Setenv("DSA_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	s := newValidatingServer(t)
	file := filepath.Join(t.TempDir(), "rules.conf")
	inst := config.AdguardInstance{ID: "f1", Type: config.ProviderSmartDNS, Name: "f", RulesFile: file,
		ManualRewrites: []config.ManualRewrite{{Domain: "nas.example.com", Answer: "192.168.1.50"}}}
	s.cfg.AdguardInstances = []config.AdguardInstance{inst}
	s.cfg.CustomDomains = []string{"a.example.com", "b.example.com"}
	s.cfg.WriteCount = 1
	s.status.Results = []speedtest.Result{{IP: "104.16.1.1"}}

	// 先按完整期望写好规则文件
	want := wantForInstance(s.managedDomains(), s.ipsToWrite(), inst)
	if _, err := s.providerFor(inst).ReplaceRewrites(want); err != nil {
		t.Fatal(err)
	}

	tok, err := s.sessions.newSession()
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodDelete, "/api/domains/a.example.com", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer "+tok)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}

	// 清理在后台进行：等被删域名的记录从文件里消失
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, _ := os.ReadFile(file)
		if !strings.Contains(string(data), "a.example.com") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("被删域名的记录应清除，规则文件内容:\n%s", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	data, _ := os.ReadFile(file)
	for _, gone := range []string{"address /b.example.com/104.16.1.1\n", "address /nas.example.com/192.168.1.50\n"} {
		if !strings.Contains(string(data), gone) {
			t.Errorf("删除域名不应影响其余规则，规则文件里缺少 %q:\n%s", gone, data)
		}
	}
}

// ---- Technitium 实例（记录按名字分布在各域名的 zone 里） ----

// tMockRec 模拟服务器里的一条记录（字段名与 Technitium 的响应一致）。
type tMockRec struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Disabled bool   `json:"disabled"`
	Comments string `json:"comments"`
	RData    struct {
		IPAddress string `json:"ipAddress"`
	} `json:"rData"`
}

// newTechnitiumWebMock web 层测试用的 Technitium 最小模拟：只有一个 zone，记录存在内存里。
// 响应结构与官方文档一致：zones/list → response.zones，records/get → response.records。
func newTechnitiumWebMock(t *testing.T, zone string, initial ...tMockRec) (*httptest.Server, func() []tMockRec) {
	t.Helper()
	var mu sync.Mutex
	recs := append([]tMockRec(nil), initial...)
	snapshot := func() []tMockRec {
		mu.Lock()
		defer mu.Unlock()
		return append([]tMockRec(nil), recs...)
	}

	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, status string, response any, errMsg string) {
		body := map[string]any{"status": status, "response": response}
		if errMsg != "" {
			delete(body, "response")
			body["errorMessage"] = errMsg
			w.WriteHeader(http.StatusBadRequest)
		}
		_ = json.NewEncoder(w).Encode(body)
	}
	zones := []map[string]any{{"name": zone, "type": "Primary", "internal": false, "disabled": false}}
	mux.HandleFunc("/api/zones/list", func(w http.ResponseWriter, _ *http.Request) {
		write(w, "ok", map[string]any{"zones": zones}, "")
	})
	mux.HandleFunc("/api/zones/records/get", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("zone") != zone {
			write(w, "error", nil, "No such zone was found")
			return
		}
		write(w, "ok", map[string]any{"records": snapshot()}, "")
	})
	mux.HandleFunc("/api/zones/records/add", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var rec tMockRec
		rec.Name, rec.Type, rec.Comments = q.Get("domain"), q.Get("type"), q.Get("comments")
		rec.RData.IPAddress = q.Get("ipAddress")
		mu.Lock()
		recs = append(recs, rec)
		mu.Unlock()
		write(w, "ok", nil, "")
	})
	mux.HandleFunc("/api/zones/records/delete", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		defer mu.Unlock()
		for i, x := range recs {
			if x.Name == q.Get("domain") && x.Type == q.Get("type") && x.RData.IPAddress == q.Get("ipAddress") {
				recs = append(recs[:i], recs[i+1:]...)
				write(w, "ok", nil, "")
				return
			}
		}
		write(w, "error", nil, "No such record was found")
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, snapshot
}

// Technitium 实例：托管名字上已有用户自己的地址记录时，添加实例返回 409 且不提供「导入」选项
// （要替换的正是托管名字自己的记录）；确认接管后标记落库，后续同步替换记录，列表一致性随之变为已同步。
func TestTechnitiumInstanceLifecycle(t *testing.T) {
	t.Setenv("DSA_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	s := newValidatingServer(t)
	s.cfg.CustomDomains = []string{"openrouter.ai"}

	var foreign tMockRec
	foreign.Name, foreign.Type, foreign.RData.IPAddress = "openrouter.ai", "A", "9.9.9.9"
	srv, records := newTechnitiumWebMock(t, "openrouter.ai", foreign)

	tok, err := s.sessions.newSession()
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		var req *http.Request
		if body != "" {
			req = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("Authorization", "Bearer "+tok)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		out := map[string]any{}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out
	}
	instanceBody := func(extra string) string {
		return `{"type":"technitium","name":"tdns","url":"` + srv.URL + `","password":"tok"` + extra + `}`
	}
	firstInstance := func(out map[string]any) map[string]any {
		items, _ := out["instances"].([]any)
		if len(items) != 1 {
			t.Fatalf("应只有 1 个实例，实际 %v", out["instances"])
		}
		m, _ := items[0].(map[string]any)
		return m
	}

	// 1. 未确认接管：409，列出外部记录，且不提供「导入为自定义重写」
	code, out := do(http.MethodPost, "/api/instances", instanceBody(""))
	if code != http.StatusConflict {
		t.Fatalf("托管名字上已有外部记录时应返回 409，实际 %d %v", code, out["error"])
	}
	if imp, _ := out["importable"].(bool); imp {
		t.Error("Technitium 上待替换的正是托管名字自己的记录，不应提供「导入为自定义重写」")
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "Technitium") {
		t.Errorf("提示应说明是 Technitium 上的现有地址记录，实际 %q", msg)
	}
	if rw, _ := out["rewrites"].([]any); len(rw) != 1 {
		t.Errorf("应列出那条外部记录，实际 %v", out["rewrites"])
	}

	// 2. 确认接管后可添加；即使提交的是 import 也按覆盖处理，确认结果落库
	code, out = do(http.MethodPost, "/api/instances", instanceBody(`,"adopt":"import"`))
	if code != http.StatusOK {
		t.Fatalf("确认接管后应能添加，实际 %d %v", code, out["error"])
	}
	id, _ := firstInstance(out)["id"].(string)
	if insts := s.instances(); len(insts) != 1 || !insts[0].Adopted || insts[0].Adopt != "" || insts[0].ID != id {
		t.Errorf("确认接管应落库为 adopted，实际 %+v", insts)
	}

	// 3. 期望写入测速结果，实例上却还是外部记录：列表应报「有差异」
	s.status.Results = []speedtest.Result{{IP: "104.16.1.1"}}
	_, out = do(http.MethodGet, "/api/instances", "")
	if item := firstInstance(out); item["sync"] != "drift" {
		t.Errorf("实例记录与期望不一致时应报有差异，实际 %v", item)
	}

	// 4. 同步后记录被替换为本工具写入的，列表变为已同步
	inst := s.instances()[0]
	if _, err := s.providerFor(inst).ReplaceRewrites(
		wantForInstance(s.managedDomains(), []string{"104.16.1.1"}, inst)); err != nil {
		t.Fatal(err)
	}
	got := records()
	if len(got) != 1 || got[0].RData.IPAddress != "104.16.1.1" || got[0].Comments == "" {
		t.Errorf("外部记录应被替换为本工具写入的记录，实际 %+v", got)
	}
	_, out = do(http.MethodGet, "/api/instances", "")
	if item := firstInstance(out); item["sync"] != "synced" || item["rules"] != float64(1) {
		t.Errorf("同步后应显示已同步、1 条规则，实际 %v", item)
	}
	_, out = do(http.MethodGet, "/api/rewrites?id="+id, "")
	rw, _ := out["rewrites"].([]any)
	if len(rw) != 1 {
		t.Errorf("查看重写应列出 1 条记录，实际 %v", out)
	} else if m, _ := rw[0].(map[string]any); m["answer"] != "104.16.1.1" || m["domain"] != "openrouter.ai" {
		t.Errorf("记录内容不符: %v", m)
	}
}
