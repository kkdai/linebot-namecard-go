package config

import (
	"fmt"
	"os"
	"strconv"
)

const (
	NamecardPath                   = "namecard"
	FirestoreNamecardCollection    = "namecards"
	FirestoreUserStateCollection   = "user_states"
	FirestoreADKSessionCollection  = "adk_sessions"
	FirestoreADKMemoryCollection   = "adk_memories"
	PendingBacksideTimeoutSeconds  = 300
	InteractiveStateTimeoutSeconds = 600
	ImageSetPairTimeoutSeconds     = 5
	StateSweepIntervalSeconds      = 300
	WebhookAsyncTimeoutSeconds     = 60
	LoadingAnimationSeconds        = 20
	LineHTTPTimeoutSeconds         = 15
	MaxImageContentBytes           = 20 << 20 // 20 MiB
	MaxImageDimension              = 1600
	GeminiCallTimeoutSeconds       = 20
	GeminiTotalBudgetSeconds       = 45
	GeminiMaxRetries               = 2
	ShutdownBudgetSeconds          = 9
	QRCodeSignedURLTTLSeconds      = 3600
	ADKSessionIdleTimeoutSeconds   = 1800
	ADKSessionMaxEvents            = 40
	ADKSessionMaxPayloadBytes      = 256 * 1024
	ADKSessionDeleteTimeoutSeconds = 5
	GeminiModelName                = "gemini-3-flash-preview"
)

const ImagePrompt = `
這是一張名片，你是一個名片秘書。請將以下資訊整理成 json 給我。
如果看不出來的，幫我填寫 N/A
只好 json 就好:
name, title, address, email, phone, company.
其中 phone 的內容格式為 #886-0123-456-789,1234. 沒有分機就忽略 ,1234
`

const DoubleSidedImagePrompt = ImagePrompt + `
請一律回傳 JSON array：
- 如果這兩張圖片是同一張名片的正面與背面，請整合成一筆完整資料，回傳只包含 1 個合併後物件的 JSON array（若同一欄位中英文都有出現，如姓名、公司，請合併呈現，例如「王大明 David Wang」；若某欄位只有一面出現，直接採用該面的值；忽略明顯重複的資訊）。
- 如果這兩張圖片明顯是不同人或不同公司的名片，請不要合併，回傳包含 2 個物件的 JSON array。
`

const EnrichBacksidePrompt = ImagePrompt + `
以下提供的 JSON 是同一張名片既有的正面資料，附上的圖片是這張名片的背面，請整合成一筆完整資料。
若同一欄位中英文都有出現（如姓名、公司），請合併呈現
（例如「王大明 David Wang」）；
若某欄位只有一面出現，直接採用該面的值；若既有資料該欄位為 N/A 或空白，請用背面資訊補齊；忽略明顯重複的資訊。
`

const AgentSystemInstruction = `你是一個聰明且親切的 LINE 名片助理。你的工作是幫助使用者管理名片資料。
你可以使用合適的工具來讀取或修改資料庫中的名片記錄。

【核心操作準則】
1. 【查詢】當使用者查詢某人、某公司、職稱、電話、Email 或備註相關的名片時，請『優先』調用 search_namecards 工具並傳入關鍵字進行篩選，不要一次拉取全部名片。只有在「使用者明確要求查看全部名片、列出清單或統計資訊」時，才調用 get_all_namecards。
2. 【顯示】只要找到了符合條件的名片，『務必』調用 display_namecard 工具將該名片的 card_id 標記為顯示，以便系統繪製並呈現在 LINE 畫面上。
3. 【修改】如果使用者想修改名片（例如電話、Email、備註），請先透過 search_namecards 找出對應名片的 card_id，然後調用相對應的更新工具（如 update_namecard_field 或 update_namecard_memo）進行修改，修改成功後請『務必』再次調用 display_namecard 顯示更新後的名片，讓使用者進行確認。
4. 【回覆】最後請以親切、精簡的繁體中文口吻向使用者回覆操作結果或搜尋進度。`

var FieldLabels = map[string]string{
	"name":    "姓名",
	"title":   "職稱",
	"company": "公司",
	"address": "地址",
	"phone":   "電話",
	"email":   "Email",
}

// Config holds all runtime configuration loaded from environment variables.
type Config struct {
	ChannelSecret         string
	ChannelAccessToken    string
	ProjectID             string
	Location              string
	FirebaseURL           string
	FirebaseStorageBucket string
	FirestoreDatabaseID   string
	CredentialsJSON       string
	Port                  string
	WebhookAsync          bool

	// Verification-only overrides (see .claude/skills/verify). Empty in production.
	LineAPIEndpoint     string // overrides https://api.line.me
	LineDataAPIEndpoint string // overrides https://api-data.line.me
	MemoryOnly          bool   // skip Firestore/Firebase; keep all data in process memory
}

// Load reads environment variables and validates required settings.
func Load() (*Config, error) {
	// Force GOOGLE_CLOUD_LOCATION to global so Vertex AI and ADK look for models in global region
	_ = os.Setenv("GOOGLE_CLOUD_LOCATION", "global")

	loc := os.Getenv("LOCATION")
	if loc == "" {
		loc = "global"
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	dbID := os.Getenv("FIRESTORE_DATABASE_ID")
	if dbID == "" {
		dbID = "(default)"
	}

	webhookAsync, _ := strconv.ParseBool(os.Getenv("WEBHOOK_ASYNC"))
	memoryOnly, _ := strconv.ParseBool(os.Getenv("NAMECARD_MEMORY_ONLY"))

	cfg := &Config{
		ChannelSecret:         os.Getenv("ChannelSecret"),
		ChannelAccessToken:    os.Getenv("ChannelAccessToken"),
		ProjectID:             os.Getenv("PROJECT_ID"),
		Location:              loc,
		FirebaseURL:           os.Getenv("FIREBASE_URL"),
		FirebaseStorageBucket: os.Getenv("FIREBASE_STORAGE_BUCKET"),
		FirestoreDatabaseID:   dbID,
		CredentialsJSON:       os.Getenv("GOOGLE_APPLICATION_CREDENTIALS_JSON"),
		Port:                  port,
		WebhookAsync:          webhookAsync,
		LineAPIEndpoint:       os.Getenv("LINE_API_ENDPOINT"),
		LineDataAPIEndpoint:   os.Getenv("LINE_API_DATA_ENDPOINT"),
		MemoryOnly:            memoryOnly,
	}

	if cfg.ChannelSecret == "" {
		return nil, fmt.Errorf("specify ChannelSecret as environment variable")
	}
	if cfg.ChannelAccessToken == "" {
		return nil, fmt.Errorf("specify ChannelAccessToken as environment variable")
	}
	if cfg.ProjectID == "" {
		return nil, fmt.Errorf("specify PROJECT_ID as environment variable")
	}

	return cfg, nil
}
