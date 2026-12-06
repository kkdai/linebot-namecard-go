package bot

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"strings"
	"testing"

	"github.com/line/line-bot-sdk-go/v8/linebot/messaging_api"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

func TestHandleImageEvent_SingleCardSavesImmediately(t *testing.T) {
	ctx := context.Background()
	frontBytes := makeJPEG(color.White)

	line := &fakeLineMessenger{imageBytes: frontBytes}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	vision := &fakeVisionClient{singleJSON: testCardJSON}
	h := NewBotHandler(line, repo, stateStore, vision, nil)

	if err := h.HandleImageEvent(ctx, "token-1", "user-1", "msg-1"); err != nil {
		t.Fatalf("HandleImageEvent failed: %v", err)
	}
	if vision.singleCall != 1 {
		t.Fatalf("expected 1 single OCR call, got %d", vision.singleCall)
	}
	if _, ok := stateStore.Get(ctx, "user-1"); ok {
		t.Fatalf("expected no pending user state after single card save")
	}

	cards := repo.GetAllCards(ctx, "user-1")
	if len(cards) != 1 {
		t.Fatalf("expected 1 saved card immediately, got %d", len(cards))
	}
	var savedID string
	for id, c := range cards {
		savedID = id
		if c.Name != "王大明" {
			t.Errorf("expected saved card name '王大明', got %q", c.Name)
		}
	}

	if len(line.lastMsgs) != 2 || line.lastMsgs[0].Type != "flex" || line.lastMsgs[1].Type != "text" {
		t.Fatalf("expected flex + text reply, got %+v", line.lastMsgs)
	}
	if strings.Contains(line.lastMsgs[1].Text, "還有背面嗎") {
		t.Errorf("should not ask blocking backside question, got %q", line.lastMsgs[1].Text)
	}
	if line.lastMsgs[1].QuickReply == nil || len(line.lastMsgs[1].QuickReply.Items) == 0 {
		t.Fatalf("expected quick reply with add_backside entry")
	}
	firstAction, ok := line.lastMsgs[1].QuickReply.Items[0].Action.(*messaging_api.PostbackAction)
	if !ok || firstAction.Data != "action=add_backside&card_id="+savedID {
		t.Errorf("expected first quick reply action to be add_backside for %s, got %+v", savedID, line.lastMsgs[1].QuickReply.Items[0].Action)
	}
}

func TestHandleImageEvent_AddBacksideEnrichesExistingCard(t *testing.T) {
	ctx := context.Background()
	frontBytes := makeJPEG(color.White)
	backBytes := makeJPEG(color.Black)

	line := &fakeLineMessenger{imageBytes: frontBytes}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	vision := &fakeVisionClient{singleJSON: testCardJSON, enrichJSON: mergedCardJSON}
	h := NewBotHandler(line, repo, stateStore, vision, nil)

	// 1. Scan front -> saved immediately
	if err := h.HandleImageEvent(ctx, "token-1", "user-1", "msg-1"); err != nil {
		t.Fatalf("HandleImageEvent front failed: %v", err)
	}
	cards := repo.GetAllCards(ctx, "user-1")
	if len(cards) != 1 {
		t.Fatalf("expected 1 saved card, got %d", len(cards))
	}
	var cardID string
	var origCreatedAt string
	for id, c := range cards {
		cardID = id
		origCreatedAt = c.CreatedAt
	}

	// Add a memo before enriching backside to verify memo & created_at are preserved
	if !repo.UpdateNamecardMemo(ctx, "user-1", cardID, "在展場認識") {
		t.Fatalf("failed to set memo on saved card")
	}

	// 2. Click "📸 補拍背面"
	if err := h.HandlePostbackEvent(ctx, "token-2", "user-1", "action=add_backside&card_id="+cardID); err != nil {
		t.Fatalf("HandlePostbackEvent add_backside failed: %v", err)
	}
	st, ok := stateStore.Get(ctx, "user-1")
	if !ok || st.Action != models.ActionAwaitingBacksideImage || st.CardID != cardID {
		t.Fatalf("expected awaiting_backside_image state with cardID %s, got %+v", cardID, st)
	}
	if len(line.lastMsgs) != 1 || !strings.Contains(line.lastMsgs[0].Text, "請傳送背面照片") {
		t.Errorf("expected prompt for backside photo, got %+v", line.lastMsgs)
	}
	if line.lastMsgs[0].QuickReply == nil || len(line.lastMsgs[0].QuickReply.Items) == 0 {
		t.Errorf("expected cancel quick reply when awaiting backside photo")
	}

	// 3. Send backside image -> enriches the SAME card without creating a second one
	line.imageBytes = backBytes
	if err := h.HandleImageEvent(ctx, "token-3", "user-1", "msg-2"); err != nil {
		t.Fatalf("HandleImageEvent backside failed: %v", err)
	}
	if vision.enrichCall != 1 {
		t.Errorf("expected 1 enrich call, got %d", vision.enrichCall)
	}
	if !strings.Contains(vision.lastExistingJSON, "王大明") {
		t.Errorf("expected existing card JSON to be passed to EnrichJSONWithBackside, got %q", vision.lastExistingJSON)
	}
	if _, ok := stateStore.Get(ctx, "user-1"); ok {
		t.Errorf("expected user state to be cleared after backside enrichment")
	}

	cardsAfter := repo.GetAllCards(ctx, "user-1")
	if len(cardsAfter) != 1 {
		t.Fatalf("expected still 1 card (updated in place), got %d", len(cardsAfter))
	}
	updated := repo.GetCardByID(ctx, "user-1", cardID)
	if updated == nil {
		t.Fatalf("expected card %s to still exist", cardID)
	}
	if updated.Name != "王大明 David Wang" {
		t.Errorf("expected enriched name '王大明 David Wang', got %q", updated.Name)
	}
	if updated.Memo != "在展場認識" {
		t.Errorf("expected memo to be preserved, got %q", updated.Memo)
	}
	if updated.CreatedAt != origCreatedAt {
		t.Errorf("expected created_at %q to be preserved, got %q", origCreatedAt, updated.CreatedAt)
	}
	if len(line.lastMsgs) != 2 || line.lastMsgs[0].Type != "flex" || !strings.Contains(line.lastMsgs[1].Text, "已補上背面資訊") {
		t.Errorf("expected updated flex + backside enriched confirmation, got %+v", line.lastMsgs)
	}
}

func TestHandleImageEvent_AwaitingBacksideTimeoutDoesNotLoseCard(t *testing.T) {
	ctx := context.Background()
	line := &fakeLineMessenger{imageBytes: makeJPEG(color.White)}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	vision := &fakeVisionClient{
		singleJSONQueue: []string{
			testCardJSON,
			`{"name":"李小華","title":"PM","company":"另一家公司","address":"新竹市","phone":"#886-03-1111-2222","email":"hua@example.com"}`,
		},
	}
	now := 1000.0
	stateStore.NowFunc = func() float64 { return now }
	h := NewBotHandler(line, repo, stateStore, vision, nil)
	h.NowFunc = func() float64 { return now }

	if err := h.HandleImageEvent(ctx, "token-1", "user-1", "msg-1"); err != nil {
		t.Fatalf("first image failed: %v", err)
	}
	var firstID string
	for id := range repo.GetAllCards(ctx, "user-1") {
		firstID = id
	}
	if err := h.HandlePostbackEvent(ctx, "token-2", "user-1", "action=add_backside&card_id="+firstID); err != nil {
		t.Fatalf("add_backside failed: %v", err)
	}

	// Advance clock past timeout
	now += 400.0
	if err := h.HandleImageEvent(ctx, "token-3", "user-1", "msg-2"); err != nil {
		t.Fatalf("second image after timeout failed: %v", err)
	}
	if vision.enrichCall != 0 || vision.singleCall != 2 {
		t.Errorf("expected 0 enrich calls and 2 single calls after timeout, got enrich=%d single=%d", vision.enrichCall, vision.singleCall)
	}
	if len(repo.GetAllCards(ctx, "user-1")) != 2 {
		t.Fatalf("expected 2 saved cards (first preserved, second added), got %d", len(repo.GetAllCards(ctx, "user-1")))
	}
}

func TestHandleImageEvent_ConsecutiveScansSaveAllCards(t *testing.T) {
	ctx := context.Background()
	const totalCards = 5

	queue := make([]string, 0, totalCards)
	for i := 1; i <= totalCards; i++ {
		queue = append(queue, fmt.Sprintf(
			`{"name":"聯絡人%d","title":"工程師","company":"公司%d","address":"台北市","phone":"#886-02-0000-000%d","email":"user%d@example.com"}`,
			i, i, i, i,
		))
	}

	line := &fakeLineMessenger{imageBytes: makeJPEG(color.White)}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	vision := &fakeVisionClient{singleJSONQueue: queue}
	h := NewBotHandler(line, repo, stateStore, vision, nil)

	for i := 1; i <= totalCards; i++ {
		if err := h.HandleImageEvent(ctx, fmt.Sprintf("token-%d", i), "user-1", fmt.Sprintf("msg-%d", i)); err != nil {
			t.Fatalf("scan %d failed: %v", i, err)
		}
	}

	cards := repo.GetAllCards(ctx, "user-1")
	if len(cards) != totalCards {
		t.Fatalf("expected %d saved cards after consecutive scans, got %d", totalCards, len(cards))
	}
}

func TestHandleImageEvent_LoadingAnimation(t *testing.T) {
	ctx := context.Background()

	t.Run("calls ShowLoadingAnimation with userID", func(t *testing.T) {
		line := &fakeLineMessenger{imageBytes: makeJPEG(color.White)}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		stateStore := internalmem.NewUserStateStore(nil)
		vision := &fakeVisionClient{
			singleJSON: `{"name":"王小明","title":"工程師","company":"範例","address":"台北","phone":"N/A","email":"ming@example.com"}`,
		}
		h := NewBotHandler(line, repo, stateStore, vision, nil)

		if err := h.HandleImageEvent(ctx, "tok-1", "user-loading", "msg-1"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if line.loadingCalls != 1 {
			t.Fatalf("expected 1 ShowLoadingAnimation call, got %d", line.loadingCalls)
		}
		if line.lastLoadingChatID != "user-loading" {
			t.Errorf("expected chatID=user-loading, got %q", line.lastLoadingChatID)
		}
		if line.lastLoadingSeconds != 20 {
			t.Errorf("expected loadingSeconds=20, got %d", line.lastLoadingSeconds)
		}
		if line.replyCount != 1 {
			t.Errorf("expected 1 reply, got %d", line.replyCount)
		}
	})

	t.Run("ignores ShowLoadingAnimation failure and completes OCR", func(t *testing.T) {
		line := &fakeLineMessenger{
			imageBytes: makeJPEG(color.White),
			loadingErr: fmt.Errorf("line loading API 500"),
		}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		stateStore := internalmem.NewUserStateStore(nil)
		vision := &fakeVisionClient{
			singleJSON: `{"name":"林小美","title":"PM","company":"範例","address":"台北","phone":"N/A","email":"mei@example.com"}`,
		}
		h := NewBotHandler(line, repo, stateStore, vision, nil)

		if err := h.HandleImageEvent(ctx, "tok-2", "user-loading-err", "msg-2"); err != nil {
			t.Fatalf("expected loading failure to be ignored, got error: %v", err)
		}
		if line.loadingCalls != 1 {
			t.Fatalf("expected 1 ShowLoadingAnimation call, got %d", line.loadingCalls)
		}
		if len(repo.GetAllCards(ctx, "user-loading-err")) != 1 {
			t.Fatalf("expected card to be saved despite loading error")
		}
	})
}

func TestErrorRepliesDoNotLeakInternalDetails(t *testing.T) {
	ctx := context.Background()

	t.Run("single image Vision error hides internal error text", func(t *testing.T) {
		line := &fakeLineMessenger{imageBytes: makeJPEG(color.White)}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		stateStore := internalmem.NewUserStateStore(nil)
		vision := &fakeVisionClient{
			singleErr: errors.New("rpc error: secret-internal-token-xyz"),
		}
		h := NewBotHandler(line, repo, stateStore, vision, nil)

		if err := h.HandleImageEvent(ctx, "tok-1", "user-1", "msg-1"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(line.lastMsgs) != 1 || strings.Contains(line.lastMsgs[0].Text, "secret-internal-token-xyz") || strings.Contains(line.lastMsgs[0].Text, "rpc error") {
			t.Errorf("expected sanitized friendly error reply, got %+v", line.lastMsgs)
		}
	})

	t.Run("parse error hides raw Gemini response", func(t *testing.T) {
		line := &fakeLineMessenger{imageBytes: makeJPEG(color.White)}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		stateStore := internalmem.NewUserStateStore(nil)
		vision := &fakeVisionClient{
			singleJSON: "RAW_GEMINI_INTERNAL_OUTPUT_SECRET",
		}
		h := NewBotHandler(line, repo, stateStore, vision, nil)

		if err := h.HandleImageEvent(ctx, "tok-2", "user-1", "msg-2"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(line.lastMsgs) != 1 || strings.Contains(line.lastMsgs[0].Text, "RAW_GEMINI_INTERNAL_OUTPUT_SECRET") {
			t.Errorf("expected parse error reply without raw Gemini output, got %+v", line.lastMsgs)
		}
	})

	t.Run("backside enrich Vision error hides internal error text", func(t *testing.T) {
		line := &fakeLineMessenger{imageBytes: makeJPEG(color.White)}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		cid := repo.AddNamecard(ctx, models.Namecard{Name: "王大明"}, "user-1")
		stateStore := internalmem.NewUserStateStore(nil)
		stateStore.Set(ctx, "user-1", models.UserState{
			Action:    models.ActionAwaitingBacksideImage,
			CardID:    cid,
			ExpiresAt: stateStore.Now() + config.PendingBacksideTimeoutSeconds,
		})
		vision := &fakeVisionClient{
			enrichErr: errors.New("internal backend stack trace 12345"),
		}
		h := NewBotHandler(line, repo, stateStore, vision, nil)

		if err := h.HandleImageEvent(ctx, "tok-3", "user-1", "msg-3"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(line.lastMsgs) != 1 || strings.Contains(line.lastMsgs[0].Text, "12345") {
			t.Errorf("expected sanitized friendly error reply for backside enrich, got %+v", line.lastMsgs)
		}
	})
}
