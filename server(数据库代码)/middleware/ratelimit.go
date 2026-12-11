// 接口限流 + 请求超时中间件
// =============================================
// 本文件新增两件东西（2026-10 后端面试优化）：
//   - RateLimitMiddleware : 按 IP 的固定窗口限流，Redis Lua 保证 INCR+EXPIRE 原子
//   - TimeoutMiddleware   : 给 /api/ 请求加总处理时限，配合 db.FromRequest(r) 生效
// 认证中间件 AuthMiddleware / OptionalAuthMiddleware 在同目录 auth.go
// =============================================

package middleware

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"tinyweb1/cache"
)

// ============================================================
// 接口限流（固定窗口，按 IP）
// ============================================================

// rateLimitScript 固定窗口计数：
//   KEYS[1] = 计数 key（含 IP 和路径），ARGV[1] = 窗口内允许的最大次数，ARGV[2] = 窗口秒数
//
// 【面试重点】为什么要用 Lua：
//   INCR 和 EXPIRE 是两条命令。如果先 INCR 成功、还没来得及 EXPIRE 服务就崩了，
//   这个 key 就永不过期，该 IP 会被永久限流。把两步放进一个脚本，Redis 单线程
//   顺序执行整个脚本，中间不会被其他客户端插队——要么都做，要么都没做。
//
// 固定窗口的已知缺陷（面试常追问）：临界突刺。
//   例如每分钟 10 次：用户在 00:59 打 10 次、01:01 再打 10 次，2 秒内实际 20 次。
//   更严谨的做法是滑动窗口（ZSet 存每次请求的时间戳，ZREMRANGEBYSCORE 清掉窗口外的，
//   再 ZCARD 计数），代价是内存从 O(1) 变成 O(窗口内请求数)。留言板场景固定窗口够用。
var rateLimitScript = redis.NewScript(`
local current = redis.call('INCR', KEYS[1])
if current == 1 then
	redis.call('EXPIRE', KEYS[1], ARGV[2])
end
if current > tonumber(ARGV[1]) then
	return 0
end
return 1
`)

// RateLimitMiddleware 按「客户端 IP + 请求路径」限流，每个 window 内最多 limit 次
// 签名和 AuthMiddleware 一致，可以直接套在 handler 外面
//
// 降级策略：Redis 不可用时直接放行。限流是防刷手段，不能因为它挂了把正常用户也挡住
func RateLimitMiddleware(limit int, window time.Duration) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !cache.Enabled() {
				next.ServeHTTP(w, r)
				return
			}

			key := fmt.Sprintf("ratelimit:%s:%s", clientIP(r), r.URL.Path)
			ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
			defer cancel()

			allowed, err := rateLimitScript.Run(ctx, cache.C(), []string{key}, limit, int(window.Seconds())).Int()
			if err != nil {
				log.Printf("⚠️  限流脚本执行失败，放行: %v", err)
				next.ServeHTTP(w, r)
				return
			}
			if allowed == 0 {
				// Retry-After 告诉客户端多少秒后可以重试（HTTP 429 的标准配套头）
				w.Header().Set("Retry-After", strconv.Itoa(int(window.Seconds())))
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusTooManyRequests)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"code":    429,
					"message": "请求过于频繁，请稍后再试",
					"data":    nil,
				})
				return
			}
			next.ServeHTTP(w, r)
		}
	}
}

// clientIP 取客户端真实 IP，优先级：X-Forwarded-For → X-Real-IP → RemoteAddr
// 和 handler/visit.go 里的 getClientIP 逻辑一致；middleware 不能 import handler（会循环依赖），所以各留一份
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		// 多级代理时格式是 "客户端, 代理1, 代理2"，第一个才是真实客户端
		if i := strings.IndexByte(xff, ','); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		return strings.TrimSpace(xri)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ============================================================
// 请求超时
// ============================================================

// TimeoutMiddleware 给所有 /api/ 请求加一个总处理时限
// 超时后 r.Context() 被取消，handler 里所有 WithContext(r.Context()) 的 DB / Redis 调用会立刻返回错误
//
// 【面试重点】为什么必须配合 db.FromRequest(r) 一起用：
//   这个中间件本身只能"取消 ctx"，不能强行杀死正在跑的 handler。
//   如果 handler 里的 DB 调用没有绑定 ctx，查询会一直跑到底，超时形同虚设。
//   绑定之后：ctx 到期 → database/sql 通知驱动 → 驱动向 MySQL 发 KILL QUERY → 查询立即中止并释放连接
//
// 为什么只包 /api/ 不包静态文件：下载一张大图可能超过 5 秒，不能被掐断
func TimeoutMiddleware(next http.Handler, timeout time.Duration) http.Handler {
	// 标准库 TimeoutHandler：超时后写 503，并丢弃 handler 之后的任何写入（避免响应里出现两段内容）
	th := http.TimeoutHandler(next, timeout, `{"code":503,"message":"请求处理超时","data":null}`)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			th.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
