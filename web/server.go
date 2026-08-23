// Package web 提供 dashboard 的 HTTP API 与内嵌 Web UI。
package web

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/neon9809/cf-dns-select/adguard"
	"github.com/neon9809/cf-dns-select/config"
	"github.com/neon9809/cf-dns-select/speedtest"
)

//go:embed static
var staticFS embed.FS

// version 由构建时 -ldflags 注入。
var version = "dev"

// Status 是 dashboard 首页展示的运行状态。
type Status struct {
	Running        bool               `json:"running"`
	LastRunTime    string             `json:"last_run_time"`
	LastError      string             `json:"last_error,omitempty"`
	BestIP         string             `json:"best_ip,omitempty"`
	BestDelayMs    float64            `json:"best_delay_ms,omitempty"`
	BestSpeedMBps  float64            `json:"best_speed_mbps,omitempty"`
	BestColo       string             `json:"best_colo,omitempty"`
	Results        []speedtest.Result `json:"results,omitempty"`
	WrittenDomains []WrittenDomain    `json:"written_domains,omitempty"`
}

// WrittenDomain 记录一次测速后写入了哪些实例/域名的重写规则。
type WrittenDomain struct {
	Instance string `json:"instance"` // AdGuard 实例名
	Domain   string `json:"domain"`
	Answer   string `json:"answer"`
	Time     string `json:"time"`
	Error    string `json:"error,omitempty"`
}

// Server 是 dashboard 服务。
type Server struct {
	cfg *config.Config

	password     string        // Dashboard 登录密码（首次启动随机生成并打印到日志）
	allowedCIDRs *cidrList     // 允许访问的来源网段（必须显式配置）
	sessions     *sessionStore // 会话存储

	mu       sync.Mutex // 保护 cfg / status / running / scheduler
	status   Status
	running  bool
	stopChan chan struct{}
	ticker   *time.Ticker
}

// New 创建 dashboard 服务。
// password 为空时自动生成随机密码（调用方负责打印到日志）；
// cidrs 为必须显式配置的来源白名单。
func New(cfg *config.Config, password string, cidrs *cidrList) (*Server, error) {
	if password == "" {
		return nil, fmt.Errorf("Dashboard 登录密码不能为空")
	}
	s := &Server{
		cfg:          cfg,
		password:     password,
		allowedCIDRs: cidrs,
		sessions:     newSessionStore(),
	}
	s.status.Results = []speedtest.Result{}
	s.status.WrittenDomains = []WrittenDomain{}
	return s, nil
}

// Handler 返回全部路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// 公开路由：登录、健康检查、静态资源
	mux.HandleFunc("/api/login", s.handleLogin)
	mux.HandleFunc("/api/health", s.handleHealth)
	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle("/", http.FileServer(http.FS(sub)))

	// 鉴权路由：全部 API
	mux.Handle("/api/status", s.authMiddleware(s.handleStatus))
	mux.Handle("/api/config", s.authMiddleware(s.handleConfig))
	mux.Handle("/api/run", s.authMiddleware(s.handleRun))
	mux.Handle("/api/domains", s.authMiddleware(s.handleDomains))
	mux.Handle("/api/instances", s.authMiddleware(s.handleInstances))
	mux.Handle("/api/test-instance", s.authMiddleware(s.handleTestInstance))
	mux.Handle("/api/rewrites", s.authMiddleware(s.handleRewrites))

	return mux
}

// writeJSON 输出 JSON 响应。
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// handleHealth 无需鉴权的只读健康检查端点（供容器 HEALTHCHECK / 负载均衡探测）。
// 只返回进程存活状态，不暴露任何配置或运行数据。
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": version})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	st := s.status
	st.Running = s.running // P0-4：把内部 running 同步进响应
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, st)
}

// handleConfig GET 返回脱敏配置，POST 更新配置。
func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		snap := s.cfg.Sanitized() // P0-1：密码脱敏
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, snap)
	case http.MethodPost:
		var in config.Config
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.mu.Lock()
		s.cfg.ApplyUpdate(in) // 零值回填 + 密码保留语义
		err := s.cfg.Save()
		interval := s.cfg.IntervalMinutes
		runOnStart := s.cfg.RunOnStart
		s.mu.Unlock()
		if err != nil { // H-4：Save 错误可见化
			log.Printf("[错误] 配置保存失败: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "配置保存失败: " + err.Error()})
			return
		}
		// 重启定时器以应用新的间隔
		s.restartScheduler()
		_ = runOnStart
		writeJSON(w, http.StatusOK, map[string]any{"message": "配置已保存", "interval_minutes": interval})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleRun 手动触发一次测速 + 写入。
func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "测速正在进行中"})
		return
	}
	s.running = true
	s.mu.Unlock()

	go func() {
		defer func() {
			s.mu.Lock()
			s.running = false
			s.mu.Unlock()
		}()
		s.runOnce()
	}()
	writeJSON(w, http.StatusOK, map[string]string{"message": "测速已开始"})
}

// handleDomains 管理额外域名列表。DELETE 支持路径参数 /api/domains/{name}（M-8），
// 同时兼容请求体 JSON。
func (s *Server) handleDomains(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		domains := append([]string(nil), s.cfg.CustomDomains...)
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"domains": domains})
	case http.MethodPost:
		var in struct {
			Domain string `json:"domain"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.Domain) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少 domain 字段"})
			return
		}
		domain := normalizeDomain(in.Domain)
		s.mu.Lock()
		exists := false
		for _, d := range s.cfg.CustomDomains {
			if d == domain {
				exists = true
				break
			}
		}
		if !exists {
			s.cfg.CustomDomains = append(s.cfg.CustomDomains, domain)
		}
		saveErr := s.cfg.Save()
		domains := append([]string(nil), s.cfg.CustomDomains...)
		s.mu.Unlock()
		reportSaveError(w, saveErr)
		writeJSON(w, http.StatusOK, map[string]any{"domains": domains})
	case http.MethodDelete:
		// 路径参数优先：/api/domains/example.com
		domain := strings.TrimPrefix(r.URL.Path, "/api/domains/")
		if domain == "" {
			var in struct {
				Domain string `json:"domain"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err == nil {
				domain = in.Domain
			}
		}
		domain = normalizeDomain(domain)
		if domain == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少 domain"})
			return
		}
		s.mu.Lock()
		out := s.cfg.CustomDomains[:0]
		for _, d := range s.cfg.CustomDomains {
			if d != domain {
				out = append(out, d)
			}
		}
		s.cfg.CustomDomains = out
		saveErr := s.cfg.Save()
		domains := append([]string(nil), s.cfg.CustomDomains...)
		s.mu.Unlock()
		reportSaveError(w, saveErr)
		writeJSON(w, http.StatusOK, map[string]any{"domains": domains})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// InstanceStatus 描述一个 AdGuard 实例的连接状态。
type InstanceStatus struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Rules  int    `json:"rules,omitempty"` // 当前重写规则数量
}

// handleInstances GET 列出全部实例及连通性；POST 添加实例；DELETE 删除实例。
func (s *Server) handleInstances(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.writeInstanceList(w)
	case http.MethodPost:
		var in config.AdguardInstance
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		in.Name = strings.TrimSpace(in.Name)
		in.URL = strings.TrimRight(strings.TrimSpace(in.URL), "/")
		if in.URL == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少 url 字段"})
			return
		}
		if !strings.HasPrefix(in.URL, "http://") && !strings.HasPrefix(in.URL, "https://") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url 必须以 http:// 或 https:// 开头"})
			return
		}
		s.mu.Lock()
		dup := false
		for _, inst := range s.cfg.AdguardInstances {
			if inst.URL == in.URL {
				dup = true
				break
			}
		}
		if dup {
			s.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]string{"error": "该 URL 的实例已存在"})
			return
		}
		if in.Name == "" {
			in.Name = fmt.Sprintf("实例-%d", len(s.cfg.AdguardInstances)+1)
		}
		s.cfg.AdguardInstances = append(s.cfg.AdguardInstances, in)
		saveErr := s.cfg.Save()
		s.mu.Unlock()
		reportSaveError(w, saveErr)
		s.writeInstanceList(w)
	case http.MethodDelete:
		url := strings.TrimPrefix(r.URL.Path, "/api/instances")
		if url == "" {
			var in struct {
				URL string `json:"url"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err == nil {
				url = in.URL
			}
		}
		url = strings.TrimRight(strings.TrimSpace(url), "/")
		s.mu.Lock()
		out := s.cfg.AdguardInstances[:0]
		for _, inst := range s.cfg.AdguardInstances {
			if inst.URL != url {
				out = append(out, inst)
			}
		}
		s.cfg.AdguardInstances = out
		saveErr := s.cfg.Save()
		s.mu.Unlock()
		reportSaveError(w, saveErr)
		s.writeInstanceList(w)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// instances 返回实例快照（调用方需持锁或接受快照语义）。
func (s *Server) instances() []config.AdguardInstance {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]config.AdguardInstance(nil), s.cfg.AdguardInstances...)
}

// writeInstanceList 检查每个实例连通性后输出列表。
func (s *Server) writeInstanceList(w http.ResponseWriter) {
	insts := s.instances()
	result := make([]InstanceStatus, 0, len(insts))
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, inst := range insts {
		wg.Add(1)
		go func(i config.AdguardInstance) {
			defer wg.Done()
			st := InstanceStatus{Name: i.Name, URL: i.URL}
			c := adguard.New(i.URL, i.Username, i.Password)
			list, err := c.ListRewrites()
			if err != nil {
				st.Error = err.Error()
			} else {
				st.OK = true
				st.Rules = len(list)
			}
			mu.Lock()
			result = append(result, st)
			mu.Unlock()
		}(inst)
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{"instances": result})
}

// handleTestInstance 测试单个 AdGuard Home 实例连接（不保存）。
func (s *Server) handleTestInstance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var in config.AdguardInstance
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	c := adguard.New(strings.TrimRight(strings.TrimSpace(in.URL), "/"), in.Username, in.Password)
	if _, err := c.ListRewrites(); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleRewrites 列出某个 AdGuard Home 实例当前的重写规则（?url= 指定，缺省第一个）。
func (s *Server) handleRewrites(w http.ResponseWriter, r *http.Request) {
	wantURL := strings.TrimRight(strings.TrimSpace(r.URL.Query().Get("url")), "/")
	insts := s.instances()
	var chosen *config.AdguardInstance
	for i := range insts {
		if wantURL == "" || insts[i].URL == wantURL {
			chosen = &insts[i]
			break
		}
	}
	if chosen == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "未找到指定实例"})
		return
	}
	c := adguard.New(chosen.URL, chosen.Username, chosen.Password)
	list, err := c.ListRewrites()
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rewrites": list})
}

// runOnce 执行一次完整流程：测速 -> 取最快 IP -> 写入所有实例的所有目标域名重写。
func (s *Server) runOnce() {
	s.mu.Lock()
	cfg := s.cfg.Clone()
	s.mu.Unlock()

	start := time.Now()
	fmt.Printf("\n[%s] 开始测速...\n", start.Format("2006-01-02 15:04:05"))

	results, err := speedtest.Run(speedtest.Options{
		IPFile:          cfg.IPFile,
		Port:            cfg.Port,
		Httping:         cfg.Httping,
		CFColo:          cfg.CFColo,
		MaxDelayMs:      cfg.MaxDelay,
		MinSpeedMBps:    cfg.MinSpeed,
		TestCount:       cfg.TestCount,
		PingTimes:       cfg.PingTimes,
		Routines:        cfg.Routines,
		TestAll:         cfg.TestAll,
		DisableDownload: cfg.DisableDownload,
	})

	now := time.Now().Format("2006-01-02 15:04:05")
	st := Status{
		Running:        false,
		LastRunTime:    now,
		Results:        []speedtest.Result{},
		WrittenDomains: []WrittenDomain{},
	}
	if err != nil {
		st.LastError = err.Error()
		s.mu.Lock()
		s.status = st
		s.mu.Unlock()
		fmt.Printf("[%s] 测速失败: %v\n", now, err)
		return
	}
	st.Results = results
	best, ok := speedtest.Best(results)
	if !ok {
		st.LastError = "没有可用结果"
		s.mu.Lock()
		s.status = st
		s.mu.Unlock()
		return
	}
	st.BestIP = best.IP
	st.BestDelayMs = best.DelayMs
	st.BestSpeedMBps = best.SpeedMBps
	st.BestColo = best.Colo

	// 组装要写入重写的域名列表：主域名 + 自定义域名
	domains := []string{}
	if cfg.RewriteDomain != "" {
		domains = append(domains, strings.TrimSpace(cfg.RewriteDomain))
	}
	domains = append(domains, cfg.CustomDomains...)

	// 写入全部 AdGuard Home 实例（互为备份）
	fmt.Printf("[%s] 最快 IP: %s，开始写入 %d 个 AdGuard Home 实例 × %d 个域名...\n",
		now, best.IP, len(cfg.AdguardInstances), len(domains))
	for _, inst := range cfg.AdguardInstances {
		client := adguard.New(inst.URL, inst.Username, inst.Password)
		for _, d := range domains {
			err := client.SetRewrite(d, best.IP)
			wd := WrittenDomain{
				Instance: inst.Name,
				Domain:   d,
				Answer:   best.IP,
				Time:     now,
			}
			if err != nil {
				wd.Error = err.Error()
				fmt.Printf("[%s] [%s] 写入重写 %s -> %s 失败: %v\n", now, inst.Name, d, best.IP, err)
			} else {
				fmt.Printf("[%s] [%s] 已写入重写 %s -> %s\n", now, inst.Name, d, best.IP)
			}
			st.WrittenDomains = append(st.WrittenDomains, wd)
		}
	}

	// 持久化最近结果
	s.mu.Lock()
	s.cfg.LastResultIP = best.IP
	s.cfg.LastResultTime = now
	saveErr := s.cfg.Save()
	s.status = st
	s.mu.Unlock()
	if saveErr != nil {
		log.Printf("[错误] 配置保存失败: %v", saveErr)
	}

	fmt.Printf("[%s] 测速完成，最快 IP: %s (延迟 %.1fms, 速度 %.2f MB/s)，共写入 %d 条\n",
		now, best.IP, best.DelayMs, best.SpeedMBps, len(st.WrittenDomains))
}

// RunOnceAndWait 执行一次测速并写入后返回（供 -once 模式 / cron 使用）。
func (s *Server) RunOnceAndWait() {
	s.runOnce()
}

// StartScheduler 启动定时测速；若配置了 run_on_start 则立即执行一次（M-7）。
func (s *Server) StartScheduler() {
	s.restartScheduler()

	s.mu.Lock()
	runOnStart := s.cfg.RunOnStart
	busy := s.running
	if runOnStart && !busy {
		s.running = true
	}
	s.mu.Unlock()
	if runOnStart && !busy {
		go func() {
			defer func() {
				s.mu.Lock()
				s.running = false
				s.mu.Unlock()
			}()
			s.runOnce()
		}()
	}
}

// restartScheduler 根据当前配置的间隔重启定时器。
func (s *Server) restartScheduler() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopChan != nil {
		close(s.stopChan)
		s.stopChan = nil
	}
	if s.ticker != nil {
		s.ticker.Stop()
		s.ticker = nil
	}
	interval := s.cfg.IntervalMinutes
	if interval <= 0 {
		fmt.Println("自动测速已关闭（interval_minutes <= 0）")
		return
	}
	stop := make(chan struct{})
	s.stopChan = stop
	s.ticker = time.NewTicker(time.Duration(interval) * time.Minute)
	go func(t *time.Ticker, stop chan struct{}) {
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				s.mu.Lock()
				busy := s.running
				if !busy {
					s.running = true
				}
				s.mu.Unlock()
				if busy {
					continue
				}
				s.runOnce()
				s.mu.Lock()
				s.running = false
				s.mu.Unlock()
			}
		}
	}(s.ticker, stop)
	fmt.Printf("定时测速已启动，间隔 %d 分钟\n", interval)
}

// normalizeDomain 统一域名格式：trim + 小写。
func normalizeDomain(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// reportSaveError 将 Save 错误记录日志（H-4：不再静默吞掉）。
func reportSaveError(w http.ResponseWriter, err error) {
	if err != nil {
		log.Printf("[错误] 配置保存失败: %v", err)
	}
}
