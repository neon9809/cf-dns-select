package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 首页默认原样输出；设置了 DSA_LOGIN_HINT 时把提示写进 meta 标签（转义），登录框据此显示。
func TestServeIndex(t *testing.T) {
	want, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	get := func(method string) *http.Response {
		req := httptest.NewRequest(method, "/", nil)
		rr := httptest.NewRecorder()
		serveIndex(rr, req)
		return rr.Result()
	}

	body, _ := io.ReadAll(get(http.MethodGet).Body)
	if string(body) != string(want) {
		t.Error("未设置 DSA_LOGIN_HINT 时首页应原样输出")
	}

	t.Setenv("DSA_LOGIN_HINT", `  初始密码为 "wwwwwwww"，可在应用设置中修改  `)
	resp := get(http.MethodGet)
	body, _ = io.ReadAll(resp.Body)
	got := string(body)
	if !strings.Contains(got, `<meta name="dsa-login-hint" content="初始密码为 &#34;wwwwwwww&#34;，可在应用设置中修改">`) {
		t.Errorf("应把去掉首尾空白、转义后的提示写进 meta 标签，实际:\n%s", got)
	}
	if strings.Count(got, "<head>") != 1 || !strings.Contains(got, `<div id="root"></div>`) {
		t.Errorf("页面其余部分不应改动，实际:\n%s", got)
	}
	if resp.Header.Get("Content-Type") != "text/html; charset=utf-8" || resp.ContentLength != int64(len(body)) {
		t.Errorf("Content-Type / Content-Length 不对: %q %d", resp.Header.Get("Content-Type"), resp.ContentLength)
	}

	// HEAD：响应头与 GET 一致，没有正文
	head := get(http.MethodHead)
	hb, _ := io.ReadAll(head.Body)
	if head.ContentLength != resp.ContentLength || len(hb) != 0 {
		t.Errorf("HEAD 应与 GET 的长度一致且无正文，实际 %d / %q", head.ContentLength, hb)
	}

	t.Setenv("DSA_LOGIN_HINT", "   ")
	body, _ = io.ReadAll(get(http.MethodGet).Body)
	if string(body) != string(want) {
		t.Error("提示只有空白时应视为未设置")
	}
}
