// fnos-launcher 是飞牛 fnOS 应用包专用的统一网关入口：在应用目录下的 Unix socket 上监听，
// 把飞牛统一网关转发来的请求（/app/cf-dns-select/…）反向代理到本机回环端口上的 cf-dns-select。
//
// 它只随镜像一起构建、只在飞牛应用包的编排里启动；通用 Docker 部署照旧直接访问应用端口，
// 不会用到本程序。配置通过环境变量给出：
//
//	FNOS_PREFIX    网关访问前缀，默认 /app/cf-dns-select
//	FNOS_SOCKET    监听的 socket，默认 /app/target/app.sock
//	FNOS_UPSTREAM  应用本体地址，默认 http://127.0.0.1:8080
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/neon9809/cf-dns-select/fnos/launcher"
)

func main() {
	log.SetFlags(log.LstdFlags)
	log.SetPrefix("[fnos-launcher] ")

	check := flag.Bool("check", false, "经网关 socket 探测应用是否就绪后退出（供容器健康检查使用）")
	flag.Parse()

	prefix := envOr("FNOS_PREFIX", launcher.DefaultPrefix)
	socket := envOr("FNOS_SOCKET", launcher.DefaultSocket)
	upstream, err := url.Parse(envOr("FNOS_UPSTREAM", launcher.DefaultUpstream))
	if err != nil || upstream.Host == "" {
		log.Fatalf("FNOS_UPSTREAM 不是合法的地址: %q", os.Getenv("FNOS_UPSTREAM"))
	}

	if *check {
		if err := checkReady(socket, prefix); err != nil {
			fmt.Fprintln(os.Stderr, "not ready:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(context.Background(), launcher.Config{Prefix: prefix, Upstream: upstream}, socket); err != nil {
		log.Fatal(err)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// run 监听 socket 并服务到收到终止信号为止。
func run(ctx context.Context, cfg launcher.Config, socket string) error {
	// 上次退出留下的 socket 文件会让 Listen 失败，先清掉
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("清理旧的 socket 失败 %s: %w", socket, err)
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return fmt.Errorf("创建网关 socket 失败 %s: %w（请确认已挂载应用目录，且本进程以包用户身份运行）", socket, err)
	}
	defer os.Remove(socket)
	// 宿主机上的统一网关以别的用户身份连接这个 socket，权限要放开
	if err := os.Chmod(socket, 0o666); err != nil {
		ln.Close()
		return fmt.Errorf("设置 socket 权限失败 %s: %w", socket, err)
	}

	srv := &http.Server{
		Handler:           launcher.New(cfg.Prefix, cfg.Upstream, nil),
		ReadHeaderTimeout: 15 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Printf("统一网关入口已就绪：%s（前缀 %s → %s）", socket, launcher.NormalizePrefix(cfg.Prefix), cfg.Upstream)
		errCh <- srv.Serve(ln)
	}()

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("退出时关闭服务失败: %w", err)
		}
		<-errCh
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// checkReady 经 socket 请求应用的 /api/health，返回 200 才算就绪。
func checkReady(socket, prefix string) error {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		},
	}
	resp, err := client.Get("http://gateway" + launcher.NormalizePrefix(prefix) + "/api/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
