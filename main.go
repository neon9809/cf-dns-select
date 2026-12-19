// cf-dns-select —— Cloudflare 最优节点自动优选 + 多实例 AdGuard Home DNS 重写。
//
// 在原「Cloudflare 最优节点测速」能力之上，增加了：
//   - 内置 Web Dashboard（登录鉴权 + 来源 CIDR 白名单）
//   - 按设定频率自动测速，并将最快 IP 同步写入多个 AdGuard Home 实例的 DNS 重写表
//   - 支持为任意使用 Cloudflare 的域名（如 openrouter.ai）写入同一条最优 IP 重写
//
// 监听方式（DSA_LISTEN 或 -listen）：
//   - TCP 地址（默认 0.0.0.0:8080）：通用部署，安全要求见下；
//   - unix:<路径>：只监听 Unix socket，由本机的反向代理转发（飞牛 fnOS 统一网关的接入方式），
//     配合 DSA_BASE_PATH 指定访问前缀（如 /app/cf-dns-select）。
//
// 安全要求（TCP 监听时，缺一不可启动）：
//   - DSA_ALLOWED_CIDRS：允许访问 Dashboard 的来源网段（逗号分隔，如 192.168.0.0/23）
//   - Dashboard 登录密码：环境变量 DSA_PASSWORD 指定；未指定时首次启动自动生成并打印到日志
//
// Unix socket 监听时请求没有来源 IP 地址，不使用来源白名单：能连上 socket 的只有本机进程，
// 可访问范围由 socket 文件所在目录的权限决定；登录密码照常必需。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/neon9809/cf-dns-select/config"
	"github.com/neon9809/cf-dns-select/task"
	"github.com/neon9809/cf-dns-select/web"
	"github.com/neon9809/cf-dns-select/web/basepath"
)

var version = "dev"

func main() {
	// 同步版本号到 web 包（/api/health 使用），ldflags 只注入 main.version
	web.SetVersion(version)
	var (
		listen      string
		cfgFile     string
		printVer    bool
		runOnce     bool
		healthCheck bool
	)
	flag.StringVar(&listen, "listen", "0.0.0.0:8080", "Dashboard 监听地址：TCP 地址，或 unix:<socket 路径>")
	flag.StringVar(&cfgFile, "config", "", "配置文件路径（默认 ./config.json，可用环境变量 DSA_CONFIG 覆盖）")
	flag.BoolVar(&runOnce, "once", false, "只执行一次测速并写入后退出（供 cron 使用）")
	flag.BoolVar(&healthCheck, "healthcheck", false, "探测 Dashboard 是否就绪后退出，未就绪时以非 0 状态退出（供容器健康检查使用）")
	flag.BoolVar(&printVer, "v", false, "打印版本")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "cf-dns-select %s —— Cloudflare 最优节点自动写入 AdGuard Home DNS 重写\n\n", version)
		fmt.Fprintln(os.Stderr, "参数：")
		flag.PrintDefaults()
	}
	flag.Parse()

	if printVer {
		fmt.Println("cf-dns-select " + version)
		return
	}

	// 探测进程与应用在同一容器里，按同一个监听地址直连，不经过宿主机端口
	if healthCheck {
		if err := healthcheck(resolveListen(listen, flagExplicit("listen"))); err != nil {
			fmt.Printf("Dashboard 未就绪: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if cfgFile != "" {
		os.Setenv("DSA_CONFIG", cfgFile)
	}

	task.InitRandSeed()

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("加载配置失败: %v%s", err, configLoadHint(err))
	}
	config.SetGlobal(cfg)

	addr := resolveListen(listen, flagExplicit("listen"))
	_, onUnix := unixSocketPath(addr)

	// ------------------------------------------------------------------
	// 安全门禁 1：TCP 监听时必须显式配置允许的来源 CIDR 网段，否则拒绝启动。
	// Unix socket 监听没有来源地址，白名单不适用（见文件头说明）。
	// ------------------------------------------------------------------
	var cidrs *web.CIDRList
	if onUnix {
		if os.Getenv("DSA_ALLOWED_CIDRS") != "" {
			fmt.Println("[提示] Unix socket 监听不适用来源白名单，已忽略 DSA_ALLOWED_CIDRS。")
		}
	} else {
		cidrs, err = web.ParseCIDRs(os.Getenv("DSA_ALLOWED_CIDRS"))
		if err != nil {
			log.Fatalf("[安全门禁] %v", err)
		}
	}

	// ------------------------------------------------------------------
	// 安全门禁 2：Dashboard 登录密码。
	//   - 环境变量 DSA_PASSWORD 显式指定；
	//   - 未指定时首次启动生成随机密码并打印到容器日志。
	// ------------------------------------------------------------------
	password := os.Getenv("DSA_PASSWORD")
	if password == "" {
		password, err = web.RandomPassword()
		if err != nil {
			log.Fatalf("生成随机密码失败: %v", err)
		}
		fmt.Println("==================================================")
		fmt.Println("  未设置 DSA_PASSWORD 环境变量。")
		fmt.Printf("  本次启动已自动生成随机 Dashboard 登录密码：\n\n      %s\n\n", password)
		fmt.Println("  请立即记录！该密码仅在本次进程生命周期内有效，")
		fmt.Println("  重启后若仍未设置 DSA_PASSWORD 会重新生成。")
		fmt.Println("==================================================")
	} else if len(password) < 8 {
		// P2-13：显式弱密码告警（不拒绝启动，保持兼容）
		fmt.Println("[警告] DSA_PASSWORD 长度不足 8 位，存在被暴力破解的风险，建议使用更强的密码。")
	}

	srv, err := web.New(cfg, password, cidrs)
	if err != nil {
		log.Fatalf("初始化 Dashboard 失败: %v", err)
	}

	if runOnce {
		srv.RunOnceAndWait()
		return
	}

	srv.StartScheduler()

	httpServer := &http.Server{
		Handler:           basepath.Strip(os.Getenv("DSA_BASE_PATH"), srv.Handler()),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ln, sockPath, err := openListener(addr)
	if err != nil {
		log.Fatalf("Dashboard 监听失败: %v", err)
	}
	if sockPath != "" {
		// 退出时带走 socket 文件，不留一个连不上的文件在应用目录里
		defer os.Remove(sockPath)
	}

	fmt.Printf("\n==============================================\n")
	fmt.Printf("  cf-dns-select %s\n", version)
	if sockPath != "" {
		fmt.Printf("  监听 Unix socket: %s\n", sockPath)
	} else {
		fmt.Printf("  Dashboard: http://%s/\n", addr)
	}
	if prefix := basepath.Normalize(os.Getenv("DSA_BASE_PATH")); prefix != "" {
		fmt.Printf("  访问前缀: %s\n", prefix)
	}
	if onUnix {
		fmt.Println("  来源白名单: 不适用（Unix socket 监听）")
	} else {
		fmt.Printf("  允许来源网段: %s\n", os.Getenv("DSA_ALLOWED_CIDRS"))
	}
	fmt.Printf("  %s\n", runtimeInfo(config.Path()))
	fmt.Printf("==============================================\n\n")

	// H-5：优雅退出 —— SIGTERM/SIGINT 后停止接收新连接，等待在途请求完成；
	// P0-2：再等待在途测速任务完成（避免写入阶段被杀导致实例间不一致）
	done := make(chan struct{})
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		fmt.Println("\n收到退出信号，正在优雅关闭...")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
		if srv.WaitRunners(30 * time.Second) {
			fmt.Println("在途测速任务已完成。")
		} else {
			fmt.Println("[警告] 等待测速任务超时（30 秒），强制退出；下次测速会自动收敛。")
		}
		close(done)
	}()

	if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("Dashboard 服务启动失败: %v", err)
	}
	<-done
	fmt.Println("已退出。")
}

// flagExplicit 判断某个 flag 是否被显式传入（区别于默认值）。
func flagExplicit(name string) bool {
	found := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

// resolveListen 得出实际监听地址：命令行显式传参优先于环境变量 DSA_LISTEN（M-4）。
func resolveListen(flagValue string, explicit bool) string {
	if !explicit {
		if p := os.Getenv("DSA_LISTEN"); p != "" {
			return p
		}
	}
	return flagValue
}

// unixSocketPath 解析 unix:<路径> 与 unix://<路径> 两种写法；不是该形式时返回 false。
func unixSocketPath(spec string) (string, bool) {
	if !strings.HasPrefix(spec, "unix:") {
		return "", false
	}
	path := strings.TrimPrefix(spec[len("unix:"):], "//")
	return path, path != ""
}

// openListener 按监听地址建立监听，返回监听器与 socket 路径（TCP 时为空）。
//
// Unix socket 的权限放开到 0666：连接它的是宿主机上以别的用户身份运行的反向代理 / 网关进程。
// 这不会把接口暴露给别的机器——能连上 socket 的只有本机进程，能进到这个目录的进程才能连，
// 接口本身仍需登录。
func openListener(spec string) (net.Listener, string, error) {
	path, ok := unixSocketPath(spec)
	if !ok {
		ln, err := net.Listen("tcp", spec)
		return ln, "", err
	}
	// 上次进程被强杀时会留下连不上的 socket 文件，先清掉；同名的普通文件不动
	if info, err := os.Stat(path); err == nil && info.Mode()&os.ModeSocket == 0 {
		return nil, "", fmt.Errorf("%s 已存在且不是 socket 文件，请移走它或换一个路径", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, "", fmt.Errorf("清理旧的 socket 失败: %w", err)
	}
	ln, err := listenUnix(path)
	if err != nil {
		return nil, "", fmt.Errorf("创建 socket 失败（请确认目录已挂载、当前用户对它有写入权限）: %w", err)
	}
	// listenUnix 已让 socket 文件以 0666 创建。个别文件系统（如虚拟机共享给容器的目录）不允许事后修改
	// socket 的权限，所以只在现有权限不够时才补一次 chmod。
	if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0o666 != 0o666 {
		if err := os.Chmod(path, 0o666); err != nil {
			ln.Close()
			return nil, "", fmt.Errorf("设置 socket 权限失败（反向代理 / 网关以别的用户身份连接，需要 socket 对本机所有用户可写）: %w", err)
		}
	}
	return ln, path, nil
}

// healthcheck 按监听地址连接 Dashboard，请求 {访问前缀}/api/health，返回 200 才算就绪。
// TCP 监听时只探测 IPv4 回环地址（应用只监听 IPv4；监听在非回环地址上时回环地址同样可达）。
func healthcheck(spec string) error {
	var transport *http.Transport
	if path, ok := unixSocketPath(spec); ok {
		transport = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", path)
			},
		}
	} else {
		_, port, err := net.SplitHostPort(spec)
		if err != nil {
			return fmt.Errorf("监听地址 %q 不是 TCP 地址", spec)
		}
		addr := net.JoinHostPort("127.0.0.1", port)
		transport = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", addr)
			},
		}
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{Timeout: 5 * time.Second, Transport: transport}
	resp, err := client.Get("http://dashboard" + basepath.Normalize(os.Getenv("DSA_BASE_PATH")) + "/api/health")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("健康检查接口返回 %d", resp.StatusCode)
	}
	return nil
}

// runtimeInfo 给启动日志用的运行环境信息：经 socket / 反向代理部署出问题时，先看身份和数据目录权限。
func runtimeInfo(configPath string) string {
	dir := filepath.Dir(configPath)
	state := "可写"
	if f, err := os.CreateTemp(dir, ".writable-*"); err != nil {
		state = "不可写（" + err.Error() + "）"
	} else {
		name := f.Name()
		f.Close()
		os.Remove(name)
	}
	return fmt.Sprintf("运行身份 uid=%d gid=%d；数据目录 %s %s", os.Getuid(), os.Getgid(), dir, state)
}

// configLoadHint 配置读不出来时补充可操作的原因：最常见的是数据目录属于别的用户
// （例如以其他身份运行的旧版本留下的文件），只看 "permission denied" 不知道该改哪个目录。
func configLoadHint(err error) string {
	var perr *fs.PathError
	if errors.As(err, &perr) && errors.Is(err, os.ErrPermission) {
		return fmt.Sprintf("（没有权限读取 %s：当前身份 uid=%d gid=%d，请把数据目录改为归运行应用的用户所有，例如 chown -R %d:%d <数据目录>）",
			perr.Path, os.Getuid(), os.Getgid(), os.Getuid(), os.Getgid())
	}
	return ""
}
