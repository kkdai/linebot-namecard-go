package bot

import (
	"context"
	"image/color"
	"testing"

	"github.com/kkdai/linebot-namecard-go/internal/agent"
	"github.com/kkdai/linebot-namecard-go/internal/config"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

func TestHandleTextEvent_InterruptsAwaitingBacksideWithoutLosingCard(t *testing.T) {
	ctx := context.Background()
	line := &fakeLineMessenger{imageBytes: makeJPEG(color.White)}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	vision := &fakeVisionClient{singleJSON: testCardJSON}
	qe := &fakeQueryEngine{
		result: &agent.SmartQueryResult{ReplyText: "搜尋結果"},
	}
	h := NewBotHandler(line, repo, stateStore, vision, qe)

	// Save card and enter awaiting_backside_image
	if err := h.HandleImageEvent(ctx, "token-img", "user-1", "msg-1"); err != nil {
		t.Fatalf("HandleImageEvent failed: %v", err)
	}
	var savedID string
	for id := range repo.GetAllCards(ctx, "user-1") {
		savedID = id
	}
	if err := h.HandlePostbackEvent(ctx, "token-pb", "user-1", "action=add_backside&card_id="+savedID); err != nil {
		t.Fatalf("HandlePostbackEvent failed: %v", err)
	}

	// User types a text message instead of sending backside photo
	if err := h.HandleTextEvent(ctx, "token-txt", "user-1", "幫我查一下王大明"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := stateStore.Get(ctx, "user-1"); ok {
		t.Errorf("expected awaiting_backside_image state to be cleared on text interrupt")
	}
	if qe.called != 1 || qe.lastMsg != "幫我查一下王大明" {
		t.Errorf("expected SmartQueryEngine to be called with '幫我查一下王大明'")
	}
	// Crucial: the saved card must NOT be lost!
	if card := repo.GetCardByID(ctx, "user-1", savedID); card == nil || card.Name != "王大明" {
		t.Errorf("expected saved card %s to remain intact after text interrupt, got %+v", savedID, card)
	}
}

func TestInteractiveStateTimeout(t *testing.T) {
	ctx := context.Background()

	t.Run("add_memo and edit_field set ExpiresAt", func(t *testing.T) {
		line := &fakeLineMessenger{}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		cid := repo.AddNamecard(ctx, models.Namecard{
			CardID: "card-1",
			Name:   "王大明",
			Phone:  "0912-345-678",
		}, "user-1")
		now := 2000.0
		stateStore := internalmem.NewUserStateStore(nil)
		stateStore.NowFunc = func() float64 { return now }
		h := NewBotHandler(line, repo, stateStore, nil, nil)

		if err := h.HandlePostbackEvent(ctx, "tok-memo", "user-1", "action=add_memo&card_id="+cid); err != nil {
			t.Fatalf("add_memo failed: %v", err)
		}
		st, ok := stateStore.Get(ctx, "user-1")
		if !ok || st.Action != models.ActionAddingMemo {
			t.Fatalf("expected adding_memo state, got %+v (ok=%v)", st, ok)
		}
		if st.ExpiresAt != now+config.InteractiveStateTimeoutSeconds {
			t.Errorf("add_memo ExpiresAt = %v, want %v", st.ExpiresAt, now+config.InteractiveStateTimeoutSeconds)
		}

		if err := h.HandlePostbackEvent(ctx, "tok-edit", "user-1", "action=edit_field&card_id="+cid+"&field=phone"); err != nil {
			t.Fatalf("edit_field failed: %v", err)
		}
		st, ok = stateStore.Get(ctx, "user-1")
		if !ok || st.Action != models.ActionEditingField {
			t.Fatalf("expected editing_field state, got %+v (ok=%v)", st, ok)
		}
		if st.ExpiresAt != now+config.InteractiveStateTimeoutSeconds {
			t.Errorf("edit_field ExpiresAt = %v, want %v", st.ExpiresAt, now+config.InteractiveStateTimeoutSeconds)
		}
	})

	t.Run("expired edit_field does not overwrite card and routes to normal query", func(t *testing.T) {
		line := &fakeLineMessenger{}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		cid := repo.AddNamecard(ctx, models.Namecard{
			CardID: "card-1",
			Name:   "王大明",
			Phone:  "0912-345-678",
		}, "user-1")
		now := 2000.0
		stateStore := internalmem.NewUserStateStore(nil)
		stateStore.NowFunc = func() float64 { return now }
		qe := &fakeQueryEngine{
			result: &agent.SmartQueryResult{ReplyText: "找到王大明"},
		}
		h := NewBotHandler(line, repo, stateStore, nil, qe)

		if err := h.HandlePostbackEvent(ctx, "tok-edit", "user-1", "action=edit_field&card_id="+cid+"&field=phone"); err != nil {
			t.Fatalf("edit_field failed: %v", err)
		}

		// Advance clock past InteractiveStateTimeoutSeconds
		now += config.InteractiveStateTimeoutSeconds + 1
		if err := h.HandleTextEvent(ctx, "tok-txt", "user-1", "找王大明"); err != nil {
			t.Fatalf("HandleTextEvent failed: %v", err)
		}

		card := repo.GetCardByID(ctx, "user-1", cid)
		if card == nil || card.Phone != "0912-345-678" {
			t.Errorf("expected phone to remain unchanged after timeout, got %+v", card)
		}
		if qe.called != 1 || qe.lastMsg != "找王大明" {
			t.Errorf("expected normal SmartQueryEngine call with '找王大明', got called=%d lastMsg=%q", qe.called, qe.lastMsg)
		}
	})

	t.Run("expired add_memo does not overwrite memo and routes to normal query", func(t *testing.T) {
		line := &fakeLineMessenger{}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		cid := repo.AddNamecard(ctx, models.Namecard{
			CardID: "card-1",
			Name:   "王大明",
			Memo:   "原本備註",
		}, "user-1")
		now := 2000.0
		stateStore := internalmem.NewUserStateStore(nil)
		stateStore.NowFunc = func() float64 { return now }
		qe := &fakeQueryEngine{
			result: &agent.SmartQueryResult{ReplyText: "找到王大明"},
		}
		h := NewBotHandler(line, repo, stateStore, nil, qe)

		if err := h.HandlePostbackEvent(ctx, "tok-memo", "user-1", "action=add_memo&card_id="+cid); err != nil {
			t.Fatalf("add_memo failed: %v", err)
		}

		now += config.InteractiveStateTimeoutSeconds + 1
		if err := h.HandleTextEvent(ctx, "tok-txt", "user-1", "找王大明"); err != nil {
			t.Fatalf("HandleTextEvent failed: %v", err)
		}

		card := repo.GetCardByID(ctx, "user-1", cid)
		if card == nil || card.Memo != "原本備註" {
			t.Errorf("expected memo to remain unchanged after timeout, got %+v", card)
		}
		if qe.called != 1 || qe.lastMsg != "找王大明" {
			t.Errorf("expected normal SmartQueryEngine call with '找王大明', got called=%d lastMsg=%q", qe.called, qe.lastMsg)
		}
	})

	t.Run("legacy state without ExpiresAt is ignored on text input", func(t *testing.T) {
		line := &fakeLineMessenger{}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		cid := repo.AddNamecard(ctx, models.Namecard{
			CardID: "card-1",
			Name:   "王大明",
			Phone:  "0912-345-678",
		}, "user-1")
		stateStore := internalmem.NewUserStateStore(nil)
		// Legacy state with ExpiresAt == 0
		stateStore.Set(ctx, "user-1", models.UserState{
			Action: models.ActionEditingField,
			CardID: cid,
			Field:  "phone",
		})
		qe := &fakeQueryEngine{
			result: &agent.SmartQueryResult{ReplyText: "找到王大明"},
		}
		h := NewBotHandler(line, repo, stateStore, nil, qe)

		if err := h.HandleTextEvent(ctx, "tok-txt", "user-1", "找王大明"); err != nil {
			t.Fatalf("HandleTextEvent failed: %v", err)
		}

		card := repo.GetCardByID(ctx, "user-1", cid)
		if card == nil || card.Phone != "0912-345-678" {
			t.Errorf("expected phone to remain unchanged for legacy state, got %+v", card)
		}
		if qe.called != 1 || qe.lastMsg != "找王大明" {
			t.Errorf("expected normal SmartQueryEngine call with '找王大明', got called=%d lastMsg=%q", qe.called, qe.lastMsg)
		}
	})

	t.Run("confirm_update postback after expiry replies expired message", func(t *testing.T) {
		line := &fakeLineMessenger{}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		cid := repo.AddNamecard(ctx, models.Namecard{
			CardID: "card-1",
			Name:   "王大明",
			Title:  "Engineer",
		}, "user-1")
		now := 3000.0
		stateStore := internalmem.NewUserStateStore(nil)
		stateStore.NowFunc = func() float64 { return now }
		h := NewBotHandler(line, repo, stateStore, nil, nil)

		stateStore.Set(ctx, "user-1", models.UserState{
			Action:     models.ActionPendingUpdate,
			UpdateType: "field",
			CardID:     cid,
			Field:      "title",
			Value:      "Director",
			ExpiresAt:  now + config.InteractiveStateTimeoutSeconds,
		})

		// Advance clock past timeout
		now += config.InteractiveStateTimeoutSeconds + 1
		if err := h.HandlePostbackEvent(ctx, "tok-confirm", "user-1", "action=confirm_update"); err != nil {
			t.Fatalf("confirm_update failed: %v", err)
		}

		card := repo.GetCardByID(ctx, "user-1", cid)
		if card == nil || card.Title != "Engineer" {
			t.Errorf("expected title to remain 'Engineer' after expired confirm_update, got %+v", card)
		}
		if len(line.lastMsgs) != 1 || line.lastMsgs[0].Text != "操作已過期，請重新操作" {
			t.Errorf("expected expired reply '操作已過期，請重新操作', got %+v", line.lastMsgs)
		}
	})
}
