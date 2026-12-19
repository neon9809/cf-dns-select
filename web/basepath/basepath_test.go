package basepath

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testPrefix = "/app/cf-dns-select"

// wrap 把应答 handler 包上前缀中间件；seen 记录应用收到的请求路径。
func wrap(prefix string, seen *[]string, respond http.HandlerFunc) http.Handler {
	return Strip(prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = append(*seen, r.Method+" "+r.URL.RequestURI())
		}
		respond(w, r)
	}))
}

func do(t *testing.T, h http.Handler, method, path string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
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

// 网关保留前缀转发：交给应用前去掉前缀，查询串原样保留；不带前缀的请求（剥离前缀的转发方式）原样透传。
func TestPrefixStripped(t *testing.T) {
	var seen []string
	h := wrap(testPrefix, &seen, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })

	for _, p := range []string{"/app/cf-dns-select", "/app/cf-dns-select/", "/app/cf-dns-select/api/status?x=1&y=%2F", "/api/status", "/app/cf-dns-select-other/api"} {
		if resp := do(t, h, http.MethodGet, p); resp.StatusCode != http.StatusNoContent {
			t.Errorf("%s 应返回 204，实际 %d", p, resp.StatusCode)
		}
	}
	want := []string{"GET /", "GET /", "GET /api/status?x=1&y=%2F", "GET /api/status", "GET /app/cf-dns-select-other/api"}
	if strings.Join(seen, "|") != strings.Join(want, "|") {
		t.Errorf("应用应收到去前缀后的请求，实际:\n%s\n期望:\n%s", strings.Join(seen, "\n"), strings.Join(want, "\n"))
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
	respond := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Length", fmt.Sprint(len(page)))
		_, _ = io.WriteString(w, page)
	}
	h := wrap(testPrefix, nil, respond)

	resp := do(t, h, http.MethodGet, "/app/cf-dns-select")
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
	if resp.ContentLength != int64(len(got)) || resp.Header.Get("Content-Length") != fmt.Sprint(len(got)) {
		t.Errorf("Content-Length 应更新为改写后的长度 %d，实际 %d / %q", len(got), resp.ContentLength, resp.Header.Get("Content-Length"))
	}

	// 不带前缀部署时原样返回
	resp = do(t, wrap("", nil, respond), http.MethodGet, "/")
	if raw := body(t, resp); raw != page || resp.ContentLength != int64(len(page)) {
		t.Errorf("无前缀时页面不应改动，实际:\n%s", raw)
	}
}

// 脚本里根路径的接口与资源地址加上前缀（三种引号写法都认）；"/etc/…" 这类普通字符串不动。
func TestRewritesJS(t *testing.T) {
	script := `const a="/api/status";fetch("/api/instances/"+id);const b='/assets/x.js';const c=` + "`/api/run`" + `;
const hint="/etc/smartdns/cf-dns-select.conf";const d="/api";`
	h := wrap(testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = io.WriteString(w, script)
	})

	got := body(t, do(t, h, http.MethodGet, "/app/cf-dns-select/assets/index-abc.js"))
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
	for _, ct := range []string{"application/json", "application/json; charset=utf-8", "text/css", "application/octet-stream"} {
		h := wrap(testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", ct)
			_, _ = io.WriteString(w, payload)
		})
		if got := body(t, do(t, h, http.MethodGet, "/app/cf-dns-select/api/status")); got != payload {
			t.Errorf("Content-Type %q 的响应不应改写，实际 %s", ct, got)
		}
	}
}

// 处理器没有显式写状态行和 Content-Type（标准库会按内容推断）：推断出页面的照样改写。
func TestSniffedContentType(t *testing.T) {
	respond := func(w http.ResponseWriter, _ *http.Request) {
		// 分两次写，验证地址正好跨在两次 Write 之间时也能改到
		_, _ = io.WriteString(w, `<script src="/ass`)
		_, _ = io.WriteString(w, `ets/a.js"></script>`)
	}
	got := body(t, do(t, wrap(testPrefix, nil, respond), http.MethodGet, "/app/cf-dns-select/"))
	if got != `<script src="/app/cf-dns-select/assets/a.js"></script>` {
		t.Errorf("推断为页面的响应应改写，实际 %s", got)
	}

	raw := []byte{0x00, 0x01, 0x02, 0x03} // 二进制内容：推断不出页面类型，原样返回
	h := wrap(testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(raw) })
	resp := do(t, h, http.MethodGet, "/app/cf-dns-select/api/export")
	if b, _ := io.ReadAll(resp.Body); !bytes.Equal(b, raw) {
		t.Errorf("二进制响应不应改动，实际 %x", b)
	}
}

// 应用返回根路径跳转时补上前缀；已带前缀、外链、协议相对地址、相对地址保持不变。
func TestRedirectLocation(t *testing.T) {
	cases := map[string]string{
		"/foo/bar":              "/app/cf-dns-select/foo/bar",
		"/foo?a=1":              "/app/cf-dns-select/foo?a=1",
		"./":                    "./",
		"/app/cf-dns-select/x":  "/app/cf-dns-select/x",
		"https://example.com/x": "https://example.com/x",
		"//example.com/x":       "//example.com/x",
	}
	for in, want := range cases {
		h := wrap(testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", in)
			w.WriteHeader(http.StatusFound)
		})
		if got := do(t, h, http.MethodGet, "/app/cf-dns-select/foo").Header.Get("Location"); got != want {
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
	h := wrap(testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
		for _, c := range cookies {
			w.Header().Add("Set-Cookie", c)
		}
	})
	got := do(t, h, http.MethodPost, "/app/cf-dns-select/api/login").Header.Values("Set-Cookie")
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("根路径的 Cookie Path 应收窄到前缀，实际:\n%s\n期望:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// 没有前缀（通用部署）时不碰 Cookie
	h = wrap("", nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Set-Cookie", cookies[0])
	})
	if c := do(t, h, http.MethodPost, "/api/login").Header.Get("Set-Cookie"); c != cookies[0] {
		t.Errorf("无前缀时 Cookie 应原样返回，实际 %q", c)
	}
}

// 没有正文的响应只改响应头：状态码保持，不补 Content-Length。
func TestBodylessResponses(t *testing.T) {
	h := wrap(testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/login")
		w.Header().Add("Set-Cookie", "dsa_token=; Path=/; Max-Age=0")
		w.WriteHeader(http.StatusNotModified)
	})
	resp := do(t, h, http.MethodGet, "/app/cf-dns-select/assets/a.js")
	if resp.StatusCode != http.StatusNotModified || resp.Header.Get("Location") != testPrefix+"/login" {
		t.Errorf("304 的响应头应改写，实际 %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if c := resp.Header.Values("Set-Cookie"); len(c) != 1 || c[0] != "dsa_token=; Path="+testPrefix+"; Max-Age=0" {
		t.Errorf("304 的 Cookie Path 应改写，实际 %q", c)
	}
	if resp.Header.Get("Content-Length") != "" {
		t.Errorf("304 不应补 Content-Length，实际 %q", resp.Header.Get("Content-Length"))
	}
}

// HEAD 的响应头与 GET 一致：Content-Length 是改写后的长度，没有正文；处理器按 GET 执行
// （http.FileServer 这类处理器对 HEAD 不输出正文，否则无从得知改写后的长度）。
func TestHeadMatchesGetHeaders(t *testing.T) {
	page := `<a href="/x">x</a>`
	h := wrap(testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, page)
	})
	get := do(t, h, http.MethodGet, "/app/cf-dns-select/")
	getBody := body(t, get)
	head := do(t, h, http.MethodHead, "/app/cf-dns-select/")
	if head.StatusCode != http.StatusOK || head.ContentLength != int64(len(getBody)) {
		t.Errorf("HEAD 应返回 200 与改写后的长度 %d，实际 %d / %d", len(getBody), head.StatusCode, head.ContentLength)
	}
	if got := body(t, head); got != "" {
		t.Errorf("HEAD 不应有正文，实际 %q", got)
	}

	// 不改写的响应同理：长度为 GET 正文的长度，状态码保持
	h = wrap(testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, `{"a":1}`)
	})
	head = do(t, h, http.MethodHead, "/app/cf-dns-select/api/x")
	if head.StatusCode != http.StatusTeapot || head.ContentLength != int64(len(`{"a":1}`)) || body(t, head) != "" {
		t.Errorf("HEAD 应返回 419 与长度 7、无正文，实际 %d / %d / %q", head.StatusCode, head.ContentLength, body(t, head))
	}
}

// 改写正文的响应保持处理器给出的状态码。
func TestStatusCodePreserved(t *testing.T) {
	h := wrap(testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `<a href="/login">登录</a>`)
	})
	resp := do(t, h, http.MethodGet, "/app/cf-dns-select/")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("状态码应保持 500，实际 %d", resp.StatusCode)
	}
	if got := body(t, resp); got != `<a href="/app/cf-dns-select/login">登录</a>` || resp.ContentLength != int64(len(got)) {
		t.Errorf("正文应改写并给出正确长度，实际 %q / %d", got, resp.ContentLength)
	}
}

// 前缀里的 $ 等特殊字符按字面替换，不会被当成正则分组引用。
func TestPrefixWithRegexpMetaCharacters(t *testing.T) {
	h := wrap("/a$b1", nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<a href="/x">x</a><script>fetch("/api/y")</script>`)
	})
	if got := body(t, do(t, h, http.MethodGet, "/a$b1/")); got != `<a href="/a$b1/x">x</a><script>fetch("/api/y")</script>` {
		t.Errorf("前缀应按字面替换，实际 %s", got)
	}
}

// 超出改写上限的响应原样放出（不改动、不丢内容）。
func TestOversizedBodyPassedThrough(t *testing.T) {
	raw := bytes.Repeat([]byte(`x`), maxRewriteBody+1024)
	h := wrap(testPrefix, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write(raw[:1000])
		_, _ = w.Write(raw[1000:])
	})
	resp := do(t, h, http.MethodGet, "/app/cf-dns-select/")
	got, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(got, raw) {
		t.Errorf("超大响应应原样返回，实际长度 %d（期望 %d），err=%v", len(got), len(raw), err)
	}
}

// 经真实 HTTP 服务走一遍网关的访问方式：带前缀请求页面，页面里的地址都带前缀。
func TestThroughHTTPServer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "dsa_token", Value: "abc", Path: "/", HttpOnly: true})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><script type="module" src="/assets/index.js"></script>`)
	})
	srv := httptest.NewServer(Strip(testPrefix, mux))
	t.Cleanup(srv.Close)

	resp, err := srv.Client().Get(srv.URL + testPrefix + "/")
	if err != nil {
		t.Fatal(err)
	}
	if got := body(t, resp); got != `<!doctype html><script type="module" src="/app/cf-dns-select/assets/index.js"></script>` {
		t.Errorf("页面地址应带前缀，实际 %s", got)
	}
	if c := resp.Header.Get("Set-Cookie"); c != "dsa_token=abc; Path="+testPrefix+"; HttpOnly" {
		t.Errorf("Cookie Path 应为前缀，实际 %q", c)
	}
	if resp.ContentLength != int64(len(`<!doctype html><script type="module" src="/app/cf-dns-select/assets/index.js"></script>`)) {
		t.Errorf("Content-Length 应为改写后的长度，实际 %d", resp.ContentLength)
	}

	// 不带前缀访问（通用部署的访问方式）照常工作
	resp, err = srv.Client().Get(srv.URL + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || body(t, resp) != `{"ok":true}` {
		t.Errorf("不带前缀的请求应正常处理，实际 %d", resp.StatusCode)
	}
}

func TestNormalize(t *testing.T) {
	cases := map[string]string{"": "", "/": "", "//": "", "app/x": "/app/x", "/app/x/": "/app/x", " /app/x ": "/app/x"}
	for in, want := range cases {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q，应为 %q", in, got, want)
		}
	}
}

// 前端构建产物里的根路径地址必须全部能被改写：防止以后的前端改动引入本层不认识的写法，
// 导致经网关访问时接口 404。产物由 npm run build 生成后提交，不存在时跳过。
func TestBuiltFrontendIsFullyRewritable(t *testing.T) {
	static := filepath.Join("..", "static")
	index, err := os.ReadFile(filepath.Join(static, "index.html"))
	if err != nil {
		t.Skipf("没有找到前端构建产物: %v", err)
	}
	page := string(rewrite("text/html", index, testPrefix))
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
		rewritten := string(rewrite("text/javascript", raw, testPrefix))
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
