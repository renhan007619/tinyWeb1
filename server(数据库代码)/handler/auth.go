// Package handler 用户认证相关接口
// =============================================
// 作用：
//   处理用户注册和登录的 HTTP 请求
//   - POST /api/auth/register : 用户注册
//   - POST /api/auth/login    : 用户登录（Day2 实现）
//   - GET  /api/auth/me       : 获取当前用户信息（Day2 实现）
//
// 安全设计：
//   - 密码使用 bcrypt 加密存储，永远不存明文
//   - 用户名唯一索引，防止重复注册
//   - 密码长度最少6位，用户名最少3位
//   - 注册时默认角色为 user（普通用户）
//   - 管理员账号需要手动在数据库中修改 role 字段
//   - refresh token 进 Redis 白名单，登出可立即作废（见 cache/token_store.go）
// =============================================

package handler

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"gorm.io/gorm"

	"tinyweb1/cache"
	"tinyweb1/db"
	"tinyweb1/middleware"
	"tinyweb1/model"
	"tinyweb1/session"
	"tinyweb1/utils"
)

// Register 用户注册接口
// POST /api/auth/register
//
// 请求体：
//
//	{
//	  "username": "zhangsan",
//	  "password": "123456"
//	}
//
// 成功响应：
//
//	{
//	  "code": 0,
//	  "message": "success",
//	  "data": {
//	    "id": 1,
//	    "username": "zhangsan",
//	    "role": "user"
//	  }
//	}
//
// 错误响应：
//
//	{"code": 400, "message": "用户名不能为空"}
//	{"code": 400, "message": "用户名至少3个字符"}
//	{"code": 400, "message": "密码至少6位"}
//	{"code": 409, "message": "用户名已存在"}
func Register(w http.ResponseWriter, r *http.Request) {
	// 1. 解析请求体
	var req model.RegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "请求参数格式错误"))
		return
	}

	// 2. 参数校验
	req.Username = strings.TrimSpace(req.Username)
	req.Password = strings.TrimSpace(req.Password)

	if req.Username == "" {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "用户名不能为空"))
		return
	}
	if len(req.Username) < 3 {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "用户名至少3个字符"))
		return
	}
	if len(req.Password) < 6 {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "密码至少6位"))
		return
	}

	// 3. 检查用户名是否已存在
	// 【面试点】这里的"先查再插"在并发下不是原子的：两个请求同时查到"可用"，
	// 然后都去 INSERT。真正兜底的是 users.username 的唯一索引（model.go），
	// 下面 Create 的错误分支会把重复键翻译成 409。
	// 先查是为了给用户友好的提示，唯一索引才是正确性保证。
	database := db.FromRequest(r)
	var existingUser model.User
	result := database.Where("username = ?", req.Username).First(&existingUser)
	if result.Error == nil {
		// 找到了同名用户 → 用户名已被占用
		sendJSON(w, http.StatusConflict, model.ErrorResponse(409, "用户名已存在"))
		return
	}
	if result.Error != gorm.ErrRecordNotFound {
		// 不是"找不到记录"的错误，而是数据库查询出错
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "服务器内部错误"))
		return
	}

	// 4. 对密码进行 bcrypt 加密
	hashedPassword, err := utils.HashPassword(req.Password)
	if err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "密码加密失败"))
		return
	}

	// 5. 创建用户记录
	user := model.User{
		Username:     req.Username,
		PasswordHash: hashedPassword,
		Role:         "user", // 默认普通用户
	}
	if err := database.Create(&user).Error; err != nil {
		// db.go 里开了 gorm.Config{TranslateError: true}，
		// 驱动的 1062 Duplicate entry 会被翻译成 gorm.ErrDuplicatedKey
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			sendJSON(w, http.StatusConflict, model.ErrorResponse(409, "用户名已存在"))
			return
		}
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "创建用户失败"))
		return
	}

	// 6. 返回用户信息（不含密码）
	sendJSON(w, http.StatusCreated, model.SuccessResponse(model.UserInfo{
		ID:       user.ID,
		Username: user.Username,
		Role:     user.Role,
	}))
}

// Login 用户登录接口
// POST /api/auth/login
//
// 请求体：
//
//	{
//	  "username": "zhangsan",
//	  "password": "123456"
//	}
//
// 成功响应：
//
//	{
//	  "code": 0,
//	  "message": "success",
//	  "data": {
//	    "token": "eyJhbGciOiJIUzI1NiIs...",
//	    "user": {
//	      "id": 1,
//	      "username": "zhangsan",
//	      "role": "user"
//	    }
//	  }
//	}
//
// 错误响应：
//
//	{"code": 400, "message": "用户名或密码不能为空"}
//	{"code": 401, "message": "用户名或密码错误"}
func Login(w http.ResponseWriter, r *http.Request) {
	// 1. 解析请求体
	var req model.LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "请求参数格式错误"))
		return
	}

	// 2. 参数校验
	req.Username = strings.TrimSpace(req.Username)
	req.Password = strings.TrimSpace(req.Password)

	if req.Username == "" || req.Password == "" {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "用户名或密码不能为空"))
		return
	}

	// 3. 查询用户
	database := db.FromRequest(r)
	var user model.User
	result := database.Where("username = ?", req.Username).First(&user)
	if result.Error != nil {
		// 用户不存在（或数据库查询出错，但为了安全统一提示）
		sendJSON(w, http.StatusUnauthorized, model.ErrorResponse(401, "用户名或密码错误"))
		return
	}

	// 4. 验证密码
	if !utils.CheckPassword(req.Password, user.PasswordHash) {
		sendJSON(w, http.StatusUnauthorized, model.ErrorResponse(401, "用户名或密码错误"))
		return
	}

	// 5. 生成双Token（Access Token + Refresh Token）
	tokenPair, err := utils.GenerateTokenPair(user.ID, user.Username, user.Role)
	if err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "token生成失败"))
		return
	}

	// 5.5 把 refresh token 登记进 Redis 白名单（7 天后自动过期）
	// Redis 不可用时只记日志、不阻断登录：登录本身靠 JWT 就能成立，
	// 白名单只影响"能不能撤销"，不能因为 Redis 挂了让所有人都登不进来
	if err := cache.StoreRefreshToken(tokenPair.RefreshToken, user.ID); err != nil {
		log.Printf("⚠️  refresh token 写入白名单失败（登录继续）: %v", err)
	}

	// 6. 返回双Token和用户信息
	sendJSON(w, http.StatusOK, model.SuccessResponse(model.LoginResponse{
		AccessToken:  tokenPair.AccessToken,
		RefreshToken: tokenPair.RefreshToken,
		ExpiresIn:    tokenPair.ExpiresIn,
		User: model.UserInfo{
			ID:       user.ID,
			Username: user.Username,
			Role:     user.Role,
		},
	}))

	// 7. 创建 Session（记录登录状态，使用Access Token）
	// 注：这是早期遗留的内存 session，AuthMiddleware 只验 JWT 不读它，鉴权实际不走这里
	session.Create(user.ID, user.Username, user.Role, tokenPair.AccessToken)
}

// GetCurrentUser 获取当前用户信息
// GET /api/auth/me
//
// 请求头：
//
//	Authorization: Bearer <access_token>
//
// 成功响应：
//
//	{
//	  "code": 0,
//	  "message": "success",
//	  "data": {
//	    "id": 1,
//	    "username": "zhangsan",
//	    "role": "user"
//	  }
//	}
func GetCurrentUser(w http.ResponseWriter, r *http.Request) {
	// 从 context 中获取中间件注入的用户信息
	userID, ok := middleware.GetUserID(r.Context())
	if !ok {
		sendJSON(w, http.StatusUnauthorized, model.ErrorResponse(401, "未登录"))
		return
	}

	username, _ := middleware.GetUsername(r.Context())
	role, _ := middleware.GetRole(r.Context())

	// 返回当前用户信息
	sendJSON(w, http.StatusOK, model.SuccessResponse(model.UserInfo{
		ID:       userID,
		Username: username,
		Role:     role,
	}))
}

// RefreshToken 刷新Token接口
// POST /api/auth/refresh
//
// 请求体：
//
//	{
//	  "refresh_token": "eyJhbGciOiJIUzI1NiIs..."
//	}
//
// 成功响应：
//
//	{
//	  "code": 0,
//	  "message": "success",
//	  "data": {
//	    "access_token": "eyJhbGciOiJIUzI1NiIs...",
//	    "refresh_token": "eyJhbGciOiJIUzI1NiIs...",
//	    "expires_in": 7200
//	  }
//	}
//
// 错误响应：
//
//	{"code": 400, "message": "请求参数格式错误"}
//	{"code": 401, "message": "refresh token已过期，请重新登录"}
//	{"code": 401, "message":"无效的refresh token"}
//	{"code": 401, "message":"refresh token已失效，请重新登录"}   ← 白名单里查不到（已登出 / 已轮换）
func RefreshToken(w http.ResponseWriter, r *http.Request) {
	// 1. 解析请求体
	var req model.RefreshTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "请求参数格式错误"))
		return
	}

	// 2. 验证 Refresh Token 的签名和过期时间（纯 JWT 校验，不碰 Redis）
	claims, err := utils.ValidateRefreshToken(req.RefreshToken)
	if err != nil {
		// 区分不同错误类型
		if err.Error() == "token has invalid claims: token is expired" {
			sendJSON(w, http.StatusUnauthorized, model.ErrorResponse(401, "refresh token已过期，请重新登录"))
			return
		}
		sendJSON(w, http.StatusUnauthorized, model.ErrorResponse(401, "无效的refresh token"))
		return
	}

	// 2.5 白名单校验【面试重点】
	// 上一步只能证明"没过期、没被篡改"，证明不了"用户有没有登出"。
	// 登录时写进 Redis 的那个 key 如果已经被 DEL 掉，这里就查不到。
	exists, err := cache.RefreshTokenExists(req.RefreshToken)
	if err != nil {
		// Redis 不可用 → fail-open：退化为纯 JWT 校验，放行并打日志
		// 取舍：个人项目优先可用性；支付/后台类系统应该 fail-closed 直接拒绝
		log.Printf("⚠️  Redis 不可用，refresh token 跳过白名单校验: %v", err)
	} else if !exists {
		sendJSON(w, http.StatusUnauthorized, model.ErrorResponse(401, "refresh token已失效，请重新登录"))
		return
	}

	// 3. 生成新的双Token
	tokenPair, err := utils.GenerateTokenPair(claims.UserID, claims.Username, claims.Role)
	if err != nil {
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "token生成失败"))
		return
	}

	// 3.5 轮换【面试重点】：旧 refresh token 作废，新的入白名单
	// 不轮换的话，一个 refresh token 在 7 天内可以无限次换新 access token，
	// 一旦泄露等于账号被长期持有。轮换后旧 token 即使被截获也只是一串废纸。
	// Redis 不可用时两步都会失败，只记日志——登录态已经退化成纯 JWT，轮换也没意义
	if err := cache.RevokeRefreshToken(req.RefreshToken); err != nil && !errors.Is(err, cache.ErrRedisUnavailable) {
		log.Printf("⚠️  旧 refresh token 撤销失败: %v", err)
	}
	if err := cache.StoreRefreshToken(tokenPair.RefreshToken, claims.UserID); err != nil && !errors.Is(err, cache.ErrRedisUnavailable) {
		log.Printf("⚠️  新 refresh token 写入白名单失败: %v", err)
	}

	// 4. 返回新的双Token
	sendJSON(w, http.StatusOK, model.SuccessResponse(model.TokenPairResponse{
		AccessToken:  tokenPair.AccessToken,
		RefreshToken: tokenPair.RefreshToken,
		ExpiresIn:    tokenPair.ExpiresIn,
	}))
}

// Logout 登出接口
// POST /api/auth/logout
//
// 请求体：
//
//	{"refresh_token": "eyJhbGciOiJIUzI1NiIs..."}
//
// 作用：把这个 refresh token 从 Redis 白名单删掉，之后它再也不能换新 access token。
// access token 不处理：有效期只有 2 小时，让它自然过期——这也是 access token 要设短的原因。
//
// 和刷新接口不同，登出这里 Redis 不可用时 fail-closed（返回 503）：
// 用户明确要求"让这个 token 作废"，做不到就应该告诉他，而不是假装成功。
func Logout(w http.ResponseWriter, r *http.Request) {
	var req model.RefreshTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RefreshToken == "" {
		sendJSON(w, http.StatusBadRequest, model.ErrorResponse(400, "请求参数格式错误"))
		return
	}

	if err := cache.RevokeRefreshToken(req.RefreshToken); err != nil {
		if errors.Is(err, cache.ErrRedisUnavailable) {
			sendJSON(w, http.StatusServiceUnavailable, model.ErrorResponse(503, "登出服务暂不可用，请稍后重试"))
			return
		}
		sendJSON(w, http.StatusInternalServerError, model.ErrorResponse(500, "登出失败"))
		return
	}

	sendJSON(w, http.StatusOK, model.SuccessResponse(nil))
}
