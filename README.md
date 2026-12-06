# LINE Bot Namecard Assistant (Golang + Google ADK + Firestore)

[![CI](https://github.com/kkdai/linebot-namecard-go/actions/workflows/ci.yml/badge.svg)](https://github.com/kkdai/linebot-namecard-go/actions/workflows/ci.yml)

這是一個基於 **Golang**、**Google Agent Development Kit (`google.golang.org/adk`)**、**Gemini Vision (`gemini-3-flash-preview`)** 與 **Cloud Firestore** 打造的 LINE 智慧名片管理機器人，完整移植並升級自 [`kkdai/linebot-namecard-python`](https://github.com/kkdai/linebot-namecard-python)。

詳細遷移評估與架構規劃請參閱 **[ROADMAP.md](./ROADMAP.md)**。

---

## 核心功能與架構升級

1. **名片雙面／單面 OCR 結構化辨識 (`internal/gemini`)**：
   - 採用 `google.golang.org/genai` (`BackendVertexAI`) 搭配強制 JSON Schema (`NamecardSchema`)，支援單張名片辨識與正反雙面名片自動合併（中英文姓名、公司名稱智慧合併）。
2. **Google ADK Go 智慧代理與 Function Tools (`internal/agent`)**：
   - 使用 `google.golang.org/adk/agent/llmagent` 與 6 個強型別 `functiontool`：
     - `search_namecards`：伺服器端關鍵字搜尋名片（預設回傳 10 筆、上限 50 筆）
     - `get_all_namecards`：讀取使用者名片列表（最多回傳 50 筆與總筆數）
     - `get_namecard_by_id`：讀取單張名片詳情
     - `display_namecard`：標記名片顯示（$\le 4$ 張顯示 Giga Bubble 卡片、$> 4$ 張自動轉為消歧義清單）
     - `update_namecard_field` / `update_namecard_memo`：搭配二次確認沙盒 Flex Message 保護資料安全
   - 內建本地關鍵字備援搜尋（Fallback Search），當雲端 AI 異常時確保服務不中斷。
3. **共通記憶體 + Cloud Firestore 持久化 (`internal/memory`)**：
   - 實作 `FirestoreSessionService`（符合 `adk/session.Service`）與 `FirestoreMemoryService`（符合 `adk/memory.Service`），讓多輪對話記憶與使用者互動狀態（`UserStateStore`）同時常駐於共通記憶體並同步至 Cloud Firestore (`adk_sessions`、`adk_memories`、`user_states`)。
4. **豐富 LINE 互動體驗 (`internal/flex`, `internal/qrcode`)**：
   - 支援一鍵 `tel:` 撥號、Email 點擊寄信／長按複製、LINE 原生好友分享（自動 UTF-8 編碼與 1000 字元截斷）以及 vCard 3.0 QR Code 匯入通訊錄。

---

## 快速開始與測試

### 本地驗證（與 CI 相同步驟）

```bash
# 格式檢查、編譯、靜態分析與單元測試（含 race detector）
test -z "$(gofmt -l .)"
go build ./...
go vet ./...
go test -race -count=1 ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...

# 本地端到端煙霧測試（sync 與 async 模式，使用假憑證，不需 Docker 與雲端 Secret）
MODE=go DOCKER_BUILD=0 ./scripts/local_test.sh
MODE=go DOCKER_BUILD=0 WEBHOOK_ASYNC=true ./scripts/local_test.sh
```

### OCR 辨識品質回歸測試

需要有效的 GCP Project ID 與 Application Default Credentials (ADC)，詳細資料集格式與 GitHub Actions 手動接法請參閱 [`eval/cards/README.md`](./eval/cards/README.md)：

```bash
gcloud auth application-default login
PROJECT_ID="YOUR_GCP_PROJECT_ID" go run ./cmd/ocr-eval -dir eval/cards
```

### 本地啟動伺服器

```bash
export ChannelSecret="YOUR_CHANNEL_SECRET"
export ChannelAccessToken="YOUR_CHANNEL_ACCESS_TOKEN"
export PROJECT_ID="YOUR_GCP_PROJECT_ID"
export LOCATION="global"
export FIREBASE_URL="https://YOUR_PROJECT_ID-default-rtdb.firebaseio.com/"
export FIREBASE_STORAGE_BUCKET="YOUR_PROJECT_ID.firebasestorage.app"

go run ./cmd/server
```

---

## 部署至 Google Cloud Run 與自動切換 LINE Webhook

本專案提供一鍵遷移腳本 [`scripts/deploy_and_switch_webhook.sh`](./scripts/deploy_and_switch_webhook.sh)，會自動完成以下 5 個步驟：
1. 透過 `gcloud run services describe YOUR_OLD_CLOUD_RUN_SERVICE` 撈取原本 Python 服務上的所有環境變數（含 `ChannelSecret`、`ChannelAccessToken`、`FIREBASE_URL`、`FIREBASE_STORAGE_BUCKET`、`GOOGLE_APPLICATION_CREDENTIALS_JSON`）。
2. 使用相同環境變數將本專案部署為新的 Cloud Run 服務（透過環境變數指定 `PROJECT_ID`、`REGION`、`OLD_SERVICE`、`NEW_SERVICE`）。
3. 驗證新服務的 `GET /` Health Check。
4. 呼叫 LINE Messaging API (`PUT https://api.line.me/v2/bot/channel/webhook/endpoint`) 將 Webhook URL 無縫切換至新的 Go Cloud Run 服務。
5. 呼叫 LINE Messaging API (`POST https://api.line.me/v2/bot/channel/webhook/test`) 驗證 Webhook 連線。

```bash
# 一鍵複製環境變數、部署 Go 新機器並切換 LINE Webhook
export PROJECT_ID="YOUR_GCP_PROJECT_ID"
export REGION="YOUR_GCP_REGION"
export OLD_SERVICE="YOUR_OLD_CLOUD_RUN_SERVICE"
export NEW_SERVICE="YOUR_NEW_CLOUD_RUN_SERVICE"
./scripts/deploy_and_switch_webhook.sh

# 若需一鍵切回舊版 Python 機器 (Rollback)
./scripts/deploy_and_switch_webhook.sh --rollback
```

### 手動部署指令

```bash
gcloud run deploy YOUR_NEW_CLOUD_RUN_SERVICE \
  --source . \
  --project YOUR_GCP_PROJECT_ID \
  --region YOUR_GCP_REGION \
  --allow-unauthenticated \
  --set-env-vars "ChannelSecret=YOUR_CHANNEL_SECRET,ChannelAccessToken=YOUR_CHANNEL_ACCESS_TOKEN,PROJECT_ID=YOUR_GCP_PROJECT_ID,LOCATION=global,FIREBASE_URL=YOUR_FIREBASE_URL,FIREBASE_STORAGE_BUCKET=YOUR_STORAGE_BUCKET"
```

### QR Code V4 Signed URL 所需 IAM 權限

聯絡人 QR Code 上傳至 Cloud Storage 時不再開放公開 ACL（相容 Uniform Bucket-Level Access），改為產生 1 小時有效的 **V4 Signed URL**。在 Cloud Run 上使用預設 Service Account（ADC）簽章時，需確保執行 Service Account 具備 `iam.serviceAccounts.signBlob` 權限（即 `roles/iam.serviceAccountTokenCreator`）：

```bash
gcloud iam service-accounts add-iam-policy-binding YOUR_RUN_SERVICE_ACCOUNT \
  --member="serviceAccount:YOUR_RUN_SERVICE_ACCOUNT" \
  --role="roles/iam.serviceAccountTokenCreator" \
  --project=YOUR_GCP_PROJECT_ID
```

若缺少此權限，伺服器會在 log 記錄簽章失敗細節，並回覆使用者無法產生 QR Code 的友善提示，不會降級為公開檔案。

### QR Code 暫存檔自動清理（GCS Lifecycle 規則）

每次產生 QR Code 都會寫入帶隨機 UUID 的物件路徑（`qrcodes/{userID}/{cardID}-{uuid}.png`），建議在 Cloud Storage Bucket 設定 Lifecycle 規則，自動刪除超過 1 天的 `qrcodes/` 暫存檔以避免物件無限累積：

```json
{
  "rule": [
    {
      "action": { "type": "Delete" },
      "condition": {
        "age": 1,
        "matchesPrefix": ["qrcodes/"]
      }
    }
  ]
}
```

將上述內容存為 `lifecycle.json` 後套用至 Bucket：

```bash
gcloud storage buckets update gs://YOUR_STORAGE_BUCKET --lifecycle-file=lifecycle.json
```
