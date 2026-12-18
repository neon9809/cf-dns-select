package main

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// 健康检查：经 socket 请求 {前缀}/api/health，应用返回 200 才算就绪。
func TestCheckReady(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "app.sock")
	status := http.StatusOK
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/cf-dns-select/api/health" {
			t.Errorf("健康检查应请求带前缀的 /api/health，实际 %s", r.URL.Path)
		}
		w.WriteHeader(status)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	if err := checkReady(sock, "/app/cf-dns-select"); err != nil {
		t.Errorf("应用返回 200 时应判定就绪，实际 %v", err)
	}

	status = http.StatusBadGateway
	if err := checkReady(sock, "app/cf-dns-select"); err == nil {
		t.Error("应用返回非 200 时应判定未就绪")
	}

	_ = srv.Close()
	_ = os.Remove(sock)
	if err := checkReady(sock, "/app/cf-dns-select"); err == nil {
		t.Error("socket 不存在时应判定未就绪")
	}
}
