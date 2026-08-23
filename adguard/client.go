package adguard

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strings"
	"time"
)

// Client 用于通过 HTTP API 向一个 AdGuard Home 实例写入 DNS 重写规则。
type Client struct {
	URL      string // 例如 http://192.168.1.2:3000
	Username string
	Password string

	http *http.Client
}

// New 创建一个 AdGuard Home 客户端。
func New(url, username, password string) *Client {
	return &Client{
		URL:      strings.TrimRight(url, "/"),
		Username: username,
		Password: password,
		http:     &http.Client{Timeout: 15 * time.Second},
	}
}

// RewriteEntry 对应 AdGuard Home 的一条 DNS 重写规则。
type RewriteEntry struct {
	Domain  string `json:"domain"`
	Answer  string `json:"answer"`
	Enabled bool   `json:"enabled"`
}

// do 发送一个带 Basic Auth 的请求到 AdGuard Home 控制接口。
func (c *Client) do(method, path string, body any) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.URL+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Username != "" || c.Password != "" {
		req.SetBasicAuth(c.Username, c.Password)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return data, fmt.Errorf("adguard api %s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, nil
}

// doWithRetry 带重试的请求：最多 attempts 次，指数退避 + 抖动。
// 仅对网络错误与 5xx 重试；4xx（如凭据错误）不重试。
func (c *Client) doWithRetry(method, path string, body any, attempts int) ([]byte, error) {
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			backoff := time.Duration(1<<uint(i-1)) * time.Second
			backoff += time.Duration(rand.Int63n(int64(500 * time.Millisecond))) // 抖动
			time.Sleep(backoff)
		}
		data, err := c.do(method, path, body)
		if err == nil {
			return data, nil
		}
		lastErr = err
		// 4xx 客户端错误不重试（凭据错误、参数错误重试无意义）
		if strings.Contains(err.Error(), "HTTP 4") {
			return nil, err
		}
	}
	return nil, fmt.Errorf("重试 %d 次后仍失败: %w", attempts, lastErr)
}

// ListRewrites 获取当前所有 DNS 重写规则。
func (c *Client) ListRewrites() ([]RewriteEntry, error) {
	data, err := c.doWithRetry(http.MethodGet, "/control/rewrite/list", nil, 3)
	if err != nil {
		return nil, err
	}
	var list []RewriteEntry
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	return list, nil
}

// SetRewrite 将 domain 的重写设置为 answer：
//   - 已存在相同且启用的条目 → 无操作（并清理多余重复条目）；
//   - 存在旧条目 → 优先用 PUT /control/rewrite/update 原子更新（无空窗），
//     更新失败（如旧版本 AGH 不支持该 API）时回退为"删旧加新"；
//   - 同域名存在多条旧条目时全部清理，避免残留生效。
func (c *Client) SetRewrite(domain, answer string) error {
	list, err := c.ListRewrites()
	if err != nil {
		return fmt.Errorf("获取重写列表失败: %w", err)
	}

	// 收集同域名的全部旧条目
	var olds []RewriteEntry
	for _, ent := range list {
		if ent.Domain == domain {
			olds = append(olds, ent)
		}
	}

	// 无旧条目：直接添加
	if len(olds) == 0 {
		return c.addRewrite(domain, answer)
	}

	// 已是最新（存在一条完全一致且启用的条目）
	for _, ent := range olds {
		if ent.Answer == answer && ent.Enabled {
			for _, other := range olds {
				if other.Answer != answer {
					if err := c.deleteRewrite(other); err != nil {
						return fmt.Errorf("清理重复重写规则失败 (%s -> %s): %w", other.Domain, other.Answer, err)
					}
				}
			}
			return nil
		}
	}

	// 更新第一条旧条目：优先 PUT update（原子，无空窗）
	target := olds[0]
	_, err = c.doWithRetry(http.MethodPut, "/control/rewrite/update", struct {
		Target RewriteEntry `json:"target"`
		Update RewriteEntry `json:"update"`
	}{
		Target: target,
		Update: RewriteEntry{Domain: domain, Answer: answer, Enabled: true},
	}, 3)
	if err != nil {
		// 回退：删旧加新（兼容旧版 AGH）
		if derr := c.deleteRewrite(target); derr != nil {
			return fmt.Errorf("更新重写失败且删除旧条目也失败: update=%v, delete=%v", err, derr)
		}
		return c.addRewrite(domain, answer)
	}

	// 清理剩余重复条目
	for _, other := range olds[1:] {
		if err := c.deleteRewrite(other); err != nil {
			return fmt.Errorf("清理重复重写规则失败 (%s -> %s): %w", other.Domain, other.Answer, err)
		}
	}
	return nil
}

// addRewrite 添加一条重写规则。
func (c *Client) addRewrite(domain, answer string) error {
	if _, err := c.doWithRetry(http.MethodPost, "/control/rewrite/add", RewriteEntry{Domain: domain, Answer: answer, Enabled: true}, 3); err != nil {
		return fmt.Errorf("添加重写规则失败 (%s -> %s): %w", domain, answer, err)
	}
	return nil
}

// deleteRewrite 删除一条重写规则。
func (c *Client) deleteRewrite(ent RewriteEntry) error {
	if _, err := c.doWithRetry(http.MethodPost, "/control/rewrite/delete", ent, 3); err != nil {
		return fmt.Errorf("删除重写规则失败 (%s -> %s): %w", ent.Domain, ent.Answer, err)
	}
	return nil
}

// RemoveRewrite 删除指定域名的全部重写规则（忽略不存在的情况）。
func (c *Client) RemoveRewrite(domain string) error {
	list, err := c.ListRewrites()
	if err != nil {
		return err
	}
	for _, ent := range list {
		if ent.Domain == domain {
			if err := c.deleteRewrite(ent); err != nil {
				return err
			}
		}
	}
	return nil
}
