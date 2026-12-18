// Package launcher 实现飞牛 fnOS 统一网关入口：监听 Unix socket，把请求反向代理到本机端口上的
// cf-dns-select，并在进出两个方向上处理网关的访问前缀（/app/{appname}）。
//
// 为什么要单独一层：cf-dns-select 本体只监听 TCP 端口，页面与接口用的都是根路径（/assets、/api）；
// 飞牛统一网关只把 /app/{appname} 下的请求转发到应用目录里的 Unix socket，而且转发时保留前缀
// （官方文档的请求示例：GET /app/myapp/list）。与其让应用本体去适配 socket 和前缀，不如在这一层
// 做纯转发转换——应用代码和通用 Docker 部署方式都不用动：
//
//   - 进来的请求去掉前缀再转给应用；
//   - 返回的 HTML / JS 里把根路径地址改回带前缀的绝对地址，重定向的 Location 同理。
//
// 应用的登录鉴权照常生效：网关只负责校验飞牛登录态，这里不替应用做任何放行。
package launcher

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	// DefaultPrefix 网关访问前缀（与 app/ui/config 的 gatewayPrefix 一致）。
	DefaultPrefix = "/app/cf-dns-select"
	// DefaultSocket 监听的 socket：应用 target 目录（容器内挂载为 /app/target）下的 app.sock。
	DefaultSocket = "/app/target/app.sock"
	// DefaultUpstream 应用本体的监听地址（只监听本机回环，不映射对外端口）。
	DefaultUpstream = "http://127.0.0.1:8080"

	// maxRewriteBody 参与改写的响应体大小上限。页面与脚本都很小；API 响应不改写，不受此限制。
	maxRewriteBody = 32 << 20
)

// Config 统一网关入口的配置。
type Config struct {
	Prefix   string   // 网关访问前缀，如 /app/cf-dns-select
	Upstream *url.URL // 应用本体的监听地址
}

// gatewayUserHeaders 飞牛网关随请求转发的用户信息（X-Trim-Userid 等）。应用不使用，不往下传。
var gatewayUserHeaders = []string{"X-Trim-Userid", "X-Trim-Isadmin", "X-Trim-Username"}

var (
	// reHTMLRootURL 页面里以根路径开头的 src / href / action（协议相对地址 //host/ 不匹配）。
	reHTMLRootURL = regexp.MustCompile(`(\b(?:src|href|action)\s*=\s*["'])/([^/])`)
	// reJSRootURL 脚本里以根路径开头的接口与静态资源地址："/api/…、'/assets/…、`/api/…
	// 只认 api 与 assets 两个目录，避免误改 "/etc/…" 这类普通字符串。
	reJSRootURL = regexp.MustCompile(`(["'` + "`" + `])/(api|assets)/`)
	// reCookieRootPath Set-Cookie 里作用于根路径的 Path 属性（属性的值只能是 /）。
	reCookieRootPath = regexp.MustCompile(`(?i)(;\s*)path\s*=\s*/(\s*(?:;|$))`)
)

// NormalizePrefix 规范前缀：补上开头的 /、去掉末尾的 /。
func NormalizePrefix(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return ""
	}
	return "/" + prefix
}

// New 创建反向代理处理器。transport 为空时使用默认实现（测试可注入）。
func New(prefix string, upstream *url.URL, transport http.RoundTripper) http.Handler {
	prefix = NormalizePrefix(prefix)
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			pr.Out.Host = upstream.Host
			pr.SetXForwarded()
			for _, h := range gatewayUserHeaders {
				pr.Out.Header.Del(h)
			}
			// 网关保留前缀转发；兼容剥离了前缀的转发方式（不带前缀的请求原样透传）
			switch {
			case pr.Out.URL.Path == prefix && prefix != "":
				pr.Out.URL.Path = "/"
			case prefix != "" && strings.HasPrefix(pr.Out.URL.Path, prefix+"/"):
				pr.Out.URL.Path = strings.TrimPrefix(pr.Out.URL.Path, prefix)
			}
			pr.Out.URL.RawPath = "" // 路径已改写，交给 Go 按 Path 重新转义
		},
		ModifyResponse: func(resp *http.Response) error {
			return rewriteResponse(resp, prefix)
		},
		// 转发失败由 ErrorHandler 统一应答，这里关掉 ReverseProxy 自带的重复日志
		ErrorLog: log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("[网关入口] 转发失败 %s %s: %v", r.Method, r.URL.Path, err)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, UnavailablePage)
		},
	}
	return proxy
}

// rewriteResponse 把应用返回的内容调整到网关前缀下：根路径的跳转地址加上前缀；设在根路径的 Cookie
// 收窄到前缀；HTML / JS 里的根路径地址改为带前缀的绝对地址。其余响应（接口 JSON、样式、图片）原样放行。
func rewriteResponse(resp *http.Response, prefix string) error {
	if prefix == "" {
		return nil
	}
	if loc := resp.Header.Get("Location"); strings.HasPrefix(loc, "/") &&
		loc != prefix && !strings.HasPrefix(loc, prefix+"/") {
		resp.Header.Set("Location", prefix+loc)
	}
	// 统一网关下所有应用与飞牛系统界面同源：应用设在根路径的 Cookie 会随同一主机上的每个请求发出去
	// （其他应用的后端也能收到本应用的登录令牌）。收窄到本应用的前缀；设置与清除走同一条改写路径。
	for key, values := range resp.Header {
		if !strings.EqualFold(key, "Set-Cookie") {
			continue
		}
		for i, c := range values {
			values[i] = reCookieRootPath.ReplaceAllString(c, `${1}Path=`+replEscape(prefix)+`${2}`)
		}
	}

	var rewrite func(string) string
	switch mediaType(resp.Header.Get("Content-Type")) {
	case "text/html":
		rewrite = func(body string) string { return rewriteHTML(body, prefix) }
	case "application/javascript", "text/javascript", "application/x-javascript":
		rewrite = func(body string) string { return rewriteJS(body, prefix) }
	default:
		return nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRewriteBody+1))
	resp.Body.Close()
	if err != nil {
		return fmt.Errorf("读取应用响应失败: %w", err)
	}
	if len(body) > maxRewriteBody {
		return fmt.Errorf("应用响应超过 %d 字节，无法改写", maxRewriteBody)
	}
	out := rewrite(string(body))
	resp.Body = io.NopCloser(strings.NewReader(out))
	resp.ContentLength = int64(len(out))
	resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
	return nil
}

// rewriteHTML 把页面里根路径的 src / href / action 改为带前缀的绝对地址。
func rewriteHTML(html, prefix string) string {
	return reHTMLRootURL.ReplaceAllString(html, `${1}`+replEscape(prefix)+`/${2}`)
}

// rewriteJS 把脚本里根路径的接口 / 静态资源地址改为带前缀的绝对地址。
func rewriteJS(js, prefix string) string {
	return reJSRootURL.ReplaceAllString(js, `${1}`+replEscape(prefix)+`/${2}/`)
}

// replEscape 转义替换串里的 $（前缀由配置给出，不能让它被当成分组引用）。
func replEscape(s string) string {
	return strings.ReplaceAll(s, "$", "$$")
}

// mediaType 取 Content-Type 的媒体类型部分（小写、去空白）。
func mediaType(v string) string {
	return strings.ToLower(strings.TrimSpace(strings.SplitN(v, ";", 2)[0]))
}

// UnavailablePage 应用尚未启动或暂时连不上时返回的页面。
const UnavailablePage = `<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>CF DNS 优选</title>
<meta name="viewport" content="width=device-width, initial-scale=1">
<style>body{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;background:#f5f6f8;color:#1f2937;
display:grid;place-items:center;min-height:100vh;margin:0}.box{background:#fff;border-radius:10px;padding:28px 32px;
box-shadow:0 1px 4px rgba(0,0,0,.08);max-width:420px;text-align:center}h1{font-size:18px;margin:0 0 8px}
p{font-size:13.5px;line-height:1.7;color:#4b5563;margin:0}</style></head>
<body><div class="box"><h1>CF DNS 优选正在启动</h1><p>应用还没有准备好，或者刚刚重启。请稍等几秒后刷新页面；
如果一直打不开，请在飞牛应用中心查看本应用的运行状态和日志。</p></div></body></html>
`
