package web

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// auth 中间件：会话 Token 鉴权 + 来源 CIDR 白名单。

// sessionTTL 会话有效期。
const sessionTTL = 24 * time.Hour

type sessionStore struct {
	token     atomic.Pointer[session]
	generator func() (string, error)
}

type session struct {
	value   string
	expires time.Time
}

func newSessionStore() *sessionStore {
	return &sessionStore{generator: randomToken}
}

// RandomPassword 生成 20 位随机密码（字母数字，去除易混淆字符）。
func RandomPassword() (string, error) {
	const charset = "abcdefghjkmnpqrstuvwxyzABCDEFGHJKMNPQRSTUVWXYZ23456789"
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, 20)
	for i := range out {
		out[i] = charset[int(b[i])%len(charset)]
	}
	return string(out), nil
}

// randomToken 生成 256 位随机 Token。
func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// newSession 创建一个新会话。
func (s *sessionStore) newSession() (string, error) {
	tok, err := s.generator()
	if err != nil {
		return "", err
	}
	s.token.Store(&session{value: tok, expires: time.Now().Add(sessionTTL)})
	return tok, nil
}

// valid 检查 Token 是否有效（恒定时间比较）。
func (s *sessionStore) valid(tok string) bool {
	cur := s.token.Load()
	if cur == nil || tok == "" {
		return false
	}
	if time.Now().After(cur.expires) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(cur.value)) == 1
}

// cidrList 来源 CIDR 白名单。
type cidrList struct {
	nets []*net.IPNet
}

// ParseCIDRs 解析逗号分隔的 CIDR 列表；为空时返回错误（必须显式配置）。
func ParseCIDRs(s string) (*cidrList, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("必须通过环境变量 DSA_ALLOWED_CIDRS 显式配置允许访问 Dashboard 的来源网段（例如 192.168.0.0/23）")
	}
	cl := &cidrList{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "/") {
			// 单个 IP 视为 /32 或 /128
			if ip := net.ParseIP(part); ip != nil {
				if ip.To4() != nil {
					part += "/32"
				} else {
					part += "/128"
				}
			}
		}
		_, n, err := net.ParseCIDR(part)
		if err != nil {
			return nil, fmt.Errorf("非法的 CIDR %q: %w", part, err)
		}
		cl.nets = append(cl.nets, n)
	}
	if len(cl.nets) == 0 {
		return nil, fmt.Errorf("DSA_ALLOWED_CIDRS 未包含任何有效网段")
	}
	return cl, nil
}

// contains 检查 IP 是否在白名单内。
func (cl *cidrList) contains(ipStr string) bool {
	ip, _, err := net.SplitHostPort(ipStr)
	if err != nil {
		ip = ipStr
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	for _, n := range cl.nets {
		if n.Contains(parsed) {
			return true
		}
	}
	return false
}

// extractToken 从请求中提取 Token：优先 Authorization: Bearer <token>，其次 cookie。
func extractToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	if c, err := r.Cookie("dsa_token"); err == nil {
		return c.Value
	}
	return r.URL.Query().Get("token")
}

// authMiddleware 包装需要鉴权的 handler。
func (s *Server) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 1. 来源 CIDR 白名单
		if s.allowedCIDRs != nil && !s.allowedCIDRs.contains(r.RemoteAddr) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "来源 IP 不在允许的网段内"})
			return
		}
		// 2. 会话 Token
		if !s.sessions.valid(extractToken(r)) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录或会话已过期"})
			return
		}
		next(w, r)
	}
}

// handleLogin 登录：校验密码，签发会话 Token（写入 HttpOnly cookie 并返回 body）。
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.allowedCIDRs != nil && !s.allowedCIDRs.contains(r.RemoteAddr) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "来源 IP 不在允许的网段内"})
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	if subtle.ConstantTimeCompare([]byte(in.Password), []byte(s.password)) != 1 {
		// 简单防爆破：失败后短暂等待
		time.Sleep(500 * time.Millisecond)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "密码错误"})
		return
	}
	tok, err := s.sessions.newSession()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成会话失败"})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "dsa_token",
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	writeJSON(w, http.StatusOK, map[string]string{"token": tok})
}
