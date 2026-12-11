// refresh token 白名单
// =============================================
// 解决什么问题：
//   JWT 是无状态的——服务端不存任何东西，只验签名和过期时间。
//   好处是不查库、天然支持多实例；代价是「签出去就收不回」：
//   用户点登出、改密码、账号被封，旧的 refresh token 在 7 天内依然有效。
//
// 怎么解决：
//   登录时把 refresh token 写进 Redis 白名单（SET ... EX 7天）；
//   刷新时先验 JWT 签名，再查白名单——查不到就拒绝；
//   登出时 DEL 掉，这个 token 立刻作废。
//   Access token 有效期只有 2 小时，不进白名单，让它自然过期。
//
// 【面试点】
//   - 为什么 key 用 sha256(token)：JWT 几百个字符，直接当 key 浪费内存；
//     哈希后固定 64 个十六进制字符，且不可逆推回 token
//   - 为什么只存 userID 不存整个 session：用户信息 JWT 里已经有，Redis 只负责回答
//     "这个 token 有没有被撤销"，一个字段够了
//   - TTL 为什么是 7 天：和 utils.GenerateTokenPair 里 refresh token 的 exp 一致，
//     Redis 自动过期，不需要写定时清理任务
//   - 刷新时为什么要"轮换"：旧 token 作废、新 token 入库。不轮换的话一个 token
//     7 天内无限次使用，一旦泄露等于账号被长期持有
// =============================================

package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"
)

// ErrRedisUnavailable 表示 Redis 未启用或当前不可用
// 调用方据此决定降级策略：刷新接口 fail-open（放行），登出接口 fail-closed（报错）
var ErrRedisUnavailable = errors.New("redis unavailable")

const (
	// refreshTokenTTL 与 utils.GenerateTokenPair 里 refresh token 的有效期一致
	refreshTokenTTL = 7 * 24 * time.Hour
	// opTimeout 单次 Redis 操作的上限。Redis 卡住时接口最多多等这么久
	opTimeout = 500 * time.Millisecond
)

// refreshTokenKey 把 token 映射成 Redis key
func refreshTokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "refresh:" + hex.EncodeToString(sum[:])
}

// StoreRefreshToken 登录 / 刷新成功后把 refresh token 登记进白名单
func StoreRefreshToken(token string, userID uint) error {
	if !Enabled() {
		return ErrRedisUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	return C().Set(ctx, refreshTokenKey(token), userID, refreshTokenTTL).Err()
}

// RefreshTokenExists 查白名单里有没有这个 token
// 返回 ErrRedisUnavailable / 其他 error 时调用方自行决定放行还是拒绝
func RefreshTokenExists(token string) (bool, error) {
	if !Enabled() {
		return false, ErrRedisUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	n, err := C().Exists(ctx, refreshTokenKey(token)).Result()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// RevokeRefreshToken 登出时把 token 从白名单删除
func RevokeRefreshToken(token string) error {
	if !Enabled() {
		return ErrRedisUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	return C().Del(ctx, refreshTokenKey(token)).Err()
}
