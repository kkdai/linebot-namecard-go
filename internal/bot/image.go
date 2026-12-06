package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/flex"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/redact"
)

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
		log.Printf("bot.enrichExistingCardWithBackside: Vision failed (userID=%s cardID=%s): %v", redact.UserID(userID), cardID, err)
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
			log.Printf("bot.HandleImageEventWithSet: ShowLoadingAnimation failed (userID=%s): %v", redact.UserID(userID), err)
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
				log.Printf("bot.HandleImageEventWithSet: two-image Vision failed (userID=%s): %v", redact.UserID(userID), err)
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
		log.Printf("bot.HandleImageEventWithSet: single-image Vision failed (userID=%s): %v", redact.UserID(userID), err)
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
