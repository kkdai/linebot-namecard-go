package bot

import (
	"context"
	"testing"

	"github.com/kkdai/linebot-namecard-go/internal/agent"
	"github.com/kkdai/linebot-namecard-go/internal/config"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

func TestHandleSmartQuery_DisambiguationListAndPendingUpdateConfirm(t *testing.T) {
	ctx := context.Background()
	line := &fakeLineMessenger{}
	repo := storage.NewStoreRepository(nil, nil, nil, "")

	var ids []string
	for i := 1; i <= 5; i++ {
		cid := repo.AddNamecard(ctx, models.Namecard{
			Name:    "王大明",
			Company: "Google",
			Title:   "Engineer",
		}, "user-1")
		ids = append(ids, cid)
	}

	stateStore := internalmem.NewUserStateStore(nil)
	qe := &fakeQueryEngine{
		result: &agent.SmartQueryResult{
			ReplyText:    "找到 5 筆名片",
			FoundCardIDs: ids,
		},
	}
	h := NewBotHandler(line, repo, stateStore, nil, qe)

	// >4 cards should return 1 text + 1 disambiguation list Flex Message
	if err := h.HandleSmartQuery(ctx, "token-list", "user-1", "找 Google"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(line.lastMsgs) != 2 || line.lastMsgs[1].Flex == nil || line.lastMsgs[1].Flex.AltText != "🔍 找到多個相符的名片" {
		t.Errorf("expected disambiguation list flex message, got %+v", line.lastMsgs)
	}

	// Simulate ADK tool setting pending_update state
	stateStore.Set(ctx, "user-1", models.UserState{
		Action:     models.ActionPendingUpdate,
		UpdateType: "field",
		CardID:     ids[0],
		Field:      "title",
		Value:      "Director",
		ExpiresAt:  stateStore.Now() + config.InteractiveStateTimeoutSeconds,
	})
	qe.result = &agent.SmartQueryResult{ReplyText: "請確認修改"}
	if err := h.HandleSmartQuery(ctx, "token-confirm", "user-1", "把職稱改為 Director"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(line.lastMsgs) != 2 || line.lastMsgs[1].Flex == nil || line.lastMsgs[1].Flex.AltText != "確認修改資料" {
		t.Errorf("expected confirmation flex message, got %+v", line.lastMsgs)
	}

	// User clicks confirm_update
	if err := h.HandlePostbackEvent(ctx, "token-do-confirm", "user-1", "action=confirm_update"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	updated := repo.GetCardByID(ctx, "user-1", ids[0])
	if updated == nil || updated.Title != "Director" {
		t.Errorf("expected title to be updated to 'Director', got %+v", updated)
	}
}
