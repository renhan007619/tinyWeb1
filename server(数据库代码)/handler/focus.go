// Package handler 专注时间（Focus Time）相关的 HTTP API handlers
// =============================================
// 作用：
//   实现专注时间记录和统计的 RESTful API，帮助用户追踪学习/工作时长。
//
// API 接口列表：
//   POST /api/focus/session      → 创建一条专注记录
//   GET  /api/focus/today        → 获取今日专注统计
//   GET  /api/focus/summary      → 获取历史总览（每日统计）
//   GET  /api/focus/history      → 获取某日详细记录
//   POST /api/focus/tags         → 创建自定义标签
//   GET  /api/focus/tags         → 获取标签列表
//
// 数据流向：
//   前端 fetch() → Go HTTP handler → GORM 查询 → MySQL → JSON 响应 → 前端处理
//
// 当前用户处理：
//   暂时使用固定 user_id=1（defaultUser），后续接入 JWT 后从 token 获取
// =============================================

package handler

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"tinyweb1/db"
	"tinyweb1/middleware"
	"tinyweb1/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// errNoFragments 表示事务内加锁查询后确认「今天没有可提现的碎片」
// 用包级变量而不是每次 errors.New，方便调用方用 errors.Is 精确判断
var errNoFragments = errors.New("no fragments to cash out")

// maxDailyTopTags 每日统计里最多返回几个标签（柱顶标注 + tooltip 明细都用它）
// 用户要求最多 3 个：不足 3 个就全给，超过就取时长最多的 3 个
const maxDailyTopTags = 3

// getUserID 从 JWT 认证中间件注入的 context 中提取当前登录用户 ID
// 如果取不到（理论上不会，因为路由已加 AuthMiddleware），返回 0 并报错
func getUserID(r *http.Request) uint {
	id, ok := middleware.GetUserID(r.Context())
	if !ok {
		return 0 // 不应该发生，路由层已拦截未认证请求
	}
	return id
}

// formatDuration 将秒数格式化为 "X小时Y分钟" 的可读字符串
func formatDuration(seconds int64) string {
	hours := seconds / 3600
	minutes := (seconds % 3600) / 60
	if hours > 0 && minutes > 0 {
		return fmt.Sprintf("%d小时%d分钟", hours, minutes)
	}
	if hours > 0 {
		return fmt.Sprintf("%d小时", hours)
	}
	if minutes > 0 {
		return fmt.Sprintf("%d分钟", minutes)
	}
	return fmt.Sprintf("%d秒", seconds)
}

// ============================================================
// POST /api/focus/session - 创建专注记录
// ============================================================

// CreateFocusSession 创建一条新的专注记录
// Request Body (JSON)：
//
//	{ "duration": 1500, "tag": "Go语言开发", "tag_color": "#FF6B6B" }
//
// 成功响应：
//
//	{"code":0,"message":"success","data":{...}}
func CreateFocusSession(w http.ResponseWriter, r *http.Request) {
	var req model.CreateFocusSessionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "请求数据格式错误"))
		return
	}

	// 校验专注时长
	if req.Duration < 60 {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "专注时长最少1分钟"))
		return
	}
	if req.Duration > 14400 {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "专注时长最多4小时"))
		return
	}
	// 设置默认标签
	if req.Tag == "" {
		req.Tag = "未分类"
	} else {
		req.Tag = stripHTMLTags(req.Tag)
	}

	if req.TagColor == "" {
		req.TagColor = "#6C5CE7"
	}

	now := time.Now()
	session := model.StudySession{
		UserID:    getUserID(r),
		Duration:  req.Duration,
		Date:      now.Format("2006-01-02"),
		StartedAt: now,
		Tag:       req.Tag,
		TagColor:  req.TagColor,
	}

	database := db.FromRequest(r)
	if err := database.Create(&session).Error; err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "创建专注记录失败"))
		return
	}

	sendJSON(w, http.StatusCreated, model.SuccessResponse(session))
}

// ============================================================
// GET /api/focus/today - 获取今日专注统计
// ============================================================

// GetTodayFocus 获取今日的专注时间统计
// 返回今日总时长、专注次数、按标签分组的统计
func GetTodayFocus(w http.ResponseWriter, r *http.Request) {
	database := db.FromRequest(r)
	today := time.Now().Format("2006-01-02")

	// 查询今日所有专注记录
	var sessions []model.StudySession
	if err := database.Where("user_id = ? AND date = ?", getUserID(r), today).Find(&sessions).Error; err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "查询今日专注数据失败"))
		return
	}

	// 计算总秒数和次数
	var totalSeconds int64
	tagMap := make(map[string]*model.TagSummary) // tag名 → 汇总

	for _, s := range sessions {
		totalSeconds += int64(s.Duration)

		if ts, ok := tagMap[s.Tag]; ok {
			ts.Seconds += int64(s.Duration)
		} else {
			tagMap[s.Tag] = &model.TagSummary{
				Tag:   s.Tag,
				Color: s.TagColor,
			}
			tagMap[s.Tag].Seconds += int64(s.Duration)
		}
	}

	// 计算百分比，组装 byTag 列表
	var byTag []model.TagSummary
	for _, ts := range tagMap {
		if totalSeconds > 0 {
			ts.Percentage = float64(ts.Seconds) / float64(totalSeconds) * 100
		}
		byTag = append(byTag, *ts)
	}

	response := model.TodayFocusResponse{
		TotalSeconds:   totalSeconds,
		TotalFormatted: formatDuration(totalSeconds),
		SessionCount:   int64(len(sessions)),
		ByTag:          byTag,
	}

	sendJSON(w, http.StatusOK, model.SuccessResponse(response))
}

// ============================================================
// GET /api/focus/summary - 获取历史总览
// ============================================================

// GetFocusSummary 获取历史专注时间总览
// Query 参数：
//   - days: 查询最近多少天的统计（默认30天）
//   - start: 开始日期（YYYY-MM-DD），与end配合使用
//   - end: 结束日期（YYYY-MM-DD），与start配合使用
//
// 注意：如果提供了start和end，则days参数被忽略
func GetFocusSummary(w http.ResponseWriter, r *http.Request) {
	database := db.FromRequest(r)

	// 解析日期范围参数
	startDate := r.URL.Query().Get("start")
	endDate := r.URL.Query().Get("end")
	useDateRange := startDate != "" && endDate != ""

	// 历史总计（如果是日期范围，则只统计该范围内的总计）
	var totalSeconds int64
	var totalSessions int64

	if useDateRange {
		// 验证日期格式
		if _, err := time.Parse("2006-01-02", startDate); err != nil {
			sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "开始日期格式错误，请使用YYYY-MM-DD格式"))
			return
		}
		if _, err := time.Parse("2006-01-02", endDate); err != nil {
			sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "结束日期格式错误，请使用YYYY-MM-DD格式"))
			return
		}

		// 查询指定日期范围内的总计
		database.Model(&model.StudySession{}).
			Where("user_id = ? AND date >= ? AND date <= ?", getUserID(r), startDate, endDate).
			Select("COALESCE(SUM(duration), 0)").Scan(&totalSeconds)
		database.Model(&model.StudySession{}).
			Where("user_id = ? AND date >= ? AND date <= ?", getUserID(r), startDate, endDate).
			Count(&totalSessions)
	} else {
		// 查询历史全部总计
		database.Model(&model.StudySession{}).Where("user_id = ?", getUserID(r)).
			Select("COALESCE(SUM(duration), 0)").Scan(&totalSeconds)
		database.Model(&model.StudySession{}).Where("user_id = ?", getUserID(r)).
			Count(&totalSessions)
	}

	// 每日统计
	var dailyStats []model.DailyStatItem
	var rows *sql.Rows
	var err error

	// 不带 start/end 时用"最近 N 天"；提前取出，让每日统计和下面"每日主导标签"用同一个口径
	days := parseIntQueryParam(r, "days", 30)

	if useDateRange {
		// 使用指定日期范围查询
		rows, err = database.Model(&model.StudySession{}).
			Select("date, SUM(duration) as total_seconds, COUNT(*) as session_count").
			Where("user_id = ? AND date >= ? AND date <= ?", getUserID(r), startDate, endDate).
			Group("date").
			Order("date ASC"). // 日期范围查询时按升序排列，便于前端展示时间线
			Rows()
	} else {
		// 使用days参数查询最近N天
		rows, err = database.Model(&model.StudySession{}).
			Select("date, SUM(duration) as total_seconds, COUNT(*) as session_count").
			Where("user_id = ? AND date >= DATE_SUB(CURDATE(), INTERVAL ? DAY)", getUserID(r), days).
			Group("date").
			Order("date DESC").
			Rows()
	}

	if err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "查询历史统计失败"))
		return
	}
	defer rows.Close()

	for rows.Next() {
		var item model.DailyStatItem
		var secs int64
		var count int64
		if err := rows.Scan(&item.Date, &secs, &count); err != nil {
			continue
		}
		item.TotalSeconds = secs
		item.TotalFormatted = formatDuration(secs)
		item.SessionCount = count
		dailyStats = append(dailyStats, item)
	}
	// 先关结果集再发下一条查询（defer 兜底，这里提前关是为了不占着连接）
	rows.Close()

	// ---- 每日标签明细（当天时长最多的前 3 个）----
	// 柱状图柱顶原本标的是"每日任务完成度评价"（低/中低/中/中高/高），
	// 用户反馈用两个字概括整天不舒服，改成标"这天主要在学什么"：
	//   柱顶固定显示时长最多的 1 个标签；悬停详情里列出最多 3 个（不足 3 个有多少给多少）。
	// 做法：一条按 (日期, 标签) 分组的聚合查询，再在内存里按天排序截断，
	// 不用窗口函数，免得依赖 MySQL 8.0。
	type dailyTagRow struct {
		Date     string
		Tag      string
		TagColor string
		Seconds  int64
	}
	// 统计口径必须和上面的每日统计完全一致，否则会出现"柱子有高度但没标标签"
	tagQuery := database.Model(&model.StudySession{}).
		Select("date, tag, SUM(duration) AS seconds, MAX(tag_color) AS tag_color").
		Where("user_id = ?", getUserID(r))
	if useDateRange {
		tagQuery = tagQuery.Where("date >= ? AND date <= ?", startDate, endDate)
	} else {
		tagQuery = tagQuery.Where("date >= DATE_SUB(CURDATE(), INTERVAL ? DAY)", days)
	}
	tagsByDate := make(map[string][]model.TagSummary)
	// ORDER BY 里的 seconds 是上面的聚合别名：同一天内按秒数从多到少
	tagCursor, tagErr := tagQuery.Group("date, tag").Order("date ASC, seconds DESC").Rows()
	if tagErr != nil {
		// 标签明细只是柱顶装饰，查失败不影响主统计：记日志后照常返回每日时长
		log.Printf("[GetFocusSummary] 查询每日标签明细失败: %v", tagErr)
	} else {
		for tagCursor.Next() {
			var tr dailyTagRow
			if err := tagCursor.Scan(&tr.Date, &tr.Tag, &tr.Seconds, &tr.TagColor); err != nil {
				continue
			}
			key := normalizeDate(tr.Date)
			tagsByDate[key] = append(tagsByDate[key], model.TagSummary{
				Tag:     tr.Tag,
				Seconds: tr.Seconds,
				Color:   tr.TagColor,
			})
		}
		tagCursor.Close()
	}
	// 每天只留时长最多的 3 个（SQL 已按秒数降序，这里再兜一次底并截断）
	for key, list := range tagsByDate {
		sort.SliceStable(list, func(a, b int) bool { return list[a].Seconds > list[b].Seconds })
		if len(list) > maxDailyTopTags {
			list = list[:maxDailyTopTags]
		}
		tagsByDate[key] = list
	}
	for i := range dailyStats {
		dailyStats[i].TopTags = tagsByDate[normalizeDate(dailyStats[i].Date)]
	}

	response := model.FocusSummaryResponse{
		TotalSeconds:   totalSeconds,
		TotalFormatted: formatDuration(totalSeconds),
		TotalSessions:  totalSessions,
		DailyStats:     dailyStats,
	}

	sendJSON(w, http.StatusOK, model.SuccessResponse(response))
}

// ============================================================
// GET /api/focus/history - 获取某日详细记录
// ============================================================

// GetFocusHistory 获取指定日期的专注记录详情
// Query 参数：
//   - date: 日期（YYYY-MM-DD），默认今天
func GetFocusHistory(w http.ResponseWriter, r *http.Request) {
	date := r.URL.Query().Get("date")
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}

	database := db.FromRequest(r)
	var sessions []model.StudySession
	if err := database.Where("user_id = ? AND date = ?", getUserID(r), date).
		Order("started_at ASC").Find(&sessions).Error; err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "查询专注记录失败"))
		return
	}

	// 转换为详情格式
	var details []model.StudySessionDetail
	for _, s := range sessions {
		details = append(details, model.StudySessionDetail{
			ID:        s.ID,
			Duration:  s.Duration,
			Tag:       s.Tag,
			TagColor:  s.TagColor,
			StartedAt: s.StartedAt.Format("15:04:05"),
		})
	}

	response := model.FocusHistoryResponse{
		Date:     date,
		Sessions: details,
	}

	sendJSON(w, http.StatusOK, model.SuccessResponse(response))
}

// ============================================================
// POST /api/focus/tags - 创建标签
// ============================================================

// CreateTag 创建一个自定义专注标签
// Request Body (JSON)：
//
//	{ "name": "Go语言开发", "color": "#FF6B6B" }
func CreateTag(w http.ResponseWriter, r *http.Request) {
	var req model.CreateTagRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "请求数据格式错误"))
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "标签名不能为空"))
		return
	}
	req.Name = stripHTMLTags(req.Name)
	if len(req.Name) > 50 {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "标签名不能超过50个字符"))
		return
	}

	if req.Color == "" {
		req.Color = "#6C5CE7"
	}

	tag := model.StudyTag{
		UserID: getUserID(r),
		Name:   req.Name,
		Color:  req.Color,
	}

	database := db.FromRequest(r)
	if err := database.Create(&tag).Error; err != nil {
		// 检查是否是唯一约束冲突（同名标签已存在）
		if strings.Contains(err.Error(), "Duplicate") || strings.Contains(err.Error(), "unique") {
			sendJSON(w, http.StatusConflict, model.ErrorResponse(409, "标签名已存在"))
			return
		}
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "创建标签失败"))
		return
	}

	sendJSON(w, http.StatusCreated, model.SuccessResponse(tag))
}

// ============================================================
// GET /api/focus/tags - 获取标签列表
// ============================================================

// GetTags 获取当前用户的所有自定义标签
func GetTags(w http.ResponseWriter, r *http.Request) {
	database := db.FromRequest(r)
	var tags []model.StudyTag
	if err := database.Where("user_id = ?", getUserID(r)).Order("created_at ASC").Find(&tags).Error; err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "查询标签失败"))
		return
	}

	// 转换为响应结构，显式带上小写 id 字段
	// （StudyTag 内嵌 gorm.Model，其 ID 默认序列化为大写 "ID"，前端无法用 t.id 读取）
	items := make([]model.StudyTagItem, 0, len(tags))
	for _, t := range tags {
		items = append(items, model.StudyTagItem{
			ID:    t.ID,
			Name:  t.Name,
			Color: t.Color,
		})
	}

	sendJSON(w, http.StatusOK, model.SuccessResponse(items))
}

// ============================================================
// DELETE /api/focus/tags/:id - 删除标签
// ============================================================

// DeleteTag 删除指定ID的标签
// 只有该标签的创建者才能删除
func DeleteTag(w http.ResponseWriter, r *http.Request) {
	// 从URL中提取标签ID
	// URL格式: /api/focus/tags/123
	path := strings.TrimPrefix(r.URL.Path, "/api/focus/tags/")
	parts := strings.Split(path, "/")
	if len(parts) < 1 || parts[0] == "" {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "标签ID不能为空"))
		return
	}

	tagID := parts[0]
	userID := getUserID(r)
	database := db.FromRequest(r)

	// 查询标签是否存在且属于当前用户
	var tag model.StudyTag
	if err := database.Where("id = ? AND user_id = ?", tagID, userID).First(&tag).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			sendJSON(w, http.StatusNotFound, model.ErrorResponse(404, "标签不存在或无权限删除"))
			return
		}
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "查询标签失败"))
		return
	}

	// 删除标签（硬删除：彻底移除记录，释放 user_id+name 唯一索引，
	// 这样用户删除后可以重新创建同名标签，不会被软删除残留记录挡住）
	if err := database.Unscoped().Delete(&tag).Error; err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "删除标签失败"))
		return
	}

	sendJSON(w, http.StatusOK, model.SuccessResponse(map[string]string{
		"message": "标签删除成功",
		"id":      tagID,
	}))
}

// ============================================================
// GET /api/focus/average - 获取用户平均每日专注时间
// ============================================================

// GetAverageFocus 获取用户的平均每日专注时间（分钟）
// 用于前端绘制平均线参考
func GetAverageFocus(w http.ResponseWriter, r *http.Request) {
	database := db.FromRequest(r)
	userID := getUserID(r)

	// 查询用户所有专注记录的总秒数和总天数
	var totalSeconds int64
	var totalDays int64

	database.Model(&model.StudySession{}).
		Where("user_id = ?", userID).
		Select("COALESCE(SUM(duration), 0)").
		Scan(&totalSeconds)

	// 查询有多少天有专注记录（去重统计）
	database.Model(&model.StudySession{}).
		Where("user_id = ?", userID).
		Distinct("date").
		Count(&totalDays)

	// 计算平均值（分钟）
	var avgMinutes float64
	if totalDays > 0 {
		avgMinutes = float64(totalSeconds) / float64(totalDays) / 60.0
	} else {
		avgMinutes = 0
	}

	// 格式化显示
	var avgFormatted string
	if avgMinutes >= 60 {
		hours := int(avgMinutes / 60)
		mins := int(avgMinutes) % 60
		if mins > 0 {
			avgFormatted = fmt.Sprintf("%d小时%d分钟", hours, mins)
		} else {
			avgFormatted = fmt.Sprintf("%d小时", hours)
		}
	} else {
		avgFormatted = fmt.Sprintf("%d分钟", int(avgMinutes))
	}

	response := map[string]interface{}{
		"avg_minutes":   int(avgMinutes),
		"avg_formatted": avgFormatted,
		"total_days":    totalDays,
		"total_seconds": totalSeconds,
	}

	sendJSON(w, http.StatusOK, model.SuccessResponse(response))
}

// ============================================================
// GET /api/focus/earliest - 获取最早专注记录日期
// ============================================================

// GetEarliestFocusDate 获取当前用户最早的一条专注记录日期
// 用于前端确定可以查看的历史时间范围上限
func GetEarliestFocusDate(w http.ResponseWriter, r *http.Request) {
	database := db.FromRequest(r)
	userID := getUserID(r)

	// 查询最早的专注记录日期
	var earliestDate string
	err := database.Model(&model.StudySession{}).
		Where("user_id = ?", userID).
		Select("MIN(date)").
		Row().
		Scan(&earliestDate)

	if err != nil {
		// 没有记录时返回空字符串，前端会处理为不限制
		sendJSON(w, http.StatusOK, model.SuccessResponse(map[string]string{
			"earliest_date": "",
		}))
		return
	}

	sendJSON(w, http.StatusOK, model.SuccessResponse(map[string]string{
		"earliest_date": earliestDate,
	}))
}

// ============================================================
// 专注碎片相关 API（碎片存储功能新增）
// ============================================================

// SaveFragment 保存专注碎片
// POST /api/focus/fragment
// 将中断的专注时间存入碎片银行
func SaveFragment(w http.ResponseWriter, r *http.Request) {
	var req model.SaveFragmentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "请求数据格式错误"))
		return
	}

	// 校验碎片时长（最少3分钟，最多4小时）
	if req.Duration < 180 {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "碎片时长最少3分钟"))
		return
	}
	if req.Duration > 14400 {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "碎片时长最多4小时"))
		return
	}

	// 设置默认标签
	if req.Tag == "" {
		req.Tag = "未分类"
	} else {
		req.Tag = stripHTMLTags(req.Tag)
	}
	if req.TagColor == "" {
		req.TagColor = "#6C5CE7"
	}

	now := time.Now()
	fragment := model.FocusFragment{
		UserID:   getUserID(r),
		Duration: req.Duration,
		Date:     now.Format("2006-01-02"),
		Tag:      req.Tag,
		TagColor: req.TagColor,
	}

	database := db.FromRequest(r)
	if err := database.Create(&fragment).Error; err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "保存碎片失败"))
		return
	}

	sendJSON(w, http.StatusCreated, model.SuccessResponse(fragment))
}

// GetFragments 获取当日所有碎片
// GET /api/focus/fragments
func GetFragments(w http.ResponseWriter, r *http.Request) {
	database := db.FromRequest(r)
	userID := getUserID(r)
	today := time.Now().Format("2006-01-02")

	var fragments []model.FocusFragment
	if err := database.Where("user_id = ? AND date = ?", userID, today).
		Order("created_at DESC").
		Find(&fragments).Error; err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "查询碎片失败"))
		return
	}

	// 转换为响应格式
	var items []model.FragmentItem
	var totalSeconds int64
	for _, f := range fragments {
		items = append(items, model.FragmentItem{
			ID:       f.ID,
			Duration: f.Duration,
			Minutes:  f.Duration / 60,
			Tag:      f.Tag,
			TagColor: f.TagColor,
			CreatedAt: f.CreatedAt,
		})
		totalSeconds += int64(f.Duration)
	}

	// 原额提现：可提现分钟数 = 总分钟数，无折扣、无数量惩罚
	response := model.FragmentListResponse{
		Fragments:    items,
		TotalSeconds: totalSeconds,
		TotalMinutes: int(totalSeconds / 60),
		CashoutMins:  int(totalSeconds / 60),
	}

	sendJSON(w, http.StatusOK, model.SuccessResponse(response))
}

// CashoutFragments 提现当日所有碎片
// POST /api/focus/fragments/cashout
// 将碎片按原额提现成专注记录：每条碎片生成一条专注记录（保留各自标签），
// 存多少提多少，无折扣、无数量惩罚
func CashoutFragments(w http.ResponseWriter, r *http.Request) {
	userID := getUserID(r)
	today := time.Now().Format("2006-01-02")

	// 【并发安全·面试重点】查碎片必须在事务内加锁，不能在事务外先查。
	//
	// 旧写法：事务外查碎片 → 开事务 → 插专注记录 → DELETE 碎片 → 提交
	// 问题：两个请求同时点"兑现"，都查到同一批碎片，都插一遍专注记录；
	//       第二个请求的 DELETE 删 0 行但不报错，事务照常提交 → 专注时间双倍计算。
	// 事务只保证"要么全做要么全不做"，不保证"两个事务不撞车"。
	//
	// 新写法：FOR UPDATE 把"查"也锁进事务。第二个请求会在 SELECT 处阻塞，
	// 等第一个事务提交后重新读，此时碎片已被软删除，查出 0 行，正常返回"没有可提现的碎片"。
	var fragments []model.FocusFragment
	var totalSeconds int64
	err := db.FromRequest(r).Transaction(func(tx *gorm.DB) error {
		// SELECT ... FOR UPDATE（当前读）：锁住该用户今天的碎片行
		// 行锁加在 idx_user_date 索引上；如果 WHERE 条件没有索引，InnoDB 会锁全表
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("user_id = ? AND date = ?", userID, today).
			Find(&fragments).Error; err != nil {
			return err
		}
		if len(fragments) == 0 {
			return errNoFragments
		}

		// 原额提现：每条碎片生成一条专注记录，保留碎片的标签与颜色，
		// StartedAt 沿用碎片存入时间（体现真实专注发生时刻）
		sessions := make([]model.StudySession, 0, len(fragments))
		ids := make([]uint, 0, len(fragments))
		for _, f := range fragments {
			totalSeconds += int64(f.Duration)
			ids = append(ids, f.ID)
			sessions = append(sessions, model.StudySession{
				UserID:    userID,
				Duration:  f.Duration,
				Date:      today,
				StartedAt: f.CreatedAt,
				Tag:       f.Tag,
				TagColor:  f.TagColor,
			})
		}

		// 一条 INSERT 批量插入
		if err := tx.Create(&sessions).Error; err != nil {
			return err
		}
		// 按主键删「刚锁住的那几行」，不再按 user_id+date 条件删——
		// 条件删在并发下可能删到别的事务刚存进来的新碎片
		return tx.Delete(&model.FocusFragment{}, ids).Error
	})
	// Transaction 回调：返回 nil 自动 Commit，返回 error / panic 自动 Rollback，
	// 比手动 Begin/Rollback 少一个"漏写 Rollback 泄漏连接"的坑

	switch {
	case errors.Is(err, errNoFragments):
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "没有可提现的碎片"))
		return
	case err != nil:
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "兑现碎片失败"))
		return
	}

	// 每条碎片生成一条专注记录，所以 SessionCount == 碎片数
	response := model.CashoutFragmentsResponse{
		TotalMinutes: totalSeconds / 60,
		SessionCount: len(fragments),
		ClearedCount: len(fragments),
	}

	sendJSON(w, http.StatusOK, model.SuccessResponse(response))
}

// ClearExpiredFragments 清理过期的碎片（可被定时任务调用）
// 删除非今日的碎片记录
func ClearExpiredFragments() {
	// 定时任务没有请求上下文，这里用 GetDB()；handler 内一律用 db.FromRequest(r)
	database := db.GetDB()
	today := time.Now().Format("2006-01-02")

	result := database.Where("date != ?", today).Delete(&model.FocusFragment{})
	if result.Error != nil {
		log.Printf("清理过期碎片失败: %v", result.Error)
		return
	}

	if result.RowsAffected > 0 {
		log.Printf("已清理 %d 条过期碎片", result.RowsAffected)
	}
}

// DeleteFragment 删除单个碎片
// DELETE /api/focus/fragments/:id
func DeleteFragment(w http.ResponseWriter, r *http.Request) {
	// 从URL中提取碎片ID
	// URL格式: /api/focus/fragments/123
	path := strings.TrimPrefix(r.URL.Path, "/api/focus/fragments/")
	parts := strings.Split(path, "/")
	if len(parts) < 1 || parts[0] == "" {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "碎片ID不能为空"))
		return
	}

	fragmentID := parts[0]
	userID := getUserID(r)
	today := time.Now().Format("2006-01-02")

	database := db.FromRequest(r)

	// 查询碎片是否存在且属于当前用户且是今日碎片
	var fragment model.FocusFragment
	if err := database.Where("id = ? AND user_id = ? AND date = ?", fragmentID, userID, today).First(&fragment).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			sendJSON(w, http.StatusNotFound, model.ErrorResponse(404, "碎片不存在、无权限或已过期"))
			return
		}
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "查询碎片失败"))
		return
	}

	// 删除碎片
	if err := database.Delete(&fragment).Error; err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "删除碎片失败"))
		return
	}

	sendJSON(w, http.StatusOK, model.SuccessResponse(map[string]string{
		"message": "碎片删除成功",
		"id":      fragmentID,
	}))
}
