// 排行榜缓存（Redis ZSet）
// =============================================
// 解决什么问题：
//   原来全服 Top10 的 SQL 是 flappy_bird_scores 自关联 LEFT JOIN 排除法
//   （"找出没有被更高分超越的记录"），每多一条得分记录，这个查询就重一圈。
//   排行榜是典型的「写少读多 + 要排序」场景，正好是 ZSet 的主场。
//
// 分工：
//   - MySQL flappy_bird_scores 表：存每一条得分明细，是唯一真相（source of truth）
//   - Redis leaderboard:flappy_bird（ZSet）：只存每个用户的最高分，member=userID，score=分数
//   - 读排行榜：ZREVRANGE 取前 N 个 userID（O(logN)），再按这 N 个 ID 回 MySQL 补用户名/时间
//   - Redis 空了：从 MySQL 一次 GROUP BY 重建（缓存预热）
//   - Redis 挂了：回退到原来的 LEFT JOIN 查询
//
// 【面试点】
//   - ZSet 底层 = 哈希表（member→score，O(1) 查分）+ 跳表（按 score 有序，范围取 TopN）
//   - 为什么用跳表不用红黑树：范围查询 ZRANGE 只要从起点顺着底层链表走；
//     红黑树范围查询要做中序遍历，实现复杂得多；跳表插入删除只需改局部指针
//   - 为什么用 Lua 脚本：ZSCORE 和 ZADD 分两步发，中间可能被别的客户端插队；
//     Redis 单线程执行脚本，整个脚本对其他客户端是原子的
//   - 为什么不用 ZADD GT：GT（只在新分更高时更新）是 Redis 6.2 才有的参数，
//     Ubuntu 22.04 apt 装的是 6.0，用 Lua 兼容所有版本
// =============================================

package cache

import (
	"context"
	"log"
	"strconv"

	"github.com/redis/go-redis/v9"
)

const leaderboardKey = "leaderboard:flappy_bird"

// zaddIfGreater 只在 ARGV[1]（新分数）大于该用户现有分数时写入
// KEYS[1] = ZSet key, ARGV[1] = 新分数, ARGV[2] = userID（字符串）
var zaddIfGreater = redis.NewScript(`
local cur = redis.call('ZSCORE', KEYS[1], ARGV[2])
if (not cur) or tonumber(ARGV[1]) > tonumber(cur) then
	return redis.call('ZADD', KEYS[1], ARGV[1], ARGV[2])
end
return 0
`)

// LeaderboardEntry 排行榜里的一条：用户 ID + 最高分
type LeaderboardEntry struct {
	UserID uint
	Score  int
}

// UpdateScore 用户保存得分后，同步更新排行榜（只在高分时生效）
// Redis 不可用时返回 ErrRedisUnavailable，调用方只记日志
func UpdateScore(userID uint, score int) error {
	if !Enabled() {
		return ErrRedisUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	return zaddIfGreater.Run(ctx, C(), []string{leaderboardKey}, score, strconv.FormatUint(uint64(userID), 10)).Err()
}

// TopN 取分数最高的前 N 名。第二个返回值为 false 表示 Redis 不可用或为空，调用方应回退到 MySQL
func TopN(n int) ([]LeaderboardEntry, bool) {
	if !Enabled() {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()

	res, err := C().ZRevRangeWithScores(ctx, leaderboardKey, 0, int64(n-1)).Result()
	if err != nil {
		log.Printf("⚠️  读排行榜失败，回退 MySQL: %v", err)
		return nil, false
	}
	out := make([]LeaderboardEntry, 0, len(res))
	for _, z := range res {
		member, _ := z.Member.(string)
		uid, err := strconv.ParseUint(member, 10, 64)
		if err != nil {
			continue
		}
		out = append(out, LeaderboardEntry{UserID: uint(uid), Score: int(z.Score)})
	}
	return out, len(out) > 0
}

// RebuildLeaderboard 从 MySQL 的聚合结果重建整个 ZSet（缓存冷启动 / 预热）
// 用 ZAddNX：只添加不存在的成员，避免重建期间覆盖掉刚写入的新高分
func RebuildLeaderboard(entries []LeaderboardEntry) error {
	if !Enabled() {
		return ErrRedisUnavailable
	}
	if len(entries) == 0 {
		return nil
	}
	members := make([]redis.Z, 0, len(entries))
	for _, e := range entries {
		members = append(members, redis.Z{
			Score:  float64(e.Score),
			Member: strconv.FormatUint(uint64(e.UserID), 10),
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	return C().ZAddNX(ctx, leaderboardKey, members...).Err()
}
