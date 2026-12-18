package web

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/neon9809/cf-dns-select/speedtest"
)

const (
	// validateCandidates 测速后参与域名校验的候选 IP 数量；这些候选全部不可用时自动向后扩大到
	// validateMaxCandidates，避免用户的 IP 段里靠前的节点恰好都不能用时就直接判失败。
	validateCandidates    = 10
	validateMaxCandidates = 100
	// probeTimeout 单次探测的超时时间。
	probeTimeout = 5 * time.Second
	// probeWorkers 探测并发数上限。
	probeWorkers = 16
)

// errUnchecked 该结果没有参与域名校验（排名在校验范围之外）。
const errUnchecked = "未校验"

// serveState 一次探测的结论。
type serveState int

const (
	serveOK          serveState = iota // 200：该边缘 IP 能为这个域名提供服务
	serveRejected                      // 边缘明确拒绝（如 1034 Edge IP Restricted）
	serveUnreachable                   // 连接失败或超时，无法判断
)

// domainLevelErrors 这些 Cloudflare 错误码取决于域名自身的访问策略而不是 IP，
// 不能据此判定某个 IP 不可用。
var domainLevelErrors = map[string]bool{"1010": true, "1015": true, "1020": true}

var (
	reErrTag = regexp.MustCompile(`cf-error-code">\s*(\d{3,4})`)
	// 边缘对非浏览器客户端返回纯文本的 "error code: 1034"，对浏览器返回带 cf-error-code 的 HTML 错误页
	reErrTrace = regexp.MustCompile(`(?im)error[ -]code:\s*(\d{3,4})`)
	reErrTitle = regexp.MustCompile(`<title>[^<]*?\b(\d{3,4})\b`)
)

// probeResult 一次探测的结论：code 是 Cloudflare 的错误码（仅边缘明确拒绝时有值），detail 是展示用短语。
type probeResult struct {
	state  serveState
	code   string
	detail string
}

// probeServing 直连 ip、以 domain 作为 SNI 和 Host 请求 /cdn-cgi/trace，判断该边缘 IP 是否为
// 这个域名提供服务。/cdn-cgi/trace 由 Cloudflare 边缘直接应答、不经过源站，域名是否可用与
// 源站状态无关；端口通却不为该域名服务的节点（测速时用的是通用测速地址，所以能通过）在这里
// 会返回错误页。
func probeServing(port int, ip, domain string, timeout time.Duration) probeResult {
	dialer := &net.Dialer{Timeout: timeout}
	transport := &http.Transport{
		DisableKeepAlives: true,
		// 直连被测 IP：模拟的是用户设备访问该域名的真实路径
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip, strconv.Itoa(port)))
		},
		TLSClientConfig: &tls.Config{ServerName: domain, MinVersion: tls.VersionTLS12},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: timeout}

	req, err := http.NewRequest(http.MethodGet, "https://"+domain+"/cdn-cgi/trace", nil)
	if err != nil {
		return probeResult{state: serveUnreachable, detail: "域名无效"}
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_12_6) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/98.0.4758.80 Safari/537.36")
	resp, err := client.Do(req)
	if err != nil {
		return probeResult{state: serveUnreachable, detail: conciseErr(err)}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
	if resp.StatusCode == http.StatusOK {
		return probeResult{state: serveOK}
	}
	code := cloudflareErrorCode(string(body))
	detail := fmt.Sprintf("HTTP %d", resp.StatusCode)
	if code != "" {
		detail = "Cloudflare 错误 " + code
	}
	return probeResult{state: serveRejected, code: code, detail: detail}
}

// probeFn 实际执行的探测函数；测试中替换它来模拟 200 / 1034 / 超时等各种应答。
var probeFn = probeServing

// cloudflareErrorCode 从 Cloudflare 错误页里提取错误码；不是错误页时返回空串。
func cloudflareErrorCode(body string) string {
	for _, re := range []*regexp.Regexp{reErrTag, reErrTrace, reErrTitle} {
		if m := re.FindStringSubmatch(body); m != nil {
			return m[1]
		}
	}
	return ""
}

// conciseErr 把网络错误压缩成适合界面展示的短语。
func conciseErr(err error) string {
	var derr *net.DNSError
	if errors.As(err, &derr) {
		if derr.IsNotFound {
			return "域名无法解析"
		}
		if derr.IsTimeout {
			return "域名解析超时"
		}
		return "域名解析失败"
	}
	var nerr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &nerr) && nerr.Timeout()) {
		return "超时"
	}
	var certInvalid x509.CertificateInvalidError
	var certUnknown x509.UnknownAuthorityError
	var certHost x509.HostnameError
	if errors.As(err, &certInvalid) || errors.As(err, &certUnknown) || errors.As(err, &certHost) {
		return "TLS 证书校验失败"
	}
	msg := strings.TrimSpace(strings.ReplaceAll(err.Error(), "\n", " "))
	if i := strings.LastIndex(msg, ": "); i >= 0 {
		msg = msg[i+2:]
	}
	if r := []rune(msg); len(r) > 60 {
		msg = string(r[:60]) + "…"
	}
	return msg
}

// bareDomains 把托管域名列表整理成用于探测的域名集合：去掉 *. 前缀、小写、去重。
func bareDomains(customDomains []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(customDomains))
	for _, d := range customDomains {
		d = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(d), "*.")))
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return out
}

// validateServed 对排名靠前的候选 IP 做域名校验，返回重排后的结果与「无法校验」的域名集合。
//
// 结果顺序：通过校验的保持原排名排在前面，未通过的排在其后（Served=false 并记录原因，
// 界面上可见，但不参与写入与故障替换）。
//
// 只有当某个域名存在「能通过校验」或「被 IP 级错误拒绝」的候选时才会剔除结果——若所有候选都
// 探测失败，说明问题不在具体 IP（容器网络不通、域名屏蔽了探测路径），此时不做任何剔除，
// 避免把本来可用的结果全部丢掉。
func (s *Server) validateServed(results []speedtest.Result, customDomains []string, onProgress speedtest.ProgressFunc) ([]speedtest.Result, map[string]bool) {
	domains := bareDomains(customDomains)
	if len(domains) == 0 || len(results) == 0 {
		return results, nil
	}

	limit := validateCandidates
	if limit > len(results) {
		limit = len(results)
	}
	var probes [][]probeResult
	for {
		probes = probeBatch(s.probePort(), results, domains, limit, onProgress)
		if hasPassed(probes) || limit >= len(results) || limit >= validateMaxCandidates {
			break
		}
		fmt.Printf("[域名校验] 前 %d 名候选均不可用，继续向后扩大校验范围...\n", limit)
		limit = len(results)
		if limit > validateMaxCandidates {
			limit = validateMaxCandidates
		}
	}
	n := len(probes)

	// 每个域名是否能有结论
	verifiable := make([]bool, len(domains))
	unverifiable := map[string]bool{}
	for j := range domains {
		for i := 0; i < n; i++ {
			if p := probes[i][j]; p.state == serveOK || (p.state == serveRejected && !domainLevelErrors[p.code]) {
				verifiable[j] = true
			}
		}
		if !verifiable[j] {
			unverifiable[domains[j]] = true
		}
	}
	if !anyTrue(verifiable) {
		fmt.Printf("[域名校验] 无法校验 %s：所有候选 IP 的探测都未成功，本轮不剔除任何结果\n",
			strings.Join(domains, ", "))
		return results, unverifiable
	}

	// 候选必须能为每个可校验的域名服务才算可用
	rejected := 0
	usable := make([]speedtest.Result, 0, len(results))
	unusable := make([]speedtest.Result, 0, len(results))
	for i := range results {
		r := results[i]
		if i >= n {
			// 校验范围内已经有结论，范围外的 IP 没有经过校验，不参与写入
			ok := false
			r.Served, r.ServeErr = &ok, errUnchecked
			unusable = append(unusable, r)
			continue
		}
		reason := ""
		for j := range domains {
			if verifiable[j] && probes[i][j].state != serveOK {
				reason = domains[j] + "：" + probes[i][j].detail
				break
			}
		}
		ok := reason == ""
		r.Served = &ok
		if ok {
			usable = append(usable, r)
			continue
		}
		r.ServeErr = reason
		rejected++
		unusable = append(unusable, r)
	}
	if rejected > 0 {
		fmt.Printf("[域名校验] 剔除 %d 个不能为托管域名提供服务的候选 IP，可用候选 %d 个\n", rejected, len(usable))
	}

	return append(usable, unusable...), unverifiable
}

// hasPassed 判断是否至少有一个候选为至少一个域名通过了校验。
func hasPassed(probes [][]probeResult) bool {
	for _, row := range probes {
		for _, p := range row {
			if p.state == serveOK {
				return true
			}
		}
	}
	return false
}

func anyTrue(flags []bool) bool {
	for _, f := range flags {
		if f {
			return true
		}
	}
	return false
}

// probeBatch 对前 limit 个候选 IP × 全部域名并发探测，返回 probes[候选][域名]。
func probeBatch(port int, results []speedtest.Result, domains []string, limit int, onProgress speedtest.ProgressFunc) [][]probeResult {
	probes := make([][]probeResult, limit)
	var done atomic.Int64
	total := limit * len(domains)
	report := func() {
		if onProgress != nil {
			onProgress(speedtest.Progress{Phase: "validate", PhaseLabel: "校验候选 IP 能否服务托管域名",
				Current: int(done.Load()), Total: total})
		}
	}
	report()

	var wg sync.WaitGroup
	sem := make(chan struct{}, probeWorkers)
	for i := 0; i < limit; i++ {
		probes[i] = make([]probeResult, len(domains))
		for j := range domains {
			wg.Add(1)
			sem <- struct{}{}
			go func(i, j int) {
				defer wg.Done()
				defer func() { <-sem }()
				res := probeFn(port, results[i].IP, domains[j], probeTimeout)
				if res.state == serveUnreachable {
					// 连接失败/超时本身得不出结论：重试一次，避免把一次网络抖动当成「该 IP 不可用」剔除
					res = probeFn(port, results[i].IP, domains[j], probeTimeout)
				}
				probes[i][j] = res // 每个 goroutine 只写自己的格子，无需加锁
				done.Add(1)
				report()
			}(i, j)
		}
	}
	wg.Wait()
	return probes
}

// validationNote 生成界面展示的校验摘要；没有需要说明的情况时返回空串。
func validationNote(results []speedtest.Result, unverifiable map[string]bool) string {
	var parts []string
	rejected := 0
	for _, r := range results {
		if r.Served != nil && !*r.Served && r.ServeErr != errUnchecked {
			rejected++
		}
	}
	if rejected > 0 {
		parts = append(parts, fmt.Sprintf("已剔除 %d 个不能为托管域名提供服务的 IP（原因见测速结果）", rejected))
	}
	if len(unverifiable) > 0 {
		names := make([]string, 0, len(unverifiable))
		for d := range unverifiable {
			names = append(names, d)
		}
		sort.Strings(names)
		parts = append(parts, "无法校验 "+strings.Join(names, "、")+"（所有候选 IP 的探测都未成功，本轮未做剔除）")
	}
	return strings.Join(parts, "；")
}

// probePort 返回探测与测速使用的端口。
func (s *Server) probePort() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.Port <= 0 {
		return 443
	}
	return s.cfg.Port
}

// verifiableDomainsLocked 返回可用于判断 IP 是否可用的托管域名（已排除无法校验的）。调用方需持有 s.mu。
func (s *Server) verifiableDomainsLocked() []string {
	var out []string
	for _, d := range bareDomains(s.cfg.CustomDomains) {
		if !s.unverifiable[d] {
			out = append(out, d)
		}
	}
	return out
}

// probeDomain 返回本轮守护探测使用的托管域名（多个域名按轮次轮流，避免每分钟对
// 所有域名 × 所有 IP 发起请求）；没有可校验的域名时返回空串。
func (s *Server) probeDomain(tick int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	domains := s.verifiableDomainsLocked()
	if len(domains) == 0 {
		return ""
	}
	return domains[(tick-1)%len(domains)]
}

// ipLevelRejection 判断一次探测是否给出了「这个 IP 不能为该域名服务」的明确结论：
// 边缘返回了错误页，且错误码与 IP 相关（如 1034 Edge IP Restricted）。
// 取决于域名自身访问策略的错误码（1010/1015/1020）和没有错误码的应答（如临时的 5xx）都不算。
func ipLevelRejection(res probeResult) bool {
	return res.state == serveRejected && res.code != "" && !domainLevelErrors[res.code]
}

// probeUsable 判断 IP 当前是否仍能使用：有可校验的托管域名时做 HTTP 级校验
// （能发现 1034 这类「端口通、却不为域名服务」的节点），否则退化为 TCP 可达性探测。
//
// 只有两种情况判定为不可用：边缘明确拒绝为该域名服务；HTTP 探测没成功且端口也不通。
// 连接失败/超时可能只是网络抖动，1010/1020 这类错误换 IP 也一样——这些得不出结论的情况
// 退化为 TCP 探测，避免把正在正常使用的 IP 误替换掉。
func (s *Server) probeUsable(ip, domain string) bool {
	if domain == "" {
		return s.probeAlive(ip)
	}
	res := probeFn(s.probePort(), ip, domain, probeTimeout)
	if res.state == serveOK {
		return true
	}
	if ipLevelRejection(res) {
		fmt.Printf("[守护] %s 不能为 %s 提供服务（%s）\n", ip, domain, res.detail)
		return false
	}
	if s.probeAlive(ip) {
		return true
	}
	fmt.Printf("[守护] %s 的探测未成功（%s）且端口不可达，判定为不可用\n", ip, res.detail)
	return false
}
