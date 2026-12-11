// Package cache 封装所有 Redis 访问
// =============================================
// 作用：
//   1. 初始化 go-redis 客户端（cache.Init）
//   2. 提供 Enabled() 让上层判断 Redis 是否可用——不可用时所有功能走降级分支
//   3. 三个业务封装分别在各文件里：
//      - token_store.go : refresh token 白名单（解决 JWT 无法撤销的问题）
//      - leaderboard.go : 排行榜 ZSet 缓存
//      - middleware/ratelimit.go 直接引用本包做接口限流
//
// 【降级策略·面试重点】Redis 是"锦上添花"而不是"命脉"：
//   - 连不上：启动时 Ping 失败 → enabled=false，服务照常启动，所有 Redis 功能跳过
//   - 运行中挂了：每次调用返回 error，调用方决定放行还是拒绝（见各函数注释）
//   - 为什么要降级：个人项目优先可用性；Redis 挂了不能让登录/查排行榜跟着挂
//
// 使用方式：
//   main.go 里 db.Initialize() 之后调用 cache.Init()
//   handler 里先 cache.Enabled() 再调用具体函数
// =============================================

package cache

import (
	"context"
	"log"
	"time"

	"github.com/redis/go-redis/v9"

	"tinyweb1/config"
)

// 客户端实例；Init 成功后非 nil，之后只读，不需要加锁
var client *redis.Client

// enabled 为 false 表示 Redis 未配置或启动时连不上
var enabled bool

// Init 初始化 Redis 客户端并测试连通性
// 任何失败都只打日志、不中断启动——Redis 不是服务的硬依赖
func Init() {
	addr := config.GetRedisAddr()
	if addr == "" {
		log.Println("ℹ️  REDIS_ADDR 为空，Redis 功能已关闭（token 白名单 / 排行榜缓存 / 限流均跳过）")
		return
	}

	c := redis.NewClient(&redis.Options{
		Addr:         addr,
		Password:     config.GetRedisPassword(),
		DB:           config.GetRedisDB(),
		DialTimeout:  2 * time.Second, // 建立 TCP 连接的上限
		ReadTimeout:  1 * time.Second, // 单次命令读响应的上限：Redis 卡住不能拖垮 HTTP 接口
		WriteTimeout: 1 * time.Second,
		PoolSize:     10, // 连接池大小，与 MySQL 连接池保持同一量级
	})

	// Ping 真正发一次 PONG 往返，确认网络和认证都通
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		log.Printf("⚠️  Redis 连接失败 [%s]: %v — Redis 功能关闭，服务降级运行", addr, err)
		_ = c.Close()
		return
	}

	client = c
	enabled = true
	log.Printf("✅ Redis 连接成功 [%s]", addr)
}

// Enabled 报告 Redis 当前是否可用
// 调用任何 Redis 函数前先检查；运行中 Redis 宕机时函数本身也会返回 error
func Enabled() bool {
	return enabled
}

// C 返回底层客户端；调用前必须先检查 Enabled()
func C() *redis.Client {
	return client
}
