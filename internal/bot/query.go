package bot

import (
	"context"
	"fmt"
	"strings"

	"github.com/kkdai/linebot-namecard-go/internal/agent"
	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/flex"
	"github.com/kkdai/linebot-namecard-go/internal/models"
)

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
