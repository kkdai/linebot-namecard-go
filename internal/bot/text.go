package bot

import (
	"context"
	"fmt"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/flex"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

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
	if h.Repo.UpdateNamecardMemo(ctx, userID, st.CardID, msg) {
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
