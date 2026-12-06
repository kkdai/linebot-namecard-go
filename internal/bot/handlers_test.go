package bot

import (
	"context"
	"fmt"
	"image/color"
	"strings"
	"testing"
	"time"

	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

func TestBotHandler_FirestoreWriteFailures(t *testing.T) {
	ctx := context.Background()
	writeErr := fmt.Errorf("firestore unavailable")

	assertSingleSaveFailedReply := func(t *testing.T, msgs []ReplyMessage) {
		t.Helper()
		if len(msgs) != 1 || msgs[0].Type != "text" {
			t.Fatalf("expected single text failure reply with no flex card, got %+v", msgs)
		}
		if !strings.Contains(msgs[0].Text, "儲存失敗，請稍後再試") {
			t.Errorf("expected failure message containing '儲存失敗，請稍後再試', got %q", msgs[0].Text)
		}
	}

	t.Run("FinalizeAndSaveCard fails without showing flex card", func(t *testing.T) {
		fs := newFailingCardStore()
		fs.setErr = writeErr
		repo := storage.NewStoreRepositoryWithStores(fs, nil, nil, "")
		line := &fakeLineMessenger{}
		h := NewBotHandler(line, repo, internalmem.NewUserStateStore(nil), nil, nil)

		card := models.Namecard{Name: "王大明", Company: "Google", Email: "daming@google.com"}
		if err := h.FinalizeAndSaveCard(ctx, card, "tok-1", "u1"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertSingleSaveFailedReply(t, line.lastMsgs)
		if len(repo.GetAllCards(ctx, "u1")) != 0 {
			t.Errorf("expected 0 cards in repo after failed save, got %d", len(repo.GetAllCards(ctx, "u1")))
		}
	})

	t.Run("FinalizeAndSaveCards all fail without showing flex cards", func(t *testing.T) {
		fs := newFailingCardStore()
		fs.setErr = writeErr
		repo := storage.NewStoreRepositoryWithStores(fs, nil, nil, "")
		line := &fakeLineMessenger{}
		h := NewBotHandler(line, repo, internalmem.NewUserStateStore(nil), nil, nil)

		cards := []models.Namecard{
			{Name: "王大明", Company: "Google", Email: "daming@google.com"},
			{Name: "陳小美", Company: "Meta", Email: "amy@meta.com"},
		}
		if err := h.FinalizeAndSaveCards(ctx, cards, "tok-2", "u1"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertSingleSaveFailedReply(t, line.lastMsgs)
		if len(repo.GetAllCards(ctx, "u1")) != 0 {
			t.Errorf("expected 0 cards in repo after all-failed save, got %d", len(repo.GetAllCards(ctx, "u1")))
		}
	})

	t.Run("FinalizeAndSaveCards partial failure shows only saved card and reports failure", func(t *testing.T) {
		fs := newFailingCardStore()
		fs.setErr = writeErr
		fs.failAfterN = 1
		repo := storage.NewStoreRepositoryWithStores(fs, nil, nil, "")
		line := &fakeLineMessenger{}
		h := NewBotHandler(line, repo, internalmem.NewUserStateStore(nil), nil, nil)

		cards := []models.Namecard{
			{Name: "王大明", Company: "Google", Email: "daming@google.com"},
			{Name: "陳小美", Company: "Meta", Email: "amy@meta.com"},
		}
		if err := h.FinalizeAndSaveCards(ctx, cards, "tok-2b", "u1"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(line.lastMsgs) != 2 || line.lastMsgs[0].Type != "flex" || line.lastMsgs[1].Type != "text" {
			t.Fatalf("expected 1 flex + 1 summary text on partial failure, got %+v", line.lastMsgs)
		}
		if !strings.Contains(line.lastMsgs[1].Text, "儲存失敗，請稍後再試") {
			t.Errorf("expected partial failure summary to mention save failure, got %q", line.lastMsgs[1].Text)
		}
		if len(repo.GetAllCards(ctx, "u1")) != 1 {
			t.Errorf("expected 1 saved card in repo, got %d", len(repo.GetAllCards(ctx, "u1")))
		}
	})

	t.Run("Backside enrich failure replies friendly message without flex card", func(t *testing.T) {
		fs := newFailingCardStore()
		repo := storage.NewStoreRepositoryWithStores(fs, nil, nil, "")
		cardID := repo.AddNamecard(ctx, models.Namecard{
			Name:    "王大明",
			Title:   "工程師",
			Company: "測試公司",
			Email:   "david@example.com",
		}, "u1")
		if cardID == "" {
			t.Fatalf("failed to seed card")
		}

		fs.setErr = writeErr
		line := &fakeLineMessenger{imageBytes: makeJPEG(color.Black)}
		stateStore := internalmem.NewUserStateStore(nil)
		vision := &fakeVisionClient{enrichJSON: mergedCardJSON}
		h := NewBotHandler(line, repo, stateStore, vision, nil)

		stateStore.Set(ctx, "u1", models.UserState{
			Action:    models.ActionAwaitingBacksideImage,
			CardID:    cardID,
			ExpiresAt: float64(time.Now().Add(time.Minute).Unix()),
		})
		if err := h.HandleImageEvent(ctx, "tok-3", "u1", "msg-back"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertSingleSaveFailedReply(t, line.lastMsgs)
		if got := repo.GetCardByID(ctx, "u1", cardID); got == nil || got.Name != "王大明" {
			t.Errorf("expected original card unchanged after failed enrich, got %+v", got)
		}
	})

	t.Run("AddMemoState failure replies friendly message", func(t *testing.T) {
		fs := newFailingCardStore()
		repo := storage.NewStoreRepositoryWithStores(fs, nil, nil, "")
		cardID := repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Memo: "舊備忘錄"}, "u1")

		fs.setErr = writeErr
		line := &fakeLineMessenger{}
		stateStore := internalmem.NewUserStateStore(nil)
		h := NewBotHandler(line, repo, stateStore, nil, nil)

		stateStore.Set(ctx, "u1", models.UserState{
			Action:    models.ActionAddingMemo,
			CardID:    cardID,
			ExpiresAt: float64(time.Now().Add(time.Minute).Unix()),
		})
		if err := h.HandleTextEvent(ctx, "tok-4", "u1", "新備忘錄"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertSingleSaveFailedReply(t, line.lastMsgs)
		if got := repo.GetCardByID(ctx, "u1", cardID); got == nil || got.Memo != "舊備忘錄" {
			t.Errorf("expected memo unchanged after failed save, got %+v", got)
		}
	})

	t.Run("EditFieldState failure replies friendly message without flex card", func(t *testing.T) {
		fs := newFailingCardStore()
		repo := storage.NewStoreRepositoryWithStores(fs, nil, nil, "")
		cardID := repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Title: "工程師"}, "u1")

		fs.setErr = writeErr
		line := &fakeLineMessenger{}
		stateStore := internalmem.NewUserStateStore(nil)
		h := NewBotHandler(line, repo, stateStore, nil, nil)

		stateStore.Set(ctx, "u1", models.UserState{
			Action:    models.ActionEditingField,
			CardID:    cardID,
			Field:     "title",
			ExpiresAt: float64(time.Now().Add(time.Minute).Unix()),
		})
		if err := h.HandleTextEvent(ctx, "tok-5", "u1", "CTO"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertSingleSaveFailedReply(t, line.lastMsgs)
		if got := repo.GetCardByID(ctx, "u1", cardID); got == nil || got.Title != "工程師" {
			t.Errorf("expected title unchanged after failed save, got %+v", got)
		}
	})

	t.Run("confirm_update (agent update tool) failure replies friendly message without flex card", func(t *testing.T) {
		fs := newFailingCardStore()
		repo := storage.NewStoreRepositoryWithStores(fs, nil, nil, "")
		cardID := repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Title: "工程師", Memo: "舊備忘錄"}, "u1")

		fs.setErr = writeErr
		line := &fakeLineMessenger{}
		stateStore := internalmem.NewUserStateStore(nil)
		h := NewBotHandler(line, repo, stateStore, nil, nil)

		// Field update via confirm_update
		stateStore.Set(ctx, "u1", models.UserState{
			Action:     models.ActionPendingUpdate,
			UpdateType: "field",
			CardID:     cardID,
			Field:      "title",
			Value:      "Director",
			ExpiresAt:  float64(time.Now().Add(time.Minute).Unix()),
		})
		if err := h.HandlePostbackEvent(ctx, "tok-6", "u1", "action=confirm_update"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertSingleSaveFailedReply(t, line.lastMsgs)
		if got := repo.GetCardByID(ctx, "u1", cardID); got == nil || got.Title != "工程師" {
			t.Errorf("expected title unchanged after failed confirm_update, got %+v", got)
		}

		// Memo update via confirm_update
		stateStore.Set(ctx, "u1", models.UserState{
			Action:     models.ActionPendingUpdate,
			UpdateType: "memo",
			CardID:     cardID,
			Memo:       "新備忘錄",
			ExpiresAt:  float64(time.Now().Add(time.Minute).Unix()),
		})
		if err := h.HandlePostbackEvent(ctx, "tok-7", "u1", "action=confirm_update"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertSingleSaveFailedReply(t, line.lastMsgs)
		if got := repo.GetCardByID(ctx, "u1", cardID); got == nil || got.Memo != "舊備忘錄" {
			t.Errorf("expected memo unchanged after failed confirm_update, got %+v", got)
		}
	})
}
