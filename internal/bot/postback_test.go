package bot

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

func TestHandlePostback_CancelBacksideDoesNotClearUnrelatedState(t *testing.T) {
	ctx := context.Background()
	line := &fakeLineMessenger{}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	h := NewBotHandler(line, repo, stateStore, nil, nil)

	stateStore.Set(ctx, "user-1", models.UserState{
		Action:    models.ActionEditingField,
		CardID:    "card-x",
		Field:     "phone",
		ExpiresAt: 9999999999,
	})

	if err := h.HandlePostbackEvent(ctx, "token-1", "user-1", "action=cancel_backside"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	st, ok := stateStore.Get(ctx, "user-1")
	if !ok || st.Action != models.ActionEditingField {
		t.Errorf("expected editing_field state to be preserved, got %+v", st)
	}

	// Now set awaiting_backside_image and verify cancel_backside clears it
	stateStore.Set(ctx, "user-1", models.UserState{
		Action:    models.ActionAwaitingBacksideImage,
		CardID:    "card-x",
		ExpiresAt: 9999999999,
	})
	if err := h.HandlePostbackEvent(ctx, "token-2", "user-1", "action=cancel_backside"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := stateStore.Get(ctx, "user-1"); ok {
		t.Errorf("expected awaiting_backside_image state to be cleared on cancel_backside")
	}
}

func TestHandlePostback_AddBacksideMissingCardDoesNotSetState(t *testing.T) {
	ctx := context.Background()
	line := &fakeLineMessenger{}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	h := NewBotHandler(line, repo, stateStore, nil, nil)

	if err := h.HandlePostbackEvent(ctx, "tok-missing", "user-1", "action=add_backside&card_id=nonexistent-card"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := stateStore.Get(ctx, "user-1"); ok {
		t.Errorf("expected no awaiting state to be set when card does not exist")
	}
	if len(line.lastMsgs) != 1 || !strings.Contains(line.lastMsgs[0].Text, "找不到該名片資料") {
		t.Errorf("expected not-found reply, got %+v", line.lastMsgs)
	}
}

func TestHandleSendEmailPostback(t *testing.T) {
	ctx := context.Background()
	line := &fakeLineMessenger{}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	cid := repo.AddNamecard(ctx, models.Namecard{
		CardID: "card-1",
		Name:   "王大明",
		Email:  "david@example.com",
	}, "user-1")
	stateStore := internalmem.NewUserStateStore(nil)
	h := NewBotHandler(line, repo, stateStore, nil, nil)

	if err := h.HandlePostbackEvent(ctx, "token-1", "user-1", "action=send_email&card_id="+cid); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(line.lastMsgs) != 2 || line.lastMsgs[1].Text != "david@example.com" {
		t.Errorf("expected second message to be raw email 'david@example.com', got %+v", line.lastMsgs)
	}
}

func TestEditField_WhitelistValidation(t *testing.T) {
	ctx := context.Background()
	line := &fakeLineMessenger{}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	cid := repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Phone: "0912-345-678"}, "user-1")
	stateStore := internalmem.NewUserStateStore(nil)
	h := NewBotHandler(line, repo, stateStore, nil, nil)

	// Disallowed field must be rejected and NOT stored in UserStateStore
	if err := h.HandlePostbackEvent(ctx, "tok-bad", "user-1", "action=edit_field&card_id="+cid+"&field=__proto__"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := stateStore.Get(ctx, "user-1"); ok {
		t.Errorf("expected no state to be stored for disallowed field")
	}
	if len(line.lastMsgs) != 1 || !strings.Contains(line.lastMsgs[0].Text, "不支援編輯此欄位") {
		t.Errorf("expected unsupported field error reply, got %+v", line.lastMsgs)
	}

	// Whitelisted field succeeds
	if err := h.HandlePostbackEvent(ctx, "tok-ok", "user-1", "action=edit_field&card_id="+cid+"&field=phone"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	st, ok := stateStore.Get(ctx, "user-1")
	if !ok || st.Action != models.ActionEditingField || st.Field != "phone" {
		t.Errorf("expected editing_field state for phone, got %+v (ok=%v)", st, ok)
	}
}

func TestRemoveFlow_ConfirmationAndCancel(t *testing.T) {
	ctx := context.Background()

	t.Run("no duplicates replies Chinese message without setting state", func(t *testing.T) {
		line := &fakeLineMessenger{}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Email: "a@example.com"}, "user-1")
		stateStore := internalmem.NewUserStateStore(nil)
		h := NewBotHandler(line, repo, stateStore, nil, nil)

		if err := h.HandleTextEvent(ctx, "tok-0", "user-1", "remove"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, ok := stateStore.Get(ctx, "user-1"); ok {
			t.Errorf("expected no pending_remove state when there are 0 duplicates")
		}
		if len(line.lastMsgs) != 1 || !strings.Contains(line.lastMsgs[0].Text, "沒有重複") {
			t.Errorf("expected no-duplicates Chinese message, got %+v", line.lastMsgs)
		}
	})

	t.Run("prompts confirmation with count, supports cancel and confirm", func(t *testing.T) {
		line := &fakeLineMessenger{}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Email: "a@example.com"}, "user-1")
		repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Email: "a@example.com"}, "user-1")
		repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Email: "a@example.com"}, "user-1")
		now := 4000.0
		stateStore := internalmem.NewUserStateStore(nil)
		stateStore.NowFunc = func() float64 { return now }
		h := NewBotHandler(line, repo, stateStore, nil, nil)

		// Step 1: Typing "remove" must NOT delete cards yet, should ask for confirmation with count=2
		if err := h.HandleTextEvent(ctx, "tok-1", "user-1", "remove"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(repo.GetAllCards(ctx, "user-1")) != 3 {
			t.Fatalf("expected cards not to be deleted before confirmation, got %d", len(repo.GetAllCards(ctx, "user-1")))
		}
		if len(line.lastMsgs) != 1 || !strings.Contains(line.lastMsgs[0].Text, "2 筆重複名片") || line.lastMsgs[0].QuickReply == nil || len(line.lastMsgs[0].QuickReply.Items) != 2 {
			t.Errorf("expected confirmation prompt with 2 duplicates and 2 quick replies, got %+v", line.lastMsgs)
		}
		st, ok := stateStore.Get(ctx, "user-1")
		if !ok || st.Action != models.ActionPendingRemove || st.ExpiresAt != now+config.InteractiveStateTimeoutSeconds {
			t.Fatalf("expected ActionPendingRemove with ExpiresAt, got %+v (ok=%v)", st, ok)
		}

		// Step 2: Cancel keeps all 3 cards
		if err := h.HandlePostbackEvent(ctx, "tok-2", "user-1", "action=cancel_remove"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(repo.GetAllCards(ctx, "user-1")) != 3 {
			t.Errorf("expected all 3 cards kept after cancel_remove")
		}
		if _, ok := stateStore.Get(ctx, "user-1"); ok {
			t.Errorf("expected pending_remove state cleared after cancel_remove")
		}

		// Step 3: Trigger remove again and expire it -> confirm_remove must reject
		if err := h.HandleTextEvent(ctx, "tok-3", "user-1", "remove"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		now += config.InteractiveStateTimeoutSeconds + 1
		if err := h.HandlePostbackEvent(ctx, "tok-4", "user-1", "action=confirm_remove"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(repo.GetAllCards(ctx, "user-1")) != 3 {
			t.Errorf("expected cards unchanged after expired confirm_remove")
		}
		if len(line.lastMsgs) != 1 || line.lastMsgs[0].Text != "操作已過期，請重新操作" {
			t.Errorf("expected expired message, got %+v", line.lastMsgs)
		}

		// Step 4: Trigger remove again and confirm within timeout -> deletes 2 duplicates
		if err := h.HandleTextEvent(ctx, "tok-5", "user-1", "remove"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := h.HandlePostbackEvent(ctx, "tok-6", "user-1", "action=confirm_remove"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := len(repo.GetAllCards(ctx, "user-1")); got != 1 {
			t.Errorf("expected 1 remaining card after confirm_remove, got %d", got)
		}
		if len(line.lastMsgs) != 1 || !strings.Contains(line.lastMsgs[0].Text, "已清除 2 筆重複名片") {
			t.Errorf("expected Chinese completion message, got %+v", line.lastMsgs)
		}
	})

	t.Run("confirm_remove reports partial failure and full failure accurately", func(t *testing.T) {
		// 1. Partial failure: 2 duplicates, 1st delete succeeds, 2nd fails
		line := &fakeLineMessenger{}
		fs := newFailingCardStore()
		repo := storage.NewStoreRepositoryWithStores(fs, nil, nil, "")
		repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Email: "a@example.com"}, "u-part")
		repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Email: "a@example.com"}, "u-part")
		repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Email: "a@example.com"}, "u-part")
		stateStore := internalmem.NewUserStateStore(nil)
		h := NewBotHandler(line, repo, stateStore, nil, nil)

		if err := h.HandleTextEvent(ctx, "tok-p1", "u-part", "remove"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		fs.deleteErr = errors.New("firestore delete error")
		fs.deleteFailAfterN = 1
		if err := h.HandlePostbackEvent(ctx, "tok-p2", "u-part", "action=confirm_remove"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(line.lastMsgs) != 1 || line.lastMsgs[0].Text != "已清除 1 筆，另有 1 筆刪除失敗，請稍後再試。" {
			t.Errorf("expected partial failure reply, got %+v", line.lastMsgs)
		}
		if got := len(repo.GetAllCards(ctx, "u-part")); got != 2 {
			t.Errorf("expected 2 remaining cards after partial failure, got %d", got)
		}

		// 2. Full failure: all deletes fail
		fs.deleteFailAfterN = 0
		if err := h.HandleTextEvent(ctx, "tok-f1", "u-part", "remove"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := h.HandlePostbackEvent(ctx, "tok-f2", "u-part", "action=confirm_remove"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(line.lastMsgs) != 1 || line.lastMsgs[0].Text != "儲存失敗，請稍後再試。" {
			t.Errorf("expected full failure reply '儲存失敗，請稍後再試。', got %+v", line.lastMsgs)
		}
		if got := len(repo.GetAllCards(ctx, "u-part")); got != 2 {
			t.Errorf("expected 2 remaining cards after full failure, got %d", got)
		}
	})
}
