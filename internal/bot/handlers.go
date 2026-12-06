package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/line/line-bot-sdk-go/v8/linebot/messaging_api"

	"github.com/kkdai/linebot-namecard-go/internal/agent"
	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/flex"
	"github.com/kkdai/linebot-namecard-go/internal/gemini"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/qrcode"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

// ReplyMessage represents a unified outbound message (Text, Image, or Flex) for LINE Messaging API and unit testing.
type ReplyMessage struct {
	Type       string                    `json:"type"` // "text", "image", "flex"
	Text       string                    `json:"text,omitempty"`
	ImageURL   string                    `json:"imageUrl,omitempty"`
	Flex       *flex.FlexPayload         `json:"flex,omitempty"`
	QuickReply *messaging_api.QuickReply `json:"quickReply,omitempty"`
}

// LineMessenger abstracts LINE Messaging API calls for production and unit tests.
type LineMessenger interface {
	ReplyMessages(ctx context.Context, replyToken string, msgs []ReplyMessage) error
	GetMessageContent(ctx context.Context, messageID string) ([]byte, error)
	ShowLoadingAnimation(ctx context.Context, chatID string, loadingSeconds int) error
}

// ErrImageTooLarge is returned when downloaded LINE image content exceeds MaxImageContentBytes.
var ErrImageTooLarge = errors.New("image content exceeds maximum allowed size")

// SDKLineMessenger implements LineMessenger using the official LINE Bot SDK v8.
type SDKLineMessenger struct {
	MessagingApi  *messaging_api.MessagingApiAPI
	BlobApi       *messaging_api.MessagingApiBlobAPI
	MaxImageBytes int64
}

// NewSDKLineMessenger initializes the official LINE Messaging API and Blob API clients
// with a bounded HTTP client timeout.
func NewSDKLineMessenger(channelAccessToken string) (*SDKLineMessenger, error) {
	httpClient := &http.Client{
		Timeout: time.Duration(config.LineHTTPTimeoutSeconds) * time.Second,
	}
	msgAPI, err := messaging_api.NewMessagingApiAPI(
		channelAccessToken,
		messaging_api.WithHTTPClient(httpClient),
	)
	if err != nil {
		return nil, err
	}
	blobAPI, err := messaging_api.NewMessagingApiBlobAPI(
		channelAccessToken,
		messaging_api.WithBlobHTTPClient(httpClient),
	)
	if err != nil {
		return nil, err
	}
	return &SDKLineMessenger{
		MessagingApi:  msgAPI,
		BlobApi:       blobAPI,
		MaxImageBytes: config.MaxImageContentBytes,
	}, nil
}

// messagingClient returns a shallow copy of MessagingApi with ctx attached so concurrent
// requests do not race on the SDK struct's internal ctx field.
func (m *SDKLineMessenger) messagingClient(ctx context.Context) *messaging_api.MessagingApiAPI {
	api := *m.MessagingApi
	if ctx != nil {
		api.WithContext(ctx)
	}
	return &api
}

// blobClient returns a shallow copy of BlobApi with ctx attached so concurrent
// requests do not race on the SDK struct's internal ctx field.
func (m *SDKLineMessenger) blobClient(ctx context.Context) *messaging_api.MessagingApiBlobAPI {
	api := *m.BlobApi
	if ctx != nil {
		api.WithContext(ctx)
	}
	return &api
}

func readLimitedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = config.MaxImageContentBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w (limit %d bytes)", ErrImageTooLarge, maxBytes)
	}
	return data, nil
}

func (m *SDKLineMessenger) ReplyMessages(ctx context.Context, replyToken string, msgs []ReplyMessage) error {
	var sdkMsgs []messaging_api.MessageInterface
	for _, rm := range msgs {
		switch rm.Type {
		case "text":
			sdkMsgs = append(sdkMsgs, &messaging_api.TextMessage{
				Text:       rm.Text,
				QuickReply: rm.QuickReply,
			})
		case "image":
			sdkMsgs = append(sdkMsgs, &messaging_api.ImageMessage{
				OriginalContentUrl: rm.ImageURL,
				PreviewImageUrl:    rm.ImageURL,
				QuickReply:         rm.QuickReply,
			})
		case "flex":
			if rm.Flex != nil {
				fm, err := rm.Flex.ToLineFlexMessage(rm.QuickReply)
				if err != nil {
					return err
				}
				sdkMsgs = append(sdkMsgs, fm)
			}
		}
	}
	if len(sdkMsgs) == 0 {
		return nil
	}
	_, err := m.messagingClient(ctx).ReplyMessage(&messaging_api.ReplyMessageRequest{
		ReplyToken: replyToken,
		Messages:   sdkMsgs,
	})
	return err
}

func (m *SDKLineMessenger) GetMessageContent(ctx context.Context, messageID string) ([]byte, error) {
	resp, err := m.blobClient(ctx).GetMessageContent(messageID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("Warning: failed to close message content response body: %v", closeErr)
		}
	}()
	return readLimitedBody(resp.Body, m.MaxImageBytes)
}

func (m *SDKLineMessenger) ShowLoadingAnimation(ctx context.Context, chatID string, loadingSeconds int) error {
	if chatID == "" {
		return nil
	}
	if loadingSeconds <= 0 {
		loadingSeconds = config.LoadingAnimationSeconds
	}
	_, err := m.messagingClient(ctx).ShowLoadingAnimation(&messaging_api.ShowLoadingAnimationRequest{
		ChatId:         chatID,
		LoadingSeconds: int32(loadingSeconds),
	})
	return err
}

// ImageSet mirrors LINE webhook ImageSet metadata for multi-image messages.
type ImageSet struct {
	ID    string
	Index int
	Total int
}

type imageSetPairResult int

const (
	imageSetPairedByPeer imageSetPairResult = iota
	imageSetPairedHere
	imageSetTimedOut
)

type pendingImageSetEntry struct {
	index   int
	bytes   []byte
	claimed chan struct{}
}

// BotHandler coordinates LINE events, shared UserStateStore, Firestore-backed ADK Runner, Gemini Vision, and Storage.
type BotHandler struct {
	Line                LineMessenger
	Repo                storage.CardRepository
	StateStore          *internalmem.UserStateStore
	Vision              gemini.VisionClient
	QueryAgent          agent.SmartQueryEngine
	NowFunc             func() float64
	ImageSetPairTimeout time.Duration

	imageSetMu      sync.Mutex
	pendingImageSet map[string]*pendingImageSetEntry
}

// NewBotHandler constructs a BotHandler with all dependencies.
func NewBotHandler(
	line LineMessenger,
	repo storage.CardRepository,
	stateStore *internalmem.UserStateStore,
	vision gemini.VisionClient,
	queryAgent agent.SmartQueryEngine,
) *BotHandler {
	return &BotHandler{
		Line:                line,
		Repo:                repo,
		StateStore:          stateStore,
		Vision:              vision,
		QueryAgent:          queryAgent,
		ImageSetPairTimeout: time.Duration(config.ImageSetPairTimeoutSeconds) * time.Second,
		pendingImageSet:     make(map[string]*pendingImageSetEntry),
	}
}

func (h *BotHandler) now() float64 {
	if h.NowFunc != nil {
		return h.NowFunc()
	}
	if h.StateStore != nil {
		return h.StateStore.Now()
	}
	return float64(time.Now().UnixNano()) / 1e9
}

func (h *BotHandler) imageSetPairTimeout() time.Duration {
	if h.ImageSetPairTimeout > 0 {
		return h.ImageSetPairTimeout
	}
	return time.Duration(config.ImageSetPairTimeoutSeconds) * time.Second
}

// SweepExpiredStates cleans up expired user states in shared memory and Firestore.
func (h *BotHandler) SweepExpiredStates(ctx context.Context) {
	h.StateStore.SweepExpiredStates(ctx, h.now())
}

// pairImageSet coordinates pairing of two LINE imageSet images.
// The first arrival registers a pending entry and blocks up to ImageSetPairTimeout.
// If the second arrival comes in time, it claims the first entry under mutex and wakes
// the first goroutine (which returns imageSetPairedByPeer), while the second returns
// imageSetPairedHere with ordered front/back bytes. If the wait times out before being
// claimed, the first goroutine removes its own entry under mutex and returns imageSetTimedOut
// so it falls back to saving as a single card without losing data.
func (h *BotHandler) pairImageSet(ctx context.Context, userID string, imageSet *ImageSet, imgBytes []byte) (frontBytes, backBytes []byte, outcome imageSetPairResult) {
	key := userID + ":" + imageSet.ID

	h.imageSetMu.Lock()
	if h.pendingImageSet == nil {
		h.pendingImageSet = make(map[string]*pendingImageSetEntry)
	}
	if first, exists := h.pendingImageSet[key]; exists {
		delete(h.pendingImageSet, key)
		close(first.claimed)
		h.imageSetMu.Unlock()

		frontBytes, backBytes = first.bytes, imgBytes
		if imageSet.Index > 0 && first.index > 0 && imageSet.Index < first.index {
			frontBytes, backBytes = imgBytes, first.bytes
		}
		return frontBytes, backBytes, imageSetPairedHere
	}

	entry := &pendingImageSetEntry{
		index:   imageSet.Index,
		bytes:   imgBytes,
		claimed: make(chan struct{}),
	}
	h.pendingImageSet[key] = entry
	h.imageSetMu.Unlock()

	timer := time.NewTimer(h.imageSetPairTimeout())
	defer timer.Stop()

	select {
	case <-entry.claimed:
		return nil, nil, imageSetPairedByPeer
	case <-timer.C:
	case <-ctx.Done():
	}

	// Race-free resolution: only one side can remove this entry from pendingImageSet.
	h.imageSetMu.Lock()
	if h.pendingImageSet[key] == entry {
		delete(h.pendingImageSet, key)
		h.imageSetMu.Unlock()
		return nil, nil, imageSetTimedOut
	}
	h.imageSetMu.Unlock()
	return nil, nil, imageSetPairedByPeer
}

// HandlePostbackEvent processes all LINE PostbackEvent actions.
func (h *BotHandler) HandlePostbackEvent(ctx context.Context, replyToken, userID, rawData string) error {
	values, _ := url.ParseQuery(rawData)
	action := values.Get("action")
	cardID := values.Get("card_id")

	switch action {
	case "show_stats":
		stats := h.Repo.GetNamecardStatistics(ctx, userID)
		statsText := fmt.Sprintf("📊 名片統計資訊\n\n📇 總名片數：%d 張\n📅 本月新增：%d 張\n🏢 最常合作公司：%s",
			stats.Total, stats.ThisMonth, stats.TopCompany)
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "text", Text: statsText, QuickReply: flex.GetQuickReplyItems()},
		})

	case "show_list":
		allCards := h.Repo.GetAllCards(ctx, userID)
		listText := fmt.Sprintf("📋 總共有 %d 張名片資料。", len(allCards))
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "text", Text: listText, QuickReply: flex.GetQuickReplyItems()},
		})

	case "show_test":
		sample := models.GenerateSampleNamecard()
		flexMsg := flex.GetNamecardFlexMsg(sample.ToMap(), "test_card_id")
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "flex", Flex: &flexMsg},
		})

	case "show_help":
		helpText := `ℹ️ 名片管理機器人使用說明

📸 上傳名片圖片 → 自動辨識並儲存
🔍 輸入文字 → 智能搜尋相關名片
📊 統計 → 查看名片統計資訊
📋 列表 → 顯示名片總數
🧪 測試 → 查看範例名片

💡 小提示：
• 點擊名片可以編輯、加入備註
• 使用「加入通訊錄」可下載 QR Code
• 📞 撥打：直接叫起手機撥號盤
• ✉️ Email：回傳 Email，可點擊寄信或長按複製
• 📤 分享：把名片摘要分享給朋友`
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "text", Text: helpText, QuickReply: flex.GetQuickReplyItems()},
		})

	case "confirm_update":
		st, ok := h.StateStore.Get(ctx, userID)
		if ok && st.Action == models.ActionPendingUpdate {
			cardName := h.Repo.GetNameFromCard(ctx, userID, st.CardID)
			if cardName == "" {
				cardName = "聯絡人"
			}
			success := false
			switch st.UpdateType {
			case "field":
				success = h.Repo.UpdateNamecardField(ctx, userID, st.CardID, st.Field, st.Value)
			case "memo":
				success = h.Repo.UpdateNamecardMemo(ctx, st.CardID, userID, st.Memo)
			}
			h.StateStore.Delete(ctx, userID)

			if success {
				replyMsgs := []ReplyMessage{
					{
						Type:       "text",
						Text:       fmt.Sprintf("「%s」的資料已成功更新！", cardName),
						QuickReply: flex.GetQuickReplyItems(),
					},
				}
				if updatedCard := h.Repo.GetCardByID(ctx, userID, st.CardID); updatedCard != nil {
					fm := flex.GetNamecardFlexMsg(updatedCard.ToMap(), st.CardID)
					replyMsgs = append(replyMsgs, ReplyMessage{Type: "flex", Flex: &fm})
				}
				return h.Line.ReplyMessages(ctx, replyToken, replyMsgs)
			}
			return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
				{
					Type:       "text",
					Text:       "儲存失敗，請稍後再試。",
					QuickReply: flex.GetQuickReplyItems(),
				},
			})
		}
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       "操作已過期，請重新操作",
				QuickReply: flex.GetQuickReplyItems(),
			},
		})

	case "cancel_update":
		h.StateStore.Delete(ctx, userID)
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       "已取消修改操作。",
				QuickReply: flex.GetQuickReplyItems(),
			},
		})

	case "confirm_remove":
		st, ok := h.StateStore.Get(ctx, userID)
		if !ok || st.Action != models.ActionPendingRemove {
			return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
				{
					Type:       "text",
					Text:       "操作已過期，請重新操作",
					QuickReply: flex.GetQuickReplyItems(),
				},
			})
		}
		h.StateStore.Delete(ctx, userID)
		deleted, failed := h.Repo.RemoveRedundantData(ctx, userID)
		var replyText string
		switch {
		case failed == 0:
			replyText = fmt.Sprintf("已清除 %d 筆重複名片資料。", deleted)
		case deleted > 0:
			replyText = fmt.Sprintf("已清除 %d 筆，另有 %d 筆刪除失敗，請稍後再試。", deleted, failed)
		default:
			replyText = "儲存失敗，請稍後再試。"
		}
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       replyText,
				QuickReply: flex.GetQuickReplyItems(),
			},
		})

	case "cancel_remove":
		if st, ok := h.StateStore.Get(ctx, userID); ok && st.Action == models.ActionPendingRemove {
			h.StateStore.Delete(ctx, userID)
		}
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       "已取消刪除重複名片。",
				QuickReply: flex.GetQuickReplyItems(),
			},
		})

	case "cancel_backside":
		if st, ok := h.StateStore.Get(ctx, userID); ok && st.Action == models.ActionAwaitingBacksideImage {
			h.StateStore.Delete(ctx, userID)
		}
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       "已取消補拍背面。",
				QuickReply: flex.GetQuickReplyItems(),
			},
		})

	case "add_backside":
		if h.Repo.GetCardByID(ctx, userID, cardID) == nil {
			return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
				{
					Type:       "text",
					Text:       "找不到該名片資料。",
					QuickReply: flex.GetQuickReplyItems(),
				},
			})
		}
		h.StateStore.Set(ctx, userID, models.UserState{
			Action:    models.ActionAwaitingBacksideImage,
			CardID:    cardID,
			ExpiresAt: h.now() + config.PendingBacksideTimeoutSeconds,
		})
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       "請傳送背面照片 📸",
				QuickReply: flex.GetCancelBacksideQuickReply(),
			},
		})
	}

	// Actions below require a valid card_id
	cardName := h.Repo.GetNameFromCard(ctx, userID, cardID)
	if cardName == "" {
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "text", Text: "找不到該名片資料。"},
		})
	}

	switch action {
	case "show_card":
		cardData := h.Repo.GetCardByID(ctx, userID, cardID)
		if cardData == nil {
			return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
				{Type: "text", Text: "找不到該名片資料。"},
			})
		}
		fm := flex.GetNamecardFlexMsg(cardData.ToMap(), cardID)
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "flex", Flex: &fm},
		})

	case "add_memo":
		h.StateStore.Set(ctx, userID, models.UserState{
			Action:    models.ActionAddingMemo,
			CardID:    cardID,
			ExpiresAt: h.now() + config.InteractiveStateTimeoutSeconds,
		})
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "text", Text: fmt.Sprintf("請輸入關於「%s」的備忘錄：", cardName)},
		})

	case "edit_card":
		fm := flex.GetEditOptionsFlexMsg(cardID, cardName)
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "flex", Flex: &fm},
		})

	case "edit_field":
		fieldToEdit := values.Get("field")
		fieldLabel, ok := config.FieldLabels[fieldToEdit]
		if !ok {
			return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
				{
					Type:       "text",
					Text:       "不支援編輯此欄位。",
					QuickReply: flex.GetQuickReplyItems(),
				},
			})
		}
		h.StateStore.Set(ctx, userID, models.UserState{
			Action:    models.ActionEditingField,
			CardID:    cardID,
			Field:     fieldToEdit,
			ExpiresAt: h.now() + config.InteractiveStateTimeoutSeconds,
		})
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "text", Text: fmt.Sprintf("請輸入「%s」的新「%s」：", cardName, fieldLabel)},
		})

	case "send_email":
		return h.handleSendEmail(ctx, replyToken, userID, cardID, cardName)

	case "download_contact":
		return h.handleDownloadContact(ctx, replyToken, userID, cardID, cardName)
	}

	return nil
}

func (h *BotHandler) handleSendEmail(ctx context.Context, replyToken, userID, cardID, cardName string) error {
	cardData := h.Repo.GetCardByID(ctx, userID, cardID)
	if cardData == nil || !flex.IsValidEmail(cardData.Email) {
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       fmt.Sprintf("「%s」沒有 Email 資料。", cardName),
				QuickReply: flex.GetQuickReplyItems(),
			},
		})
	}

	email := strings.TrimSpace(cardData.Email)
	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{
			Type: "text",
			Text: fmt.Sprintf("✉️ 「%s」的 Email\n點擊下方地址可直接寄信，長按可複製：", cardName),
		},
		{
			Type:       "text",
			Text:       email,
			QuickReply: flex.GetQuickReplyItems(),
		},
	})
}

func (h *BotHandler) handleDownloadContact(ctx context.Context, replyToken, userID, cardID, cardName string) error {
	cardData := h.Repo.GetCardByID(ctx, userID, cardID)
	if cardData == nil {
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "text", Text: "找不到該名片資料。"},
		})
	}

	_, pngBytes, err := qrcode.GenerateVCardQRCode(cardData.ToMap())
	if err != nil {
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "text", Text: "處理您的請求時發生錯誤，請稍後再試。"},
		})
	}

	imageURL := h.Repo.UploadQRCodeToStorage(ctx, pngBytes, userID, cardID)
	if imageURL == "" {
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "text", Text: "生成 QR Code 時發生錯誤，請稍後再試。"},
		})
	}

	instruction := qrcode.GetQRCodeUsageInstruction(cardName)
	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{Type: "image", ImageURL: imageURL},
		{Type: "text", Text: instruction},
	})
}

// HandleTextEvent processes incoming text messages and state transitions.
func (h *BotHandler) HandleTextEvent(ctx context.Context, replyToken, userID, msg string) error {
	st, hasState := h.StateStore.Get(ctx, userID)
	var userAction models.UserActionType
	if hasState {
		userAction = st.Action
	}

	// Clear awaiting backside state if interrupted by text (saved card remains intact)
	if userAction == models.ActionAwaitingBacksideImage {
		h.StateStore.Delete(ctx, userID)
		userAction = ""
	}

	switch {
	case userAction == models.ActionAddingMemo:
		return h.handleAddMemoState(ctx, replyToken, userID, st, msg)
	case userAction == models.ActionEditingField:
		return h.handleEditFieldState(ctx, replyToken, userID, st, msg)
	case msg == "remove":
		dupCount := storage.CountRedundantCards(h.Repo.GetAllCards(ctx, userID))
		if dupCount == 0 {
			return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
				{
					Type:       "text",
					Text:       "目前沒有重複的名片資料。",
					QuickReply: flex.GetQuickReplyItems(),
				},
			})
		}
		h.StateStore.Set(ctx, userID, models.UserState{
			Action:    models.ActionPendingRemove,
			ExpiresAt: h.now() + config.InteractiveStateTimeoutSeconds,
		})
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       fmt.Sprintf("偵測到 %d 筆重複名片，是否確定要刪除？", dupCount),
				QuickReply: flex.GetConfirmRemoveQuickReply(),
			},
		})
	default:
		return h.HandleSmartQuery(ctx, replyToken, userID, msg)
	}
}

func (h *BotHandler) handleAddMemoState(ctx context.Context, replyToken, userID string, st models.UserState, msg string) error {
	defer h.StateStore.Delete(ctx, userID)
	if h.Repo.UpdateNamecardMemo(ctx, st.CardID, userID, msg) {
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       "備忘錄已成功更新！",
				QuickReply: flex.GetQuickReplyItems(),
			},
		})
	}
	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{
			Type:       "text",
			Text:       "儲存失敗，請稍後再試。",
			QuickReply: flex.GetQuickReplyItems(),
		},
	})
}

func (h *BotHandler) handleEditFieldState(ctx context.Context, replyToken, userID string, st models.UserState, msg string) error {
	defer h.StateStore.Delete(ctx, userID)
	if h.Repo.UpdateNamecardField(ctx, userID, st.CardID, st.Field, msg) {
		if updatedCard := h.Repo.GetCardByID(ctx, userID, st.CardID); updatedCard != nil {
			fm := flex.GetNamecardFlexMsg(updatedCard.ToMap(), st.CardID)
			return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
				{
					Type:       "text",
					Text:       "資料已成功更新！",
					QuickReply: flex.GetQuickReplyItems(),
				},
				{Type: "flex", Flex: &fm},
			})
		}
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       "資料更新成功，但無法立即顯示。",
				QuickReply: flex.GetQuickReplyItems(),
			},
		})
	}
	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{
			Type:       "text",
			Text:       "儲存失敗，請稍後再試。",
			QuickReply: flex.GetQuickReplyItems(),
		},
	})
}

// HandleSmartQuery executes the ADK Agent query, handles secondary update confirmations,
// disambiguates >4 results into a list, and falls back to keyword search on error.
func (h *BotHandler) HandleSmartQuery(ctx context.Context, replyToken, userID, msg string) error {
	if h.QueryAgent == nil {
		return h.runFallbackSearch(ctx, replyToken, userID, msg)
	}

	res, err := h.QueryAgent.RunQuery(ctx, userID, msg)
	if err != nil {
		return h.runFallbackSearch(ctx, replyToken, userID, msg)
	}

	finalText := strings.TrimSpace(res.ReplyText)
	if finalText == "" {
		finalText = "為您完成處理。"
	}

	replyMsgs := []ReplyMessage{
		{
			Type:       "text",
			Text:       finalText,
			QuickReply: flex.GetQuickReplyItems(),
		},
	}

	// 1. Check if the ADK tool queued a pending_update requiring confirmation
	if st, ok := h.StateStore.Get(ctx, userID); ok && st.Action == models.ActionPendingUpdate {
		cardName := h.Repo.GetNameFromCard(ctx, userID, st.CardID)
		if cardName == "" {
			cardName = "聯絡人"
		}
		var msgText string
		if st.UpdateType == "field" {
			fieldLabel, exists := config.FieldLabels[st.Field]
			if !exists {
				fieldLabel = st.Field
			}
			msgText = fmt.Sprintf("請問您是否確定要將「%s」的【%s】修改為：\n\n「%s」？", cardName, fieldLabel, st.Value)
		} else {
			msgText = fmt.Sprintf("請問您是否確定要將「%s」的【備忘錄】修改為：\n\n「%s」？", cardName, st.Memo)
		}
		confirmFlex := flex.GetConfirmUpdateFlexMsg(msgText, "action=confirm_update", "action=cancel_update")
		replyMsgs = append(replyMsgs, ReplyMessage{Type: "flex", Flex: &confirmFlex})
	} else if len(res.FoundCardIDs) > 0 {
		// 2. Otherwise display found cards (<=4 full cards, >4 disambiguation list)
		if len(res.FoundCardIDs) <= 4 {
			for _, cid := range res.FoundCardIDs {
				if cardData := h.Repo.GetCardByID(ctx, userID, cid); cardData != nil {
					fm := flex.GetNamecardFlexMsg(cardData.ToMap(), cid)
					replyMsgs = append(replyMsgs, ReplyMessage{Type: "flex", Flex: &fm})
				}
			}
		} else {
			var cardsList []map[string]string
			for _, cid := range res.FoundCardIDs {
				if cardData := h.Repo.GetCardByID(ctx, userID, cid); cardData != nil {
					m := cardData.ToMap()
					m["card_id"] = cid
					cardsList = append(cardsList, m)
				}
			}
			if len(cardsList) > 0 {
				listFlex := flex.GetNamecardListFlexMsg(cardsList, "🔍 找到多個相符的名片")
				replyMsgs = append(replyMsgs, ReplyMessage{Type: "flex", Flex: &listFlex})
			}
		}
	}

	return h.Line.ReplyMessages(ctx, replyToken, replyMsgs)
}

func (h *BotHandler) runFallbackSearch(ctx context.Context, replyToken, userID, msg string) error {
	matches := agent.FallbackKeywordSearch(ctx, h.Repo, userID, msg)
	if len(matches) > 0 {
		if len(matches) <= 4 {
			replyMsgs := []ReplyMessage{
				{
					Type:       "text",
					Text:       "「智慧搜尋」服務暫時無法取得，已自動啟用「關鍵字備援搜尋」為您找到以下相關名片：",
					QuickReply: flex.GetQuickReplyItems(),
				},
			}
			for _, card := range matches {
				fm := flex.GetNamecardFlexMsg(card.ToMap(), card.CardID)
				replyMsgs = append(replyMsgs, ReplyMessage{Type: "flex", Flex: &fm})
			}
			return h.Line.ReplyMessages(ctx, replyToken, replyMsgs)
		}

		replyMsgs := []ReplyMessage{
			{
				Type:       "text",
				Text:       "「智慧搜尋」服務暫時無法取得，已自動啟用「關鍵字備援搜尋」為您找到以下相關名片清單：",
				QuickReply: flex.GetQuickReplyItems(),
			},
		}
		var cardsList []map[string]string
		for _, card := range matches {
			m := card.ToMap()
			m["card_id"] = card.CardID
			cardsList = append(cardsList, m)
		}
		listFlex := flex.GetNamecardListFlexMsg(cardsList, "🔍 關鍵字備援搜尋結果")
		replyMsgs = append(replyMsgs, ReplyMessage{Type: "flex", Flex: &listFlex})
		return h.Line.ReplyMessages(ctx, replyToken, replyMsgs)
	}

	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{
			Type:       "text",
			Text:       "處理您的查詢時發生錯誤，請稍後再試。",
			QuickReply: flex.GetQuickReplyItems(),
		},
	})
}

// FinalizeAndSaveCard checks for duplicates by email, stores the card, and replies to the user.
func (h *BotHandler) FinalizeAndSaveCard(ctx context.Context, cardObj models.Namecard, replyToken, userID string) error {
	if existingID := h.Repo.CheckIfCardExists(ctx, cardObj, userID); existingID != "" {
		existingCard := h.Repo.GetCardByID(ctx, userID, existingID)
		if existingCard != nil {
			fm := flex.GetNamecardFlexMsg(existingCard.ToMap(), existingID)
			return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
				{
					Type:       "text",
					Text:       "這個名片已經存在資料庫中。",
					QuickReply: flex.GetQuickReplyItems(),
				},
				{Type: "flex", Flex: &fm},
			})
		}
	}

	cardID := h.Repo.AddNamecard(ctx, cardObj, userID)
	if cardID != "" {
		fm := flex.GetNamecardFlexMsg(cardObj.ToMap(), cardID)
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "flex", Flex: &fm},
			{
				Type:       "text",
				Text:       "名片資料已經成功加入資料庫。",
				QuickReply: flex.GetSavedCardQuickReply(cardID),
			},
		})
	}

	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{
			Type:       "text",
			Text:       "儲存失敗，請稍後再試。",
			QuickReply: flex.GetQuickReplyItems(),
		},
	})
}

// FinalizeAndSaveCards saves multiple distinct namecards in one reply (respecting LINE's 5-message cap).
func (h *BotHandler) FinalizeAndSaveCards(ctx context.Context, cards []models.Namecard, replyToken, userID string) error {
	if len(cards) == 0 {
		return nil
	}
	if len(cards) == 1 {
		return h.FinalizeAndSaveCard(ctx, cards[0], replyToken, userID)
	}

	const maxFlexMessages = 4 // Leave 1 slot for the summary text (LINE ReplyMessages max = 5)
	var replyMsgs []ReplyMessage
	savedCount := 0
	existingCount := 0
	failedCount := 0

	for _, cardObj := range cards {
		if existingID := h.Repo.CheckIfCardExists(ctx, cardObj, userID); existingID != "" {
			existingCount++
			if len(replyMsgs) < maxFlexMessages {
				if existingCard := h.Repo.GetCardByID(ctx, userID, existingID); existingCard != nil {
					fm := flex.GetNamecardFlexMsg(existingCard.ToMap(), existingID)
					replyMsgs = append(replyMsgs, ReplyMessage{Type: "flex", Flex: &fm})
				}
			}
			continue
		}

		if cardID := h.Repo.AddNamecard(ctx, cardObj, userID); cardID != "" {
			savedCount++
			if len(replyMsgs) < maxFlexMessages {
				fm := flex.GetNamecardFlexMsg(cardObj.ToMap(), cardID)
				replyMsgs = append(replyMsgs, ReplyMessage{Type: "flex", Flex: &fm})
			}
		} else {
			failedCount++
		}
	}

	var summary string
	switch {
	case savedCount > 0 && existingCount == 0 && failedCount == 0:
		summary = fmt.Sprintf("已辨識並儲存 %d 張名片資料。", savedCount)
	case savedCount > 0 && existingCount > 0 && failedCount == 0:
		summary = fmt.Sprintf("已新增 %d 張名片，另有 %d 張已存在資料庫中。", savedCount, existingCount)
	case savedCount > 0 && failedCount > 0:
		if existingCount > 0 {
			summary = fmt.Sprintf("已新增 %d 張名片、%d 張已存在資料庫中，另有 %d 張儲存失敗，請稍後再試。", savedCount, existingCount, failedCount)
		} else {
			summary = fmt.Sprintf("已新增 %d 張名片，另有 %d 張儲存失敗，請稍後再試。", savedCount, failedCount)
		}
	case existingCount > 0 && failedCount > 0:
		summary = fmt.Sprintf("有 %d 張名片已存在資料庫中，另有 %d 張儲存失敗，請稍後再試。", existingCount, failedCount)
	case existingCount > 0:
		summary = "這些名片已經存在資料庫中。"
	default:
		summary = "儲存失敗，請稍後再試。"
	}

	replyMsgs = append(replyMsgs, ReplyMessage{
		Type:       "text",
		Text:       summary,
		QuickReply: flex.GetQuickReplyItems(),
	})
	return h.Line.ReplyMessages(ctx, replyToken, replyMsgs)
}

func (h *BotHandler) replyParseError(ctx context.Context, replyToken, rawResult string, parseErr error) error {
	log.Printf("bot.replyParseError: failed to parse Gemini result (err=%v rawLen=%d)", parseErr, len(rawResult))
	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{
			Type:       "text",
			Text:       "無法解析這張名片，請確認照片清晰後再試一次。",
			QuickReply: flex.GetQuickReplyItems(),
		},
	})
}

func (h *BotHandler) enrichExistingCardWithBackside(ctx context.Context, replyToken, userID, cardID string, backBytes []byte) error {
	existingCard := h.Repo.GetCardByID(ctx, userID, cardID)
	if existingCard == nil {
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       "找不到該名片資料。",
				QuickReply: flex.GetQuickReplyItems(),
			},
		})
	}

	existingPayload := map[string]string{
		"name":    existingCard.Name,
		"title":   existingCard.Title,
		"company": existingCard.Company,
		"address": existingCard.Address,
		"phone":   existingCard.Phone,
		"email":   existingCard.Email,
	}
	existingJSON, _ := json.Marshal(existingPayload)

	rawResult, err := h.Vision.EnrichJSONWithBackside(ctx, string(existingJSON), backBytes, config.EnrichBacksidePrompt)
	if err != nil {
		log.Printf("bot.enrichExistingCardWithBackside: Vision failed (userID=%s cardID=%s): %v", userID, cardID, err)
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       "無法辨識這張名片，請稍後再試。",
				QuickReply: flex.GetQuickReplyItems(),
			},
		})
	}

	enrichedCard, parseErr := models.ParseGeminiResultToNamecard(rawResult)
	if parseErr != nil {
		return h.replyParseError(ctx, replyToken, rawResult, parseErr)
	}

	if !h.Repo.UpdateNamecard(ctx, userID, cardID, *enrichedCard) {
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       "儲存失敗，請稍後再試。",
				QuickReply: flex.GetQuickReplyItems(),
			},
		})
	}

	updatedCard := h.Repo.GetCardByID(ctx, userID, cardID)
	if updatedCard == nil {
		updatedCard = enrichedCard
	}
	fm := flex.GetNamecardFlexMsg(updatedCard.ToMap(), cardID)
	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{Type: "flex", Flex: &fm},
		{
			Type:       "text",
			Text:       "已補上背面資訊 ✅",
			QuickReply: flex.GetQuickReplyItems(),
		},
	})
}

// HandleImageEvent processes a single business card image (or backside enrichment if awaiting).
func (h *BotHandler) HandleImageEvent(ctx context.Context, replyToken, userID, messageID string) error {
	return h.HandleImageEventWithSet(ctx, replyToken, userID, messageID, nil)
}

// HandleImageEventWithSet processes single, backside-enrichment, and LINE imageSet business card images.
func (h *BotHandler) HandleImageEventWithSet(ctx context.Context, replyToken, userID, messageID string, imageSet *ImageSet) error {
	if userID != "" {
		if err := h.Line.ShowLoadingAnimation(ctx, userID, config.LoadingAnimationSeconds); err != nil {
			log.Printf("bot.HandleImageEventWithSet: ShowLoadingAnimation failed (userID=%s): %v", userID, err)
		}
	}

	imageContent, err := h.Line.GetMessageContent(ctx, messageID)
	if err != nil {
		if errors.Is(err, ErrImageTooLarge) {
			return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
				{
					Type:       "text",
					Text:       "圖片檔案過大（上限 20MB），請壓縮後重新上傳。",
					QuickReply: flex.GetQuickReplyItems(),
				},
			})
		}
		return err
	}

	// LINE imageSet with Total == 2: automatically pair front and back images,
	// or save separately if Gemini identifies two distinct people/companies.
	// If the peer image does not arrive within ImageSetPairTimeout, fall through
	// to single-card processing so the image is never silently dropped.
	if imageSet != nil && imageSet.Total == 2 && imageSet.ID != "" {
		if st, hasState := h.StateStore.Get(ctx, userID); hasState && st.Action == models.ActionAwaitingBacksideImage {
			h.StateStore.Delete(ctx, userID)
		}
		frontBytes, backBytes, outcome := h.pairImageSet(ctx, userID, imageSet, imageContent)
		switch outcome {
		case imageSetPairedByPeer:
			return nil
		case imageSetPairedHere:
			rawResult, err := h.Vision.GenerateJSONFromTwoImages(ctx, frontBytes, backBytes, config.DoubleSidedImagePrompt)
			if err != nil {
				log.Printf("bot.HandleImageEventWithSet: two-image Vision failed (userID=%s): %v", userID, err)
				return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
					{
						Type:       "text",
						Text:       "無法辨識這張名片，請稍後再試。",
						QuickReply: flex.GetQuickReplyItems(),
					},
				})
			}
			cards, parseErr := models.ParseGeminiResultToNamecards(rawResult)
			if parseErr != nil {
				return h.replyParseError(ctx, replyToken, rawResult, parseErr)
			}
			return h.FinalizeAndSaveCards(ctx, cards, replyToken, userID)
		case imageSetTimedOut:
			// Peer did not arrive in time; fall through to single-image OCR and save.
		}
	}

	st, hasState := h.StateStore.Get(ctx, userID)
	isAwaitingBackside := hasState &&
		st.Action == models.ActionAwaitingBacksideImage &&
		st.CardID != "" &&
		st.ExpiresAt > h.now()

	if isAwaitingBackside {
		h.StateStore.Delete(ctx, userID)
		return h.enrichExistingCardWithBackside(ctx, replyToken, userID, st.CardID, imageContent)
	}

	if hasState && st.Action == models.ActionAwaitingBacksideImage {
		h.StateStore.Delete(ctx, userID)
	}

	rawResult, err := h.Vision.GenerateJSONFromImage(ctx, imageContent, config.ImagePrompt)
	if err != nil {
		log.Printf("bot.HandleImageEventWithSet: single-image Vision failed (userID=%s): %v", userID, err)
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{
				Type:       "text",
				Text:       "無法辨識這張名片，請稍後再試。",
				QuickReply: flex.GetQuickReplyItems(),
			},
		})
	}

	cardObj, parseErr := models.ParseGeminiResultToNamecard(rawResult)
	if parseErr != nil {
		return h.replyParseError(ctx, replyToken, rawResult, parseErr)
	}

	return h.FinalizeAndSaveCard(ctx, *cardObj, replyToken, userID)
}
