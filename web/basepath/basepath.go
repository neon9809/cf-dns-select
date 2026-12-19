// Package basepath 让只按根路径（/assets、/api）设计的处理器可以在一个访问前缀下工作。
//
// 适用场景：反向代理或飞牛 fnOS 统一网关按前缀转发请求（GET /app/myapp/api/status），
// 而页面与接口用的都是根路径。与其让各个 handler 去适配前缀，不如在入口处做纯转发转换：
//   - 进来的请求去掉前缀再交给应用；
//   - 返回的 HTML / JS 里把根路径地址改回带前缀的绝对地址，重定向的 Location 同理；
//   - 设在根路径的 Cookie 收窄到前缀（统一网关下所有应用与系统界面同源，Path=/ 的 Cookie
//     会随同一主机上的每个请求发出去，其他应用的后端也能收到）。
//
// 其余响应（接口 JSON、样式、图片）原样放行。应用的登录鉴权照常生效。
package basepath

import (
	"bytes"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// maxRewriteBody 参与改写的响应体大小上限。页面与脚本都很小；API 响应不改写，不受此限制。
const maxRewriteBody = 32 << 20

var (
	// reHTMLRootURL 页面里以根路径开头的 src / href / action（协议相对地址 //host/ 不匹配）。
	reHTMLRootURL = regexp.MustCompile(`(\b(?:src|href|action)\s*=\s*["'])/([^/])`)
	// reJSRootURL 脚本里以根路径开头的接口与静态资源地址："/api/…、'/assets/…、`/api/…
	// 只认 api 与 assets 两个目录，避免误改 "/etc/…" 这类普通字符串。
	reJSRootURL = regexp.MustCompile(`(["'` + "`" + `])/(api|assets)/`)
	// reCookieRootPath Set-Cookie 里作用于根路径的 Path 属性（属性的值只能是 /）。
	reCookieRootPath = regexp.MustCompile(`(?i)(;\s*)path\s*=\s*/(\s*(?:;|$))`)
)

// Normalize 规范前缀：补上开头的 /、去掉末尾的 /。空串表示不使用前缀。
func Normalize(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return ""
	}
	return "/" + prefix
}

// Strip 把 next 包成可以在 prefix 下工作的处理器；prefix 为空时原样返回 next。
// 网关保留前缀转发；不带前缀的请求（去掉了前缀的转发方式）原样透传。
func Strip(prefix string, next http.Handler) http.Handler {
	prefix = Normalize(prefix)
	if prefix == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == prefix:
			r.URL.Path = "/"
			r.URL.RawPath = ""
		case strings.HasPrefix(r.URL.Path, prefix+"/"):
			r.URL.Path = strings.TrimPrefix(r.URL.Path, prefix)
			r.URL.RawPath = ""
		}
		rw := newRewriter(w, prefix, r.Method == http.MethodHead)
		if rw.headOnly {
			// HEAD 的响应头应与 GET 一致，而改写会改变正文长度；处理器对 HEAD 又不输出正文
			//（如 http.FileServer），无从改写。因此按 GET 执行处理器，拿到完整正文后只输出响应头。
			get := r.Clone(r.Context())
			get.Method = http.MethodGet
			next.ServeHTTP(rw, get)
		} else {
			next.ServeHTTP(rw, r)
		}
		rw.finish()
	})
}

// rewriter 改写发往客户端的响应头，并按需缓冲、改写响应体。
type rewriter struct {
	http.ResponseWriter
	prefix string

	headerDone bool // 已处理过状态行：状态码已定、响应头已改写（以第一次为准，同标准库）
	headerSent bool // 状态行已发给客户端
	code       int

	headOnly bool // HEAD 请求：正文只用来算 Content-Length，不输出
	buffer   bool // 正文先缓冲，处理器返回后再输出（需要改写，或 HEAD 请求）
	rewrite  bool // 缓冲的正文需要改写（页面、脚本）
	buf      bytes.Buffer
}

func newRewriter(w http.ResponseWriter, prefix string, headOnly bool) *rewriter {
	return &rewriter{ResponseWriter: w, prefix: prefix, code: http.StatusOK, headOnly: headOnly}
}

// WriteHeader 调整响应头（跳转地址、Cookie 作用域）。需要缓冲正文的响应把状态行留到 finish 再发，
// 这样才能给出改写后的 Content-Length。
func (w *rewriter) WriteHeader(code int) {
	if w.headerDone {
		return
	}
	w.headerDone = true
	w.code = code
	h := w.Header()
	if loc := h.Get("Location"); isRootPath(loc, w.prefix) {
		h.Set("Location", w.prefix+loc)
	}
	// 设置与清除 Cookie 走同一条改写路径，Path 保持一致
	for key, values := range h {
		if !strings.EqualFold(key, "Set-Cookie") {
			continue
		}
		for i, c := range values {
			values[i] = reCookieRootPath.ReplaceAllString(c, `${1}Path=`+replEscape(w.prefix)+`${2}`)
		}
	}

	// 没有正文的响应（304 等）只改响应头
	bodyLess := code >= 100 && code < 200 || code == http.StatusNoContent || code == http.StatusNotModified
	kind := mediaType(h.Get("Content-Type"))
	w.rewrite = kind == "text/html" || isJavaScript(kind)
	w.buffer = !bodyLess && (w.rewrite || w.headOnly)
	if w.buffer {
		h.Del("Content-Length") // 正文长度会变，由 finish 重新给出
		return
	}
	w.sendHeader()
}

func (w *rewriter) sendHeader() {
	if w.headerSent {
		return
	}
	w.headerSent = true
	w.ResponseWriter.WriteHeader(w.code)
}

func (w *rewriter) Write(p []byte) (int, error) {
	if !w.headerDone {
		// 处理器没有显式写状态行：按标准库的约定推断 Content-Type，再决定是否改写
		if w.Header().Get("Content-Type") == "" && len(p) > 0 {
			w.Header().Set("Content-Type", http.DetectContentType(p))
		}
		w.WriteHeader(http.StatusOK)
	}
	if !w.buffer {
		return w.ResponseWriter.Write(p)
	}
	if w.buf.Len()+len(p) > maxRewriteBody {
		// 超出上限：放弃改写，把已缓冲的内容原样放出，之后直接透传
		w.buffer = false
		w.rewrite = false
		w.sendHeader()
		w.buf.WriteTo(w.ResponseWriter)
		if w.headOnly {
			return len(p), nil
		}
		return w.ResponseWriter.Write(p)
	}
	w.buf.Write(p)
	return len(p), nil
}

// Flush 正文还在缓冲的响应不向下刷（不完整）；其余响应透传。
func (w *rewriter) Flush() {
	if !w.buffer {
		if f, ok := w.ResponseWriter.(http.Flusher); ok {
			f.Flush()
		}
	}
}

// finish 在处理器返回后输出缓冲的正文；处理器没有任何输出时（只设了 Cookie 等）
// 在这里补 200，让响应头的改写同样生效。
func (w *rewriter) finish() {
	if !w.headerDone {
		w.WriteHeader(http.StatusOK)
	}
	if !w.buffer {
		return
	}
	body := w.buf.Bytes()
	if w.rewrite {
		body = rewrite(mediaType(w.Header().Get("Content-Type")), body, w.prefix)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.sendHeader()
	if !w.headOnly {
		_, _ = w.ResponseWriter.Write(body)
	}
}

// isRootPath 判断地址是否为根路径的站内地址：以单个 / 开头（排除 //host/ 协议相对地址）且不在前缀下。
func isRootPath(target, prefix string) bool {
	return strings.HasPrefix(target, "/") && !strings.HasPrefix(target, "//") &&
		target != prefix && !strings.HasPrefix(target, prefix+"/")
}

// rewrite 把页面 / 脚本里根路径地址改为带前缀的绝对地址。
func rewrite(kind string, body []byte, prefix string) []byte {
	var re *regexp.Regexp
	var replacement string
	if kind == "text/html" {
		re, replacement = reHTMLRootURL, `${1}`+replEscape(prefix)+`/${2}`
	} else {
		re, replacement = reJSRootURL, `${1}`+replEscape(prefix)+`/${2}/`
	}
	return re.ReplaceAll(body, []byte(replacement))
}

// replEscape 转义替换串里的 $（前缀由配置给出，不能让它被当成分组引用）。
func replEscape(s string) string {
	return strings.ReplaceAll(s, "$", "$$")
}

func isJavaScript(kind string) bool {
	switch kind {
	case "application/javascript", "text/javascript", "application/x-javascript":
		return true
	}
	return false
}

// mediaType 取 Content-Type 的媒体类型部分（小写、去空白）。
func mediaType(v string) string {
	return strings.ToLower(strings.TrimSpace(strings.SplitN(v, ";", 2)[0]))
}
