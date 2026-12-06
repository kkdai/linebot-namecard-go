package bot

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/flex"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/qrcode"
)

type postbackActionFunc func(h *BotHandler, ctx context.Context, replyToken, userID string, values url.Values) error
type cardPostbackActionFunc func(h *BotHandler, ctx context.Context, replyToken, userID, cardID, cardName string, values url.Values) error

var postbackRoutes = map[string]postbackActionFunc{
	"show_stats":      (*BotHandler).handleShowStats,
	"show_list":       (*BotHandler).handleShowList,
	"show_test":       (*BotHandler).handleShowTest,
	"show_help":       (*BotHandler).handleShowHelp,
	"confirm_update":  (*BotHandler).handleConfirmUpdate,
	"cancel_update":   (*BotHandler).handleCancelUpdate,
	"confirm_remove":  (*BotHandler).handleConfirmRemove,
	"cancel_remove":   (*BotHandler).handleCancelRemove,
	"cancel_backside": (*BotHandler).handleCancelBackside,
	"add_backside":    (*BotHandler).handleAddBackside,
}

var cardPostbackRoutes = map[string]cardPostbackActionFunc{
	"show_card":        (*BotHandler).handleShowCard,
	"add_memo":         (*BotHandler).handleAddMemoPrompt,
	"edit_card":        (*BotHandler).handleEditCard,
	"edit_field":       (*BotHandler).handleEditFieldPrompt,
	"send_email":       (*BotHandler).handleSendEmailPostback,
	"download_contact": (*BotHandler).handleDownloadContactPostback,
}

// HandlePostbackEvent processes all LINE PostbackEvent actions.
func (h *BotHandler) HandlePostbackEvent(ctx context.Context, replyToken, userID, rawData string) error {
	values, _ := url.ParseQuery(rawData)
	action := values.Get("action")
	cardID := values.Get("card_id")

	if fn, ok := postbackRoutes[action]; ok {
		return fn(h, ctx, replyToken, userID, values)
	}

	// Actions below require a valid card_id
	cardName := h.Repo.GetNameFromCard(ctx, userID, cardID)
	if cardName == "" {
		return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
			{Type: "text", Text: "找不到該名片資料。"},
		})
	}

	if fn, ok := cardPostbackRoutes[action]; ok {
		return fn(h, ctx, replyToken, userID, cardID, cardName, values)
	}

	return nil
}

func (h *BotHandler) handleShowStats(ctx context.Context, replyToken, userID string, _ url.Values) error {
	stats := h.Repo.GetNamecardStatistics(ctx, userID)
	statsText := fmt.Sprintf("📊 名片統計資訊\n\n📇 總名片數：%d 張\n📅 本月新增：%d 張\n🏢 最常合作公司：%s",
		stats.Total, stats.ThisMonth, stats.TopCompany)
	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{Type: "text", Text: statsText, QuickReply: flex.GetQuickReplyItems()},
	})
}

func (h *BotHandler) handleShowList(ctx context.Context, replyToken, userID string, _ url.Values) error {
	allCards := h.Repo.GetAllCards(ctx, userID)
	listText := fmt.Sprintf("📋 總共有 %d 張名片資料。", len(allCards))
	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{Type: "text", Text: listText, QuickReply: flex.GetQuickReplyItems()},
	})
}

func (h *BotHandler) handleShowTest(ctx context.Context, replyToken, _ string, _ url.Values) error {
	sample := models.GenerateSampleNamecard()
	flexMsg := flex.GetNamecardFlexMsg(sample.ToMap(), "test_card_id")
	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{Type: "flex", Flex: &flexMsg},
	})
}

func (h *BotHandler) handleShowHelp(ctx context.Context, replyToken, _ string, _ url.Values) error {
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
}

func (h *BotHandler) handleConfirmUpdate(ctx context.Context, replyToken, userID string, _ url.Values) error {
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
			success = h.Repo.UpdateNamecardMemo(ctx, userID, st.CardID, st.Memo)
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
}

func (h *BotHandler) handleCancelUpdate(ctx context.Context, replyToken, userID string, _ url.Values) error {
	h.StateStore.Delete(ctx, userID)
	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{
			Type:       "text",
			Text:       "已取消修改操作。",
			QuickReply: flex.GetQuickReplyItems(),
		},
	})
}

func (h *BotHandler) handleConfirmRemove(ctx context.Context, replyToken, userID string, _ url.Values) error {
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
}

func (h *BotHandler) handleCancelRemove(ctx context.Context, replyToken, userID string, _ url.Values) error {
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
}

func (h *BotHandler) handleCancelBackside(ctx context.Context, replyToken, userID string, _ url.Values) error {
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
}

func (h *BotHandler) handleAddBackside(ctx context.Context, replyToken, userID string, values url.Values) error {
	cardID := values.Get("card_id")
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

func (h *BotHandler) handleShowCard(ctx context.Context, replyToken, userID, cardID, _ string, _ url.Values) error {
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
}

func (h *BotHandler) handleAddMemoPrompt(ctx context.Context, replyToken, userID, cardID, cardName string, _ url.Values) error {
	h.StateStore.Set(ctx, userID, models.UserState{
		Action:    models.ActionAddingMemo,
		CardID:    cardID,
		ExpiresAt: h.now() + config.InteractiveStateTimeoutSeconds,
	})
	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{Type: "text", Text: fmt.Sprintf("請輸入關於「%s」的備忘錄：", cardName)},
	})
}

func (h *BotHandler) handleEditCard(ctx context.Context, replyToken, _, cardID, cardName string, _ url.Values) error {
	fm := flex.GetEditOptionsFlexMsg(cardID, cardName)
	return h.Line.ReplyMessages(ctx, replyToken, []ReplyMessage{
		{Type: "flex", Flex: &fm},
	})
}

func (h *BotHandler) handleEditFieldPrompt(ctx context.Context, replyToken, userID, cardID, cardName string, values url.Values) error {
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
}

func (h *BotHandler) handleSendEmailPostback(ctx context.Context, replyToken, userID, cardID, cardName string, _ url.Values) error {
	return h.handleSendEmail(ctx, replyToken, userID, cardID, cardName)
}

func (h *BotHandler) handleDownloadContactPostback(ctx context.Context, replyToken, userID, cardID, cardName string, _ url.Values) error {
	return h.handleDownloadContact(ctx, replyToken, userID, cardID, cardName)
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
