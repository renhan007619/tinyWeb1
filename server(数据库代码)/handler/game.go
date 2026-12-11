// Package handler 游戏相关API处理器
// =============================================
// 作用：
//
//	处理游戏排行榜相关的HTTP请求
//
// 路由：
//
//	POST   /api/game/flappy-bird/score      - 保存游戏得分
//	GET    /api/game/flappy-bird/leaderboard - 获取排行榜（全服Top10 + 个人Top5）
//	GET    /api/game/flappy-bird/my-scores   - 获取个人所有得分记录
//
// =============================================
package handler

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"tinyweb1/cache"
	"tinyweb1/middleware"
	"tinyweb1/model"

	"gorm.io/gorm"
)

// GameHandler 游戏处理器结构体
type GameHandler struct {
	DB *gorm.DB
}

// NewGameHandler 创建游戏处理器实例
func NewGameHandler(db *gorm.DB) *GameHandler {
	return &GameHandler{DB: db}
}

// ============================================
// HTTP适配器函数：将handler函数转换为标准库格式
// ============================================

// SaveScoreHandler 保存得分HTTP处理器
func SaveScoreHandler(h *GameHandler, w http.ResponseWriter, r *http.Request) {
	// 从JWT上下文中获取用户ID（由中间件设置）
	userID := r.Context().Value(middleware.UserIDKey)
	if userID == nil {
		sendJSON(w, http.StatusUnauthorized, model.ErrorResponse(401, "请先登录"))
		return
	}

	var req model.SaveScoreRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "参数错误："+err.Error()))
		return
	}

	// 创建得分记录（MySQL 是唯一真相，先落库）
	score := model.FlappyBirdScore{
		UserID:   userID.(uint),
		Score:    req.Score,
		GameTime: req.GameTime,
		PlayedAt: time.Now(),
	}

	if err := h.DB.WithContext(r.Context()).Create(&score).Error; err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "保存得分失败"))
		return
	}

	// 同步排行榜 ZSet（只在该用户新高分时更新）。
	// Redis 失败不影响"得分已保存"这个事实——下次读排行榜发现 ZSet 为空会自动从 MySQL 重建
	if err := cache.UpdateScore(score.UserID, score.Score); err != nil && !errors.Is(err, cache.ErrRedisUnavailable) {
		log.Printf("⚠️  排行榜 ZSet 更新失败（下次读取时重建）: %v", err)
	}

	sendJSON(w, http.StatusOK, model.SuccessResponse(map[string]interface{}{
		"message": "得分已保存",
		"score":   req.Score,
	}))
}

// loadGlobalTop10 取全服 Top10，三级策略：
//  1. Redis ZSet 命中 → 按 N 个 userID 回 MySQL 补明细（最快）
//  2. ZSet 为空（Redis 刚启动）→ 从 MySQL GROUP BY 重建 ZSet，再读一次
//  3. Redis 不可用 → 原来的 LEFT JOIN 查询（功能不受影响）
func (h *GameHandler) loadGlobalTop10(r *http.Request) []model.ScoreItem {
	if cache.Enabled() {
		entries, ok := cache.TopN(10)
		if !ok {
			h.rebuildLeaderboard(r)
			entries, ok = cache.TopN(10)
		}
		if ok {
			return h.fillTop10Details(r, entries)
		}
	}
	return h.loadGlobalTop10FromDB(r)
}

// fillTop10Details ZSet 只知道"谁在前 10、分数多少"，
// 用户名 / 游戏时长 / 游戏时间要按这 10 个 ID 回 MySQL 补——走 user_id 索引，很快
func (h *GameHandler) fillTop10Details(r *http.Request, entries []cache.LeaderboardEntry) []model.ScoreItem {
	database := h.DB.WithContext(r.Context())
	ids := make([]uint, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.UserID)
	}

	// 每个用户的最高分那条：按 score DESC 排序后，每个 userID 出现的第一条就是
	var rows []model.FlappyBirdScore
	database.Where("user_id IN ?", ids).Order("score DESC, played_at ASC").Find(&rows)
	best := make(map[uint]model.FlappyBirdScore, len(ids))
	for _, row := range rows {
		if _, seen := best[row.UserID]; !seen {
			best[row.UserID] = row
		}
	}

	var users []model.User
	database.Select("id, username").Where("id IN ?", ids).Find(&users)
	names := make(map[uint]string, len(users))
	for _, u := range users {
		names[u.ID] = u.Username
	}

	out := make([]model.ScoreItem, 0, len(entries))
	for i, e := range entries {
		b := best[e.UserID]
		out = append(out, model.ScoreItem{
			Username: names[e.UserID],
			Score:    e.Score,
			GameTime: b.GameTime,
			PlayedAt: b.PlayedAt,
			Rank:     i + 1,
		})
	}
	return out
}

// rebuildLeaderboard 缓存预热：一条 GROUP BY 把"每个用户的最高分"灌进 ZSet
func (h *GameHandler) rebuildLeaderboard(r *http.Request) {
	var rows []struct {
		UserID uint
		Max    int
	}
	if err := h.DB.WithContext(r.Context()).Model(&model.FlappyBirdScore{}).
		Select("user_id, MAX(score) AS max").
		Group("user_id").
		Scan(&rows).Error; err != nil {
		log.Printf("⚠️  排行榜重建查询失败: %v", err)
		return
	}
	entries := make([]cache.LeaderboardEntry, 0, len(rows))
	for _, row := range rows {
		entries = append(entries, cache.LeaderboardEntry{UserID: row.UserID, Score: row.Max})
	}
	if err := cache.RebuildLeaderboard(entries); err != nil {
		log.Printf("⚠️  排行榜重建写入失败: %v", err)
	}
}

// loadGlobalTop10FromDB Redis 不可用时的兜底：原来的 LEFT JOIN 排除法
func (h *GameHandler) loadGlobalTop10FromDB(r *http.Request) []model.ScoreItem {
	var top10 []model.ScoreItem
	err := h.DB.WithContext(r.Context()).Raw(`
		SELECT 
			u.username,
			fbs.score,
			fbs.game_time,
			fbs.played_at,
			0 as ` + "`rank`" + `
		FROM flappy_bird_scores fbs
		JOIN users u ON fbs.user_id = u.id
		LEFT JOIN flappy_bird_scores fbs2 
			ON fbs.user_id = fbs2.user_id 
			AND (
				fbs.score < fbs2.score 
				OR (fbs.score = fbs2.score AND fbs.played_at > fbs2.played_at)
			)
		WHERE fbs2.id IS NULL
		ORDER BY fbs.score DESC, fbs.played_at ASC
		LIMIT 10
	`).Scan(&top10).Error

	if err != nil {
		return []model.ScoreItem{}
	}
	for i := range top10 {
		top10[i].Rank = i + 1
	}
	return top10
}

// GetLeaderboardHandler 获取排行榜HTTP处理器（公开接口，无需登录）
func GetLeaderboardHandler(h *GameHandler, w http.ResponseWriter, r *http.Request) {
	// 从JWT上下文中获取用户ID（可能未登录）
	userID := r.Context().Value(middleware.UserIDKey)
	uid := uint(0)
	isLoggedIn := false
	if userID != nil {
		uid = userID.(uint)
		isLoggedIn = true
	}

	// 1. 获取全服Top10 - 每个用户只显示最好成绩（Redis ZSet 优先，MySQL 兜底）
	globalTop10 := h.loadGlobalTop10(r)

	// 2. 获取个人Top5（仅登录用户）
	var myTop5 []model.ScoreItem
	if isLoggedIn {
		// 先获取用户所有记录，按分数降序
		err := h.DB.WithContext(r.Context()).Raw(`
			SELECT 
				u.username,
				fbs.score,
				fbs.game_time,
				fbs.played_at,
				0 as `+"`rank`"+`
			FROM flappy_bird_scores fbs
			JOIN users u ON fbs.user_id = u.id
			WHERE fbs.user_id = ?
			ORDER BY fbs.score DESC, fbs.played_at DESC
			LIMIT 5
		`, uid).Scan(&myTop5).Error

		if err != nil {
			myTop5 = []model.ScoreItem{}
		}

		// 手动设置排名
		for i := range myTop5 {
			myTop5[i].Rank = i + 1
		}
	}

	// 3. 获取个人最高分（仅登录用户）
	var myBestScore int
	if isLoggedIn {
		h.DB.WithContext(r.Context()).Model(&model.FlappyBirdScore{}).
			Where("user_id = ?", uid).
			Select("COALESCE(MAX(score), 0)").
			Scan(&myBestScore)
	}

	// 4. 获取总游戏次数
	var totalPlays int64
	h.DB.WithContext(r.Context()).Model(&model.FlappyBirdScore{}).Count(&totalPlays)

	sendJSON(w, http.StatusOK, model.SuccessResponse(model.LeaderboardResponse{
		GlobalTop10: globalTop10,
		MyTop5:      myTop5,
		MyBestScore: myBestScore,
		TotalPlays:  totalPlays,
		IsLoggedIn:  isLoggedIn,
	}))
}

// GetMyScoresHandler 获取个人所有得分HTTP处理器
func GetMyScoresHandler(h *GameHandler, w http.ResponseWriter, r *http.Request) {
	// 从JWT上下文中获取用户ID
	userID := r.Context().Value(middleware.UserIDKey)
	if userID == nil {
		sendJSON(w, http.StatusUnauthorized, model.ErrorResponse(401, "请先登录"))
		return
	}
	uid := userID.(uint)

	// 获取个人所有得分（按得分降序，最多50条）
	var scores []model.ScoreItem
	err := h.DB.WithContext(r.Context()).Raw(`
		SELECT 
			u.username,
			fbs.score,
			fbs.game_time,
			fbs.played_at,
			0 as `+"`rank`"+`
		FROM flappy_bird_scores fbs
		JOIN users u ON fbs.user_id = u.id
		WHERE fbs.user_id = ?
		ORDER BY fbs.score DESC, fbs.played_at ASC
		LIMIT 50
	`, uid).Scan(&scores).Error

	if err != nil {
		scores = []model.ScoreItem{}
	}

	// 手动设置排名
	for i := range scores {
		scores[i].Rank = i + 1
	}

	// 获取统计数据
	var bestScore int
	var totalGames int64
	var totalTime int

	h.DB.WithContext(r.Context()).Model(&model.FlappyBirdScore{}).
		Where("user_id = ?", uid).
		Select("COALESCE(MAX(score), 0)").
		Scan(&bestScore)

	h.DB.WithContext(r.Context()).Model(&model.FlappyBirdScore{}).
		Where("user_id = ?", uid).
		Count(&totalGames)

	h.DB.WithContext(r.Context()).Model(&model.FlappyBirdScore{}).
		Where("user_id = ?", uid).
		Select("COALESCE(SUM(game_time), 0)").
		Scan(&totalTime)

	sendJSON(w, http.StatusOK, model.SuccessResponse(model.PersonalScoreResponse{
		Scores:     scores,
		BestScore:  bestScore,
		TotalGames: totalGames,
		TotalTime:  totalTime,
	}))
}
