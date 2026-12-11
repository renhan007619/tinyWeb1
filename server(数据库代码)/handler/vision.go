// Package handler 图片视觉识别（基于 DeepSeek V4.1 Flash 多模态能力）
// =============================================
// 作用：
//   图片上传入库后，在后台调用 V4.1 Flash 的多模态能力，自动补全三个字段：
//     1. description → gallery_images.description  图片描述
//     2. tags        → gallery_images.tags         逗号分隔的标签
//     3. ocr_text    → gallery_images.ocr_text     图片中的文字（原有字段，此前从未写入）
//
// 设计要点：
//   - 异步执行：上传接口先返回成功，识别在后台 goroutine 完成，不拖慢上传响应
//   - 并发限流：批量上传时最多同时进行 visionMaxConcurrent 个识别请求
//   - 一次调用产出三个字段：比调三次 API 既省 token 又省时间
//   - 未配置 API Key 时整体跳过：本地开发没有 key 也能正常上传
//   - 人工优先：用户上传时手填的 description / tags 不会被覆盖
//
// 环境变量：
//   DEEPSEEK_API_KEY   必填，未配置则关闭识别功能
//   DEEPSEEK_BASE_URL  可选，默认 https://api.deepseek.com
//
// 参考文档：https://api-docs.deepseek.com/zh-cn/guides/vision/
// =============================================

package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"tinyweb1/config"
	"tinyweb1/db"
	"tinyweb1/model"
)

const (
	// visionModel 模型名。V4.1 Flash 原生支持多模态，统一用 deepseek-flash 调用
	visionModel = "deepseek-flash"

	// visionMaxConcurrent 同时进行的识别请求上限
	// 批量上传 20 张图时，不会瞬间向 API 打出 20 个并发请求
	visionMaxConcurrent = 3

	// visionTimeout 单张图片识别的超时时间
	// 异步任务没有请求上下文约束，必须自己设上限，否则卡住的 goroutine 会一直占用信号量
	visionTimeout = 90 * time.Second

	// visionMaxFileSize 参与识别的单图大小上限
	// API 对 base64 方式传图的限制是 32 MiB，超过则跳过识别（不影响图片本身的上传）
	visionMaxFileSize = 32 << 20

	// 数据库字段容量：description varchar(500)、tags varchar(255)
	// 这里留出余量，避免 utf8mb4 下超长导致写入失败
	visionMaxDescRunes = 480
	visionMaxTagsRunes = 240
)

// visionSemaphore 并发信号量，限制同时进行的识别请求数量
var visionSemaphore = make(chan struct{}, visionMaxConcurrent)

// flexString 兼容模型把 tags 返回成两种形式的情况
// 模型可能返回 "风景,海滩"（字符串），也可能返回 ["风景","海滩"]（数组）
// 用自定义反序列化统一成逗号分隔的字符串，避免因输出格式波动导致整次识别失败
type flexString string

// UnmarshalJSON 实现 json.Unmarshaler 接口
func (f *flexString) UnmarshalJSON(data []byte) error {
	// 形式一：普通字符串
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = flexString(strings.TrimSpace(s))
		return nil
	}

	// 形式二：字符串数组，拼接成逗号分隔
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		*f = flexString(strings.Join(arr, ","))
		return nil
	}

	return fmt.Errorf("tags 字段格式无法识别: %s", truncateRunes(string(data), 80))
}

// visionResult 模型返回的识别结果
type visionResult struct {
	Description string     `json:"description"` // 图片描述
	Tags        flexString `json:"tags"`        // 标签，逗号分隔
	OCRText     string     `json:"ocr_text"`    // 图片中的文字
}

// ScheduleImageAnalysis 异步调度一张已上传图片的识别任务
// 由 processUpload 在图片入库成功后调用，函数立即返回，不阻塞上传响应
//
// 以下任一条件满足时直接跳过识别（只跳过识别，不影响图片上传）：
//   - 未配置 DEEPSEEK_API_KEY
//   - 用户上传时已经把 description 和 tags 都填了
//   - 图片文件超过 visionMaxFileSize
//   - 图片文件读不到（例如入库后立刻被删除）
//
// 参数：
//
//	imageID   - 图片在 gallery_images 表中的主键，用于回写识别结果
//	absPath   - 图片在磁盘上的绝对路径
//	mimeType  - 图片 MIME 类型（由 http.DetectContentType 探测得到）
//	userDesc  - 用户上传时填写的描述（可能为空）
//	userTags  - 用户上传时填写的标签（可能为空）
func ScheduleImageAnalysis(imageID uint, absPath, mimeType, userDesc, userTags string) {
	// 未配置 Key：静默跳过，本地开发无需 key 也能正常使用图库
	if config.GetDeepSeekAPIKey() == "" {
		return
	}

	// 用户已完整手填描述和标签，尊重人工输入，不调用模型
	if strings.TrimSpace(userDesc) != "" && strings.TrimSpace(userTags) != "" {
		return
	}

	// 检查文件是否存在及大小是否超限
	info, err := os.Stat(absPath)
	if err != nil {
		return
	}
	if info.Size() > visionMaxFileSize {
		fmt.Printf("   ⚠️  图片 #%d 超过 32MiB，跳过自动识别\n", imageID)
		return
	}

	go func() {
		// 关键：这里必须用 context.Background()，不能用 HTTP 请求的 context
		// 请求处理结束后 r.Context() 会被取消，用它会导致后台识别被中途掐断
		ctx, cancel := context.WithTimeout(context.Background(), visionTimeout)
		defer cancel()

		// 获取信号量；若等不到（超时）就直接放弃，避免任务无限堆积
		select {
		case visionSemaphore <- struct{}{}:
			defer func() { <-visionSemaphore }()
		case <-ctx.Done():
			return
		}

		result, err := analyzeImage(ctx, absPath, mimeType)
		if err != nil {
			fmt.Printf("   ⚠️  图片 #%d 自动识别失败: %v\n", imageID, err)
			return
		}

		// 只补写「用户没填」的字段，避免覆盖人工输入
		updates := map[string]interface{}{}
		if strings.TrimSpace(userDesc) == "" && strings.TrimSpace(result.Description) != "" {
			updates["description"] = truncateRunes(result.Description, visionMaxDescRunes)
		}
		if strings.TrimSpace(userTags) == "" && strings.TrimSpace(string(result.Tags)) != "" {
			updates["tags"] = truncateRunes(string(result.Tags), visionMaxTagsRunes)
		}
		if strings.TrimSpace(result.OCRText) != "" {
			updates["ocr_text"] = result.OCRText
		}
		if len(updates) == 0 {
			return
		}

		// 附加条件 is_deleted = false：识别期间若图片已被删除，则不再回写
		if err := db.GetDB().Model(&model.GalleryImage{}).
			Where("id = ? AND is_deleted = ?", imageID, false).
			Updates(updates).Error; err != nil {
			fmt.Printf("   ⚠️  图片 #%d 识别结果写库失败: %v\n", imageID, err)
			return
		}

		fmt.Printf("   🖼️  图片 #%d 自动识别完成\n", imageID)
	}()
}

// analyzeImage 调用 V4.1 Flash 识别一张本地图片
// 一次调用同时产出描述、标签、图片内文字三个结果
func analyzeImage(ctx context.Context, absPath, mimeType string) (*visionResult, error) {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("读取图片失败: %w", err)
	}

	// 用 base64 内联传图：不依赖图片有公网可访问地址，本地文件最省事
	dataURL := "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(raw)

	// response_format 为 json_object 时，提示词中必须出现 json 字样（下方已包含）
	prompt := "请分析这张图片，并以 json 格式返回三个字段：\n" +
		"1. description：一句话客观描述图片内容，不超过 100 字，使用中文；\n" +
		"2. tags：3 到 6 个中文标签，用英文逗号分隔，不要带空格；\n" +
		"3. ocr_text：原样提取图片中出现的所有文字；若没有文字，返回空字符串。\n" +
		"只返回 json，不要添加任何解释或 markdown 代码块。"

	reqBody := map[string]interface{}{
		"model":           visionModel,
		"response_format": map[string]string{"type": "json_object"},
		"messages": []interface{}{
			map[string]interface{}{
				// 注意：图片只能放在 user 消息里
				// 放进 system 或 assistant 消息会直接返回 400
				"role": "user",
				"content": []interface{}{
					map[string]string{"type": "text", "text": prompt},
					map[string]interface{}{
						"type": "image_url",
						"image_url": map[string]string{
							"url": dataURL,
							// detail 取值：low（缩到 512×512，省 token）/ original（保留原图）
							// 需要辨认图中细小文字时用 original，否则可改 low 降低成本
							"detail": "original",
						},
					},
				},
			},
		},
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("构造请求体失败: %w", err)
	}

	url := strings.TrimSuffix(config.GetDeepSeekBaseURL(), "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+config.GetDeepSeekAPIKey())

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 API 失败: %w", err)
	}
	defer resp.Body.Close()

	// 限制读取大小，防止异常响应占用内存
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("API 返回 HTTP %d: %s", resp.StatusCode, truncateRunes(string(body), 300))
	}

	// 解析 OpenAI 兼容的响应结构
	var apiResp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &apiResp); err != nil {
		return nil, fmt.Errorf("解析响应失败: %w", err)
	}
	if len(apiResp.Choices) == 0 {
		return nil, fmt.Errorf("响应中没有 choices 字段")
	}

	// 模型返回的 content 本身是一段 JSON 文本，再解析一次
	// 先剥离可能存在的 markdown 代码块包裹，再解析
	var result visionResult
	if err := json.Unmarshal([]byte(extractJSON(apiResp.Choices[0].Message.Content)), &result); err != nil {
		return nil, fmt.Errorf("解析识别结果失败: %w", err)
	}

	return &result, nil
}

// extractJSON 从模型返回内容中提取 JSON 主体
// json_object 模式通常直接返回纯 JSON，但个别情况下会被 markdown 代码块包裹，
// 形如 ```json ... ```，这里做一次防御性剥离，避免解析失败
func extractJSON(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}

	// 去掉起始的 ``` 或 ```json 这一整行
	if i := strings.Index(s, "\n"); i >= 0 {
		s = s[i+1:]
	} else {
		s = strings.TrimPrefix(s, "```")
	}

	// 去掉结尾的 ```
	s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	return strings.TrimSpace(s)
}

// truncateRunes 按「字符」而非「字节」截断字符串
// 直接按字节截断会把中文切成半个字符，写入 MySQL 时报编码错误
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
