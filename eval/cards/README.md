# OCR 回歸測試資料集 (`eval/cards`)

本目錄存放用於衡量名片 OCR 辨識品質（prompt / schema 改動前後準確率）的測試案例。

> **隱私與資料規範（重要）**
>
> - **嚴禁**將真實他人的名片照片或個人資料提交至本目錄或 Git 儲存庫。
> - 僅能放入 **完全合成的假資料名片**、**去識別化處理後的名片**，或 **本人自己的名片**。
> - 範例目錄 [`sample_synthetic/`](./sample_synthetic/) 內為完全虛構的合成名片資料。

---

## 資料夾格式

每個測試案例為 `eval/cards/` 底下的一個獨立子目錄，例如：

```text
eval/cards/
├── README.md
└── sample_synthetic/
    ├── front.png        # 單面名片圖片（支援 .png / .jpg / .jpeg）
    └── expected.json    # 預期 OCR 結構化結果
```

若測試雙面名片，可在同一個子目錄放入兩張圖片，並命名為 `front.*` 與 `back.*`：

```text
eval/cards/
└── my_double_sided_card/
    ├── front.jpg
    ├── back.jpg
    └── expected.json
```

### `expected.json` 格式

包含與 `NamecardSchema` 對應的 6 個欄位（缺少或看不出的欄位請填 `"N/A"`）：

```json
{
  "name": "Alex Chen",
  "title": "Senior Software Engineer",
  "company": "Example Tech Inc.",
  "phone": "#886-02-2345-6789,123",
  "email": "alex.chen@example.com",
  "address": "10F, No. 100, Example Rd., Xinyi Dist., Taipei"
}
```

比對前會對各欄位進行正規化（全形轉半形、大小寫與空白統一、`N/A` 變體統一、電話去除符號並統一國碼/分機格式）。

---

## 本機執行方式

OCR 回歸測試會呼叫真實的 Vertex AI Gemini API，需要有效的 GCP Project ID 與 Application Default Credentials (ADC)：

```bash
# 1. 登入 ADC（若尚未登入）
gcloud auth application-default login

# 2. 執行評估工具
PROJECT_ID="YOUR_GCP_PROJECT_ID" go run ./cmd/ocr-eval -dir eval/cards
```

支援的常用參數：

- `-dir`：測試資料目錄（預設 `eval/cards`）
- `-project`：GCP Project ID（預設讀取 `PROJECT_ID` 或 `GOOGLE_CLOUD_PROJECT`）
- `-location`：Vertex AI 區域（預設讀取 `LOCATION`，否則為 `global`）
- `-model`：Gemini 模型名稱（預設與 `internal/config.GeminiModelName` 相同）
- `-min-score`：選填，最低整體準確率門檻（0–100）；低於門檻會以非 0 狀態碼結束

若未設定 `PROJECT_ID` 或缺少憑證，`cmd/ocr-eval` 會直接回傳清楚的錯誤訊息並結束。

---

## 在 GitHub Actions 手動執行（選用）

預設 CI（push / PR）**不會**執行 OCR 回歸測試，也不需要任何 GCP Secret。

`.github/workflows/ci.yml` 已預留手動觸發的 `ocr-eval` job（透過 `workflow_dispatch` 並勾選 `run_ocr_eval`），但刻意未預先設定憑證。若要在 GitHub Actions 上啟用，建議使用 Workload Identity Federation：

1. 在 GCP 建立 Workload Identity Pool / Provider 與具備 Vertex AI User (`roles/aiplatform.user`) 權限的 Service Account。
2. 在 GitHub repository Secrets/Variables 設定 `GCP_WORKLOAD_IDENTITY_PROVIDER`、`GCP_SERVICE_ACCOUNT` 與 `GCP_PROJECT_ID`。
3. 在 `.github/workflows/ci.yml` 的 `ocr-eval` job 加入 `google-github-actions/auth@v2` 步驟，並將 `PROJECT_ID: ${{ vars.GCP_PROJECT_ID }}` 傳給 `go run ./cmd/ocr-eval -dir eval/cards`。
