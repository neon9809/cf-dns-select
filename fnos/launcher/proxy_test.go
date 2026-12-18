package launcher

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testPrefix = "/app/cf-dns-select"

// newProxy 建一个指向 mock 应用的代理。hit 用于记录应用收到的请求，respond 决定应用的应答。
func newProxy(t *testing.T, prefix string, hit func(*http.Request), respond http.HandlerFunc) http.Handler {
	t.Helper()
	// 把「应用收到的请求」记下来，再交给 respond 应答
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hit != nil {
			hit(r)
		}
		if respond != nil {
			respond(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	return New(prefix, target, upstream.Client().Transport)
}

func do(t *testing.T, h http.Handler, method, path string, header map[string]string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr.Result()
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// 网关保留前缀转发：转给应用前去掉前缀，查询串原样保留；不带前缀的请求（剥离前缀的转发方式）原样透传。
func TestPrefixStrippedBeforeForwarding(t *testing.T) {
	var seen []string
	h := newProxy(t, testPrefix, func(r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
	}, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })

	for _, p := range []string{"/app/cf-dns-select", "/app/cf-dns-select/", "/app/cf-dns-select/api/status?x=1&y=%2F", "/api/status"} {
		if resp := do(t, h, http.MethodGet, p, nil); resp.StatusCode != http.StatusNoContent {
			t.Errorf("%s 应被转发并返回 204，实际 %d", p, resp.StatusCode)
		}
	}
	// 应用看到的都是去掉前缀后的根路径
	want := []string{"GET /", "GET /", "GET /api/status?x=1&y=%2F", "GET /api/status"}
	if strings.Join(seen, "|") != strings.Join(want, "|") {
		t.Errorf("应用应收到去前缀后的请求，实际:\n%s\n期望:\n%s", strings.Join(seen, "\n"), strings.Join(want, "\n"))
	}
}

// 请求里的 Host 换成应用的地址；飞牛网关的用户信息头不往下传。
func TestRequestHeaders(t *testing.T) {
	var got http.Header
	var host string
	h := newProxy(t, testPrefix, func(r *http.Request) {
		got = r.Header.Clone()
		host = r.Host
	}, nil)

	do(t, h, http.MethodGet, "/app/cf-dns-select/api/status", map[string]string{
		"X-Trim-Userid": "1000", "X-Trim-Isadmin": "true", "X-Trim-Username": "admin", "X-Custom": "keep",
	})

	if got.Get("X-Trim-Userid") != "" || got.Get("X-Trim-Isadmin") != "" || got.Get("X-Trim-Username") != "" {
		t.Errorf("网关的用户信息头不应转给应用，实际 %+v", got)
	}
	if got.Get("X-Custom") != "keep" {
		t.Errorf("其他请求头应原样转发")
	}
	if host == "" || strings.HasPrefix(host, "example.com") {
		t.Errorf("转发请求的 Host 应为应用地址，实际 %q", host)
	}
}

// 页面里根路径的 src / href 加上前缀；外链、协议相对地址、相对地址不动；Content-Length 随之更新。
func TestRewritesHTML(t *testing.T) {
	page := `<!DOCTYPE html><html><head>
  <script type="module" crossorigin src="/assets/index-abc.js"></script>
  <link rel="stylesheet" crossorigin href="/assets/index-abc.css">
  <link rel="preconnect" href="//cdn.example.com">
  <a href="https://github.com/neon9809/cf-dns-select">repo</a>
  <img src="images/a.png"><img src='/assets/b.png'>
  <p>文本里的 /api/status 不动</p>
</head><body></body></html>`
	h := newProxy(t, testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, page)
	})

	resp := do(t, h, http.MethodGet, "/app/cf-dns-select", nil)
	got := body(t, resp)

	for _, want := range []string{
		`src="/app/cf-dns-select/assets/index-abc.js"`,
		`href="/app/cf-dns-select/assets/index-abc.css"`,
		`src='/app/cf-dns-select/assets/b.png'`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("页面应包含 %s，实际:\n%s", want, got)
		}
	}
	for _, keep := range []string{`href="//cdn.example.com"`, `href="https://github.com/`, `src="images/a.png"`, `文本里的 /api/status 不动`} {
		if !strings.Contains(got, keep) {
			t.Errorf("不应改动 %s，实际:\n%s", keep, got)
		}
	}
	if resp.ContentLength != int64(len(got)) {
		t.Errorf("Content-Length 应更新为改写后的长度 %d，实际 %d", len(got), resp.ContentLength)
	}
}

// 脚本里根路径的接口与资源地址加上前缀（三种引号写法都认）；"/etc/…" 这类普通字符串不动。
func TestRewritesJS(t *testing.T) {
	script := `const a="/api/status";fetch("/api/instances/"+id);const b='/assets/x.js';const c=` + "`/api/run`" + `;
const hint="/etc/smartdns/cf-dns-select.conf";const d="/api";`
	h := newProxy(t, testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = io.WriteString(w, script)
	})

	got := body(t, do(t, h, http.MethodGet, "/app/cf-dns-select/assets/index-abc.js", nil))
	for _, want := range []string{
		`"/app/cf-dns-select/api/status"`, `"/app/cf-dns-select/api/instances/"`,
		`'/app/cf-dns-select/assets/x.js'`, "`/app/cf-dns-select/api/run`",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("脚本应包含 %s，实际:\n%s", want, got)
		}
	}
	for _, keep := range []string{`"/etc/smartdns/cf-dns-select.conf"`, `const d="/api"`} {
		if !strings.Contains(got, keep) {
			t.Errorf("不应改动 %s，实际:\n%s", keep, got)
		}
	}
}

// 接口 JSON、样式等其余响应不改写。
func TestOtherContentTypesUntouched(t *testing.T) {
	payload := `{"url":"/api/x","path":"/assets/y"}`
	for _, ct := range []string{"application/json", "application/json; charset=utf-8", "text/css", ""} {
		h := newProxy(t, testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
			if ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			_, _ = io.WriteString(w, payload)
		})
		if got := body(t, do(t, h, http.MethodGet, "/app/cf-dns-select/api/status", nil)); got != payload {
			t.Errorf("Content-Type %q 的响应不应改写，实际 %s", ct, got)
		}
	}
}

// 应用返回根路径跳转时补上前缀；已带前缀、外链、相对地址保持不变。
func TestRedirectLocation(t *testing.T) {
	cases := map[string]string{
		"/foo/bar":              "/app/cf-dns-select/foo/bar",
		"/foo?a=1":              "/app/cf-dns-select/foo?a=1",
		"./":                    "./",
		"/app/cf-dns-select/x":  "/app/cf-dns-select/x",
		"https://example.com/x": "https://example.com/x",
	}
	for in, want := range cases {
		h := newProxy(t, testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", in)
			w.WriteHeader(http.StatusFound)
		})
		if got := do(t, h, http.MethodGet, "/app/cf-dns-select/foo", nil).Header.Get("Location"); got != want {
			t.Errorf("Location %q 应改为 %q，实际 %q", in, want, got)
		}
	}
}

// 统一网关下所有应用与飞牛系统界面同源：应用设在根路径的 Cookie 收窄到本应用前缀（否则同一主机上的
// 其他应用也会收到本应用的登录令牌），其余属性不变；已指定其他 Path、未设 Path 的 Cookie 不动。
func TestCookiePathNarrowedToPrefix(t *testing.T) {
	cookies := []string{
		"dsa_token=abc; Path=/; HttpOnly; SameSite=Strict",
		"dsa_token=; Path=/; Max-Age=0; HttpOnly; SameSite=Strict", // 退出登录时的清除指令，Path 必须与设置时一致
		"a=1; path = /",
		"a=1; path=/ ; Secure",
		"a=1; Path=/app/cf-dns-select",
		"a=1; Path=/x",
		"a=1; Path=",
		"a=1",
	}
	want := []string{
		"dsa_token=abc; Path=" + testPrefix + "; HttpOnly; SameSite=Strict",
		"dsa_token=; Path=" + testPrefix + "; Max-Age=0; HttpOnly; SameSite=Strict",
		"a=1; Path=" + testPrefix,
		"a=1; Path=" + testPrefix + " ; Secure",
		"a=1; Path=/app/cf-dns-select",
		"a=1; Path=/x",
		"a=1; Path=",
		"a=1",
	}
	h := newProxy(t, testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
		for _, c := range cookies {
			w.Header().Add("Set-Cookie", c)
		}
	})
	got := do(t, h, http.MethodPost, "/app/cf-dns-select/api/login", nil).Header.Values("Set-Cookie")
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("根路径的 Cookie Path 应收窄到前缀，实际:\n%s\n期望:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// 没有前缀（通用部署）时不碰 Cookie
	h = newProxy(t, "", nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Set-Cookie", cookies[0])
	})
	if c := do(t, h, http.MethodPost, "/api/login", nil).Header.Get("Set-Cookie"); c != cookies[0] {
		t.Errorf("无前缀时 Cookie 应原样返回，实际 %q", c)
	}
}

// 应用连不上时返回可读的 503 页面，而不是空白或 500。
func TestUpstreamUnavailable(t *testing.T) {
	dead, err := url.Parse("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	h := New(testPrefix, dead, &http.Transport{})
	resp := do(t, h, http.MethodGet, "/app/cf-dns-select/", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("应返回 503，实际 %d", resp.StatusCode)
	}
	if got := body(t, resp); !strings.Contains(got, "正在启动") {
		t.Errorf("503 页面应提示应用正在启动，实际:\n%s", got)
	}
}

func TestNormalizePrefix(t *testing.T) {
	cases := map[string]string{"": "", "/": "", "app/x": "/app/x", "/app/x/": "/app/x", " /app/x ": "/app/x"}
	for in, want := range cases {
		if got := NormalizePrefix(in); got != want {
			t.Errorf("NormalizePrefix(%q) = %q，应为 %q", in, got, want)
		}
	}
}

// 前端构建产物里的根路径地址必须全部能被改写：防止以后的前端改动引入本层不认识的写法，
// 导致经网关访问时接口 404。产物由 npm run build 生成后提交，不存在时跳过。
func TestBuiltFrontendIsFullyRewritable(t *testing.T) {
	static := filepath.Join("..", "..", "web", "static")
	index, err := os.ReadFile(filepath.Join(static, "index.html"))
	if err != nil {
		t.Skipf("没有找到前端构建产物: %v", err)
	}
	page := rewriteHTML(string(index), testPrefix)
	if strings.Contains(page, `="/assets/`) || !strings.Contains(page, testPrefix+"/assets/") {
		t.Errorf("index.html 里仍有改写不到的根路径地址:\n%s", page)
	}

	assets, _ := filepath.Glob(filepath.Join(static, "assets", "*.js"))
	if len(assets) == 0 {
		t.Fatal("找不到前端脚本产物")
	}
	for _, file := range assets {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		js := string(raw)
		rewritten := rewriteJS(js, testPrefix)
		if strings.Contains(rewritten, `"/api/`) || strings.Contains(rewritten, `"/assets/`) {
			t.Errorf("%s 里仍有改写不到的根路径地址", filepath.Base(file))
		}
		n := strings.Count(js, `"/api/`) + strings.Count(js, `"/assets/`)
		m := strings.Count(rewritten, `"`+testPrefix+"/api/") + strings.Count(rewritten, `"`+testPrefix+"/assets/")
		if n == 0 || n != m {
			t.Errorf("%s：原文有 %d 处根路径的接口/资源地址，改写后带前缀的有 %d 处", filepath.Base(file), n, m)
		}
	}
}

// 真实 Unix socket：socket 权限放开（宿主机上的网关以别的用户身份连接），经 socket 的请求能到应用。
func TestServeOnUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "app.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	defer os.Remove(sock)

	h := newProxy(t, testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<script src="/assets/a.js"></script>`)
	})
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	if err := os.Chmod(sock, 0o666); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o666 {
		t.Errorf("socket 权限应为 0666，实际 %o", info.Mode().Perm())
	}

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		},
	}
	resp, err := client.Get("http://gateway" + testPrefix + "/")
	if err != nil {
		t.Fatal(err)
	}
	if got := body(t, resp); !strings.Contains(got, `src="/app/cf-dns-select/assets/a.js"`) {
		t.Errorf("经 socket 的响应应已改写，实际 %s", got)
	}
}
