//go:build unix

package main

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/neon9809/cf-dns-select/web/basepath"
)

// shortTempDir 返回路径较短的临时目录：socket 路径长度有上限（macOS 104 字节、Linux 108 字节），
// 测试框架默认的临时目录名再拼上测试名就容易超限。
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cfds")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// staleSocket 在 path 上留一个没人监听的 socket 文件（进程被强杀后的残留）。
func staleSocket(t *testing.T, path string) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
		t.Fatal(err)
	}
}

func TestUnixSocketPath(t *testing.T) {
	cases := map[string][2]any{
		"unix:/run/app.sock":        {"/run/app.sock", true},
		"unix:///run/app.sock":      {"/run/app.sock", true},
		"unix://relative/app.sock":  {"relative/app.sock", true},
		"unix:":                     {"", false},
		"unix://":                   {"", false},
		"0.0.0.0:8080":              {"", false},
		"127.0.0.1:8080":            {"", false},
		"/tmp/app.sock":             {"", false},
		"UNIX_SOCKET=/tmp/app.sock": {"", false},
	}
	for in, want := range cases {
		path, ok := unixSocketPath(in)
		if path != want[0].(string) || ok != want[1].(bool) {
			t.Errorf("unixSocketPath(%q) = %q, %v；应为 %q, %v", in, path, ok, want[0], want[1])
		}
	}
}

func TestResolveListen(t *testing.T) {
	t.Setenv("DSA_LISTEN", "unix:/x/app.sock")
	if got := resolveListen("0.0.0.0:8080", false); got != "unix:/x/app.sock" {
		t.Errorf("未显式传参时应采用环境变量，实际 %q", got)
	}
	if got := resolveListen("127.0.0.1:9000", true); got != "127.0.0.1:9000" {
		t.Errorf("显式传参应优先于环境变量，实际 %q", got)
	}

	t.Setenv("DSA_LISTEN", "")
	if got := resolveListen("0.0.0.0:8080", false); got != "0.0.0.0:8080" {
		t.Errorf("环境变量为空时应采用默认值，实际 %q", got)
	}
}

// serve 在 addr 上起一个带访问前缀的测试应用，返回 http.Server。
func serve(t *testing.T, addr string) *http.Server {
	t.Helper()
	ln, sockPath, err := openListener(addr)
	if err != nil {
		t.Fatal(err)
	}
	if sockPath != "" {
		t.Cleanup(func() { os.Remove(sockPath) })
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<script type="module" src="/assets/index.js"></script>`)
	})
	srv := &http.Server{Handler: basepath.Strip("/app/cf-dns-select", mux), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

// getHTTP 按地址连到测试应用：unix:<路径> 走 socket，TCP 只走回环地址。
func getHTTP(t *testing.T, addr, path string) *http.Response {
	t.Helper()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if sock, ok := unixSocketPath(addr); ok {
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return net.Dial("unix", sock)
		}
	} else {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			t.Fatal(err)
		}
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return net.Dial("tcp", net.JoinHostPort("127.0.0.1", port))
		}
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second, Transport: transport}).Get("http://x" + path)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// Unix socket：socket 权限放开（0666，别的用户身份运行的本机反向代理也要能连），经 socket 的页面地址带前缀。
func TestServeOnUnixSocket(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "app.sock")
	serve(t, "unix:"+sock)

	info, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("%s 应是 socket，实际 %s", sock, info.Mode())
	}
	if info.Mode().Perm() != 0o666 {
		t.Errorf("socket 权限应为 0666，实际 %o", info.Mode().Perm())
	}

	resp := getHTTP(t, "unix:"+sock, "/app/cf-dns-select/")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `src="/app/cf-dns-select/assets/index.js"`) {
		t.Errorf("经 socket 的响应应已改写，实际 %d %s", resp.StatusCode, body)
	}
}

// 上次进程被强杀留下的 socket 文件会被替换；同名的普通文件不动，并给出明确报错。
func TestOpenListenerReplacesStaleSocket(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "app.sock")
	staleSocket(t, sock)
	if info, err := os.Stat(sock); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("测试前提：应有残留的 socket 文件，实际 %v, %v", info, err)
	}

	ln, _, err := openListener("unix:" + sock)
	if err != nil {
		t.Fatalf("残留的 socket 文件应被替换，实际报错 %v", err)
	}
	ln.Close()

	plain := filepath.Join(dir, "plain.sock")
	if err := os.WriteFile(plain, []byte("not a socket"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openListener("unix:" + plain); err == nil || !strings.Contains(err.Error(), "不是 socket") {
		t.Errorf("同名普通文件不应被动，实际 err=%v", err)
	}
	if data, _ := os.ReadFile(plain); string(data) != "not a socket" {
		t.Errorf("普通文件内容不应被改动，实际 %q", data)
	}
}

// 健康检查按监听地址直连，带上访问前缀；TCP 监听时只探测回环地址；接口不通或状态码不对都算未就绪。
func TestHealthcheck(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "app.sock")
	serve(t, "unix:"+sock)
	t.Setenv("DSA_BASE_PATH", "/app/cf-dns-select")
	if err := healthcheck("unix:" + sock); err != nil {
		t.Errorf("socket 监听的应用已就绪，健康检查却报错: %v", err)
	}
	if err := healthcheck("unix://" + sock); err != nil {
		t.Errorf("unix:// 写法同样可用，实际报错: %v", err)
	}
	if err := healthcheck("unix:" + filepath.Join(dir, "none.sock")); err == nil {
		t.Error("没有应用在监听时健康检查应失败")
	}

	t.Setenv("DSA_BASE_PATH", "")
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	// 应用监听 0.0.0.0 时，健康检查探测的是回环地址
	if err := healthcheck(strings.Replace(addr, "127.0.0.1", "0.0.0.0", 1)); err != nil {
		t.Errorf("TCP 监听的应用已就绪，健康检查却报错: %v", err)
	}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	if err := healthcheck(addr); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("非 200 应视为未就绪，实际 err=%v", err)
	}
	srv.Close()
	if err := healthcheck(addr); err == nil {
		t.Error("应用停止后健康检查应失败")
	}
	if err := healthcheck("8080"); err == nil {
		t.Error("不是 TCP 地址的监听地址应报错")
	}
}

func TestConfigLoadHint(t *testing.T) {
	if hint := configLoadHint(fmt.Errorf("别的错误")); hint != "" {
		t.Errorf("非权限错误不应有提示，实际 %q", hint)
	}
	dir := t.TempDir()
	if hint := configLoadHint(&fs.PathError{Op: "open", Path: dir + "/config.json", Err: os.ErrPermission}); !strings.Contains(hint, dir+"/config.json") || !strings.Contains(hint, "chown -R") {
		t.Errorf("权限错误应提示改数据目录属主，实际 %q", hint)
	}
}

func TestRuntimeInfo(t *testing.T) {
	dir := t.TempDir()
	info := runtimeInfo(dir + "/config.json")
	if !strings.Contains(info, fmt.Sprintf("uid=%d gid=%d", os.Getuid(), os.Getgid())) || !strings.Contains(info, dir+" 可写") {
		t.Errorf("运行信息应包含身份与可写的数据目录，实际 %q", info)
	}
	if info := runtimeInfo(filepath.Join(dir, "missing", "config.json")); !strings.Contains(info, "不可写") {
		t.Errorf("数据目录不存在时应报告不可写，实际 %q", info)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("探测可写性不应留下文件，实际 %v", entries)
	}
}
