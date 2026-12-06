package bot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/line/line-bot-sdk-go/v8/linebot/messaging_api"

	"github.com/kkdai/linebot-namecard-go/internal/agent"
	"github.com/kkdai/linebot-namecard-go/internal/config"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

type fakeLineMessenger struct {
	mu                 sync.Mutex
	imageBytes         []byte
	imageByMsgID       map[string][]byte
	lastToken          string
	lastMsgs           []ReplyMessage
	replyCount         int
	loadingCalls       int
	lastLoadingChatID  string
	lastLoadingSeconds int
	loadingErr         error
	contentErr         error
}

func (f *fakeLineMessenger) ReplyMessages(_ context.Context, replyToken string, msgs []ReplyMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastToken = replyToken
	f.lastMsgs = msgs
	f.replyCount++
	return nil
}

func (f *fakeLineMessenger) GetMessageContent(_ context.Context, messageID string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.contentErr != nil {
		return nil, f.contentErr
	}
	if f.imageByMsgID != nil {
		if b, ok := f.imageByMsgID[messageID]; ok {
			return b, nil
		}
	}
	return f.imageBytes, nil
}

func (f *fakeLineMessenger) ShowLoadingAnimation(_ context.Context, chatID string, loadingSeconds int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadingCalls++
	f.lastLoadingChatID = chatID
	f.lastLoadingSeconds = loadingSeconds
	return f.loadingErr
}

type fakeVisionClient struct {
	mu               sync.Mutex
	singleJSON       string
	singleJSONQueue  []string
	singleErr        error
	mergeJSON        string
	mergeErr         error
	enrichJSON       string
	enrichErr        error
	singleCall       int
	mergeCall        int
	enrichCall       int
	lastFrontBytes   []byte
	lastBackBytes    []byte
	lastExistingJSON string
}

func (v *fakeVisionClient) GenerateJSONFromImage(_ context.Context, _ []byte, _ string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.singleCall++
	if v.singleErr != nil {
		return "", v.singleErr
	}
	if len(v.singleJSONQueue) > 0 {
		out := v.singleJSONQueue[0]
		v.singleJSONQueue = v.singleJSONQueue[1:]
		return out, nil
	}
	return v.singleJSON, nil
}

func (v *fakeVisionClient) GenerateJSONFromTwoImages(_ context.Context, frontBytes, backBytes []byte, _ string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.mergeCall++
	v.lastFrontBytes = frontBytes
	v.lastBackBytes = backBytes
	if v.mergeErr != nil {
		return "", v.mergeErr
	}
	return v.mergeJSON, nil
}

func (v *fakeVisionClient) EnrichJSONWithBackside(_ context.Context, existingCardJSON string, backBytes []byte, _ string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.enrichCall++
	v.lastExistingJSON = existingCardJSON
	v.lastBackBytes = backBytes
	if v.enrichErr != nil {
		return "", v.enrichErr
	}
	return v.enrichJSON, nil
}

type fakeQueryEngine struct {
	called  int
	lastUID string
	lastMsg string
	result  *agent.SmartQueryResult
	err     error
}

func (q *fakeQueryEngine) RunQuery(_ context.Context, userID, msg string) (*agent.SmartQueryResult, error) {
	q.called++
	q.lastUID = userID
	q.lastMsg = msg
	return q.result, q.err
}

func makeJPEG(c color.Color) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 10, 10))
	for y := 0; y < 10; y++ {
		for x := 0; x < 10; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, nil)
	return buf.Bytes()
}

const (
	testCardJSON   = `{"name":"王大明","title":"工程師","company":"測試公司","address":"台北市","phone":"#886-02-1234-5678","email":"david@example.com"}`
	mergedCardJSON = `{"name":"王大明 David Wang","title":"工程師","company":"測試公司","address":"台北市","phone":"#886-02-1234-5678","email":"david@example.com"}`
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
	if !repo.UpdateNamecardMemo(ctx, cardID, "user-1", "在展場認識") {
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

func TestHandleImageEventWithSet_TimeoutFallbackSavesSingleCard(t *testing.T) {
	ctx := context.Background()
	frontBytes := makeJPEG(color.White)

	line := &fakeLineMessenger{
		imageByMsgID: map[string][]byte{
			"msg-only-one": frontBytes,
		},
	}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	vision := &fakeVisionClient{singleJSON: testCardJSON}
	h := NewBotHandler(line, repo, stateStore, vision, nil)
	h.ImageSetPairTimeout = 40 * time.Millisecond

	// Only 1 image of a Total==2 set arrives (e.g. peer went to another instance or never arrived).
	if err := h.HandleImageEventWithSet(ctx, "tok-single", "user-1", "msg-only-one", &ImageSet{ID: "set-timeout", Index: 1, Total: 2}); err != nil {
		t.Fatalf("HandleImageEventWithSet failed: %v", err)
	}
	if vision.singleCall != 1 || vision.mergeCall != 0 {
		t.Fatalf("expected 1 single OCR call and 0 merge calls after timeout, got single=%d merge=%d", vision.singleCall, vision.mergeCall)
	}
	if line.replyCount != 1 || line.lastToken != "tok-single" {
		t.Fatalf("expected 1 reply using own replyToken 'tok-single', got count=%d token=%q", line.replyCount, line.lastToken)
	}
	if len(repo.GetAllCards(ctx, "user-1")) != 1 {
		t.Fatalf("expected 1 card saved after timeout fallback, got %d", len(repo.GetAllCards(ctx, "user-1")))
	}
}

func TestHandleImageEventWithSet_ConcurrentOutOfOrderMergeRepliesOnce(t *testing.T) {
	ctx := context.Background()
	frontBytes := makeJPEG(color.White)
	backBytes := makeJPEG(color.Black)

	line := &fakeLineMessenger{
		imageByMsgID: map[string][]byte{
			"msg-front": frontBytes,
			"msg-back":  backBytes,
		},
	}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	vision := &fakeVisionClient{mergeJSON: mergedCardJSON}
	h := NewBotHandler(line, repo, stateStore, vision, nil)
	h.ImageSetPairTimeout = 2 * time.Second

	// Index=2 arrives first in a goroutine and blocks waiting for Index=1.
	var wg sync.WaitGroup
	wg.Add(2)
	errCh := make(chan error, 2)

	go func() {
		defer wg.Done()
		errCh <- h.HandleImageEventWithSet(ctx, "tok-back", "user-1", "msg-back", &ImageSet{ID: "set-ooo", Index: 2, Total: 2})
	}()

	// Wait until Index=2 has registered in pendingImageSet so out-of-order arrival is deterministic.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		h.imageSetMu.Lock()
		_, registered := h.pendingImageSet["user-1:set-ooo"]
		h.imageSetMu.Unlock()
		if registered {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	go func() {
		defer wg.Done()
		errCh <- h.HandleImageEventWithSet(ctx, "tok-front", "user-1", "msg-front", &ImageSet{ID: "set-ooo", Index: 1, Total: 2})
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("unexpected error in concurrent pairing: %v", err)
		}
	}

	if vision.mergeCall != 1 || vision.singleCall != 0 {
		t.Fatalf("expected 1 merge call and 0 single calls, got merge=%d single=%d", vision.mergeCall, vision.singleCall)
	}
	if line.replyCount != 1 {
		t.Fatalf("expected exactly 1 reply for paired images, got %d", line.replyCount)
	}
	if !bytes.Equal(vision.lastFrontBytes, frontBytes) || !bytes.Equal(vision.lastBackBytes, backBytes) {
		t.Errorf("expected images to be ordered by Index (front=Index1, back=Index2)")
	}
	cards := repo.GetAllCards(ctx, "user-1")
	if len(cards) != 1 {
		t.Fatalf("expected 1 merged card saved, got %d", len(cards))
	}
	for _, c := range cards {
		if c.Name != "王大明 David Wang" {
			t.Errorf("expected merged name '王大明 David Wang', got %q", c.Name)
		}
	}
}

func TestHandleImageEventWithSet_TwoDifferentCardsArraySavesTwoCards(t *testing.T) {
	ctx := context.Background()
	img1 := makeJPEG(color.White)
	img2 := makeJPEG(color.Black)

	line := &fakeLineMessenger{
		imageByMsgID: map[string][]byte{
			"msg-a": img1,
			"msg-b": img2,
		},
	}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	twoDifferentCardsJSON := `[
		{"name":"王大明","title":"工程師","company":"甲公司","address":"台北市","phone":"#886-02-1111-1111","email":"a@comp-a.com"},
		{"name":"陳小美","title":"經理","company":"乙公司","address":"新竹市","phone":"#886-03-2222-2222","email":"b@comp-b.com"}
	]`
	vision := &fakeVisionClient{mergeJSON: twoDifferentCardsJSON}
	h := NewBotHandler(line, repo, stateStore, vision, nil)
	h.ImageSetPairTimeout = 2 * time.Second

	var wg sync.WaitGroup
	wg.Add(2)
	errCh := make(chan error, 2)
	go func() {
		defer wg.Done()
		errCh <- h.HandleImageEventWithSet(ctx, "tok-a", "user-1", "msg-a", &ImageSet{ID: "set-diff", Index: 1, Total: 2})
	}()
	go func() {
		defer wg.Done()
		errCh <- h.HandleImageEventWithSet(ctx, "tok-b", "user-1", "msg-b", &ImageSet{ID: "set-diff", Index: 2, Total: 2})
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("unexpected error in two-different-cards imageSet: %v", err)
		}
	}

	if vision.mergeCall != 1 {
		t.Fatalf("expected 1 two-image Vision call, got %d", vision.mergeCall)
	}
	cards := repo.GetAllCards(ctx, "user-1")
	if len(cards) != 2 {
		t.Fatalf("expected 2 separate cards saved when Gemini returns JSON array, got %d", len(cards))
	}
	if line.replyCount != 1 {
		t.Fatalf("expected 1 reply containing both cards, got %d", line.replyCount)
	}
	if len(line.lastMsgs) != 3 || line.lastMsgs[0].Type != "flex" || line.lastMsgs[1].Type != "flex" || line.lastMsgs[2].Type != "text" {
		t.Errorf("expected 2 flex messages + 1 summary text (<= 5 LINE limit), got %+v", line.lastMsgs)
	}

	// Also verify Total > 2 is treated as independent batch cards
	vision.singleJSONQueue = []string{
		`{"name":"批次1","title":"T1","company":"C1","address":"A1","phone":"P1","email":"b1@example.com"}`,
		`{"name":"批次2","title":"T2","company":"C2","address":"A2","phone":"P2","email":"b2@example.com"}`,
		`{"name":"批次3","title":"T3","company":"C3","address":"A3","phone":"P3","email":"b3@example.com"}`,
	}
	for i := 1; i <= 3; i++ {
		if err := h.HandleImageEventWithSet(ctx, fmt.Sprintf("tok-b%d", i), "user-3", "msg-a", &ImageSet{ID: "set-3", Index: i, Total: 3}); err != nil {
			t.Fatalf("batch image %d failed: %v", i, err)
		}
	}
	if len(repo.GetAllCards(ctx, "user-3")) != 3 {
		t.Fatalf("expected 3 independent cards for Total==3, got %d", len(repo.GetAllCards(ctx, "user-3")))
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

func TestHandleImageEventWithSet_AwaitingBacksideAndImageSetSimultaneous(t *testing.T) {
	ctx := context.Background()
	frontBytes := makeJPEG(color.White)
	backBytes := makeJPEG(color.Black)

	line := &fakeLineMessenger{
		imageByMsgID: map[string][]byte{
			"msg-front": frontBytes,
			"msg-back":  backBytes,
		},
	}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	existingID := repo.AddNamecard(ctx, models.Namecard{
		CardID: "card-existing",
		Name:   "既有聯絡人",
		Email:  "existing@example.com",
	}, "user-1")

	stateStore := internalmem.NewUserStateStore(nil)
	vision := &fakeVisionClient{mergeJSON: mergedCardJSON}
	h := NewBotHandler(line, repo, stateStore, vision, nil)
	h.ImageSetPairTimeout = 2 * time.Second

	// Enter awaiting_backside_image for card-existing
	if err := h.HandlePostbackEvent(ctx, "tok-pb", "user-1", "action=add_backside&card_id="+existingID); err != nil {
		t.Fatalf("add_backside failed: %v", err)
	}

	// Send a 2-image imageSet concurrently while in awaiting_backside_image state
	var wg sync.WaitGroup
	wg.Add(2)
	errCh := make(chan error, 2)
	go func() {
		defer wg.Done()
		errCh <- h.HandleImageEventWithSet(ctx, "tok-1", "user-1", "msg-front", &ImageSet{ID: "set-sim", Index: 1, Total: 2})
	}()
	go func() {
		defer wg.Done()
		errCh <- h.HandleImageEventWithSet(ctx, "tok-2", "user-1", "msg-back", &ImageSet{ID: "set-sim", Index: 2, Total: 2})
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	if _, ok := stateStore.Get(ctx, "user-1"); ok {
		t.Errorf("expected awaiting_backside_image state to be cleared")
	}
	if vision.enrichCall != 0 || vision.mergeCall != 1 {
		t.Errorf("expected enrichCall=0 and mergeCall=1, got enrich=%d merge=%d", vision.enrichCall, vision.mergeCall)
	}
	if len(repo.GetAllCards(ctx, "user-1")) != 2 {
		t.Fatalf("expected 2 cards (existing card intact + new merged card), got %d", len(repo.GetAllCards(ctx, "user-1")))
	}
}

func TestHandleImageEventWithSet_LateSecondImageAfterTimeoutSavesAsSingleCard(t *testing.T) {
	ctx := context.Background()
	img1 := makeJPEG(color.White)
	img2 := makeJPEG(color.Black)

	line := &fakeLineMessenger{
		imageByMsgID: map[string][]byte{
			"msg-1": img1,
			"msg-2": img2,
		},
	}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	vision := &fakeVisionClient{
		singleJSONQueue: []string{
			`{"name":"第一張","title":"工程師","company":"甲公司","address":"台北市","phone":"#886-02-1111-1111","email":"first@example.com"}`,
			`{"name":"第二張","title":"經理","company":"乙公司","address":"新竹市","phone":"#886-03-2222-2222","email":"second@example.com"}`,
		},
	}
	h := NewBotHandler(line, repo, stateStore, vision, nil)
	h.ImageSetPairTimeout = 40 * time.Millisecond

	// First image arrives and times out -> falls back to single card save
	if err := h.HandleImageEventWithSet(ctx, "tok-1", "user-1", "msg-1", &ImageSet{ID: "set-late", Index: 1, Total: 2}); err != nil {
		t.Fatalf("first image failed: %v", err)
	}
	// Second image arrives late after first already timed out -> must not panic and must save as single card
	if err := h.HandleImageEventWithSet(ctx, "tok-2", "user-1", "msg-2", &ImageSet{ID: "set-late", Index: 2, Total: 2}); err != nil {
		t.Fatalf("late second image failed: %v", err)
	}

	if vision.singleCall != 2 || vision.mergeCall != 0 {
		t.Fatalf("expected singleCall=2 and mergeCall=0, got single=%d merge=%d", vision.singleCall, vision.mergeCall)
	}
	if line.replyCount != 2 {
		t.Fatalf("expected 2 replies (one per card), got %d", line.replyCount)
	}
	if len(repo.GetAllCards(ctx, "user-1")) != 2 {
		t.Fatalf("expected 2 saved cards, got %d", len(repo.GetAllCards(ctx, "user-1")))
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

type failingCardStore struct {
	mu               sync.Mutex
	cards            map[string]map[string]models.Namecard
	idSeq            int
	setErr           error
	failAfterN       int // if > 0, fail SetCard after this many successful calls
	setSuccessN      int
	deleteErr        error
	deleteFailAfterN int // if > 0, fail DeleteCard after this many successful calls
	deleteSuccessN   int
}

func newFailingCardStore() *failingCardStore {
	return &failingCardStore{
		cards: make(map[string]map[string]models.Namecard),
	}
}

func (f *failingCardStore) GetUserCards(_ context.Context, userID string) (map[string]models.Namecard, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]models.Namecard, len(f.cards[userID]))
	for k, v := range f.cards[userID] {
		out[k] = v
	}
	return out, nil
}

func (f *failingCardStore) GetCard(_ context.Context, userID, cardID string) (*models.Namecard, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.cards[userID][cardID]
	if !ok {
		return nil, nil
	}
	copied := c
	return &copied, nil
}

func (f *failingCardStore) NewCardID(_ string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.idSeq++
	return fmt.Sprintf("fs-card-%d", f.idSeq)
}

func (f *failingCardStore) SetCard(_ context.Context, userID, cardID string, card models.Namecard) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setErr != nil {
		if f.failAfterN <= 0 || f.setSuccessN >= f.failAfterN {
			return f.setErr
		}
	}
	if f.cards[userID] == nil {
		f.cards[userID] = make(map[string]models.Namecard)
	}
	f.cards[userID][cardID] = card
	f.setSuccessN++
	return nil
}

func (f *failingCardStore) DeleteCard(_ context.Context, userID, cardID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		if f.deleteFailAfterN <= 0 || f.deleteSuccessN >= f.deleteFailAfterN {
			return f.deleteErr
		}
	}
	delete(f.cards[userID], cardID)
	f.deleteSuccessN++
	return nil
}

func (f *failingCardStore) IsMigratedFromRTDB(_ context.Context, _ string) (bool, error) {
	return true, nil
}

func (f *failingCardStore) MarkMigratedFromRTDB(_ context.Context, _ string, _ time.Time) error {
	return nil
}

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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestReadLimitedBody_AndSDKLineMessengerLimit(t *testing.T) {
	t.Run("readLimitedBody enforces byte limit", func(t *testing.T) {
		exact := bytes.Repeat([]byte("a"), 16)
		got, err := readLimitedBody(bytes.NewReader(exact), 16)
		if err != nil || len(got) != 16 {
			t.Fatalf("expected 16 bytes without error, got len=%d err=%v", len(got), err)
		}

		over := bytes.Repeat([]byte("a"), 17)
		if _, err := readLimitedBody(bytes.NewReader(over), 16); !errors.Is(err, ErrImageTooLarge) {
			t.Fatalf("expected ErrImageTooLarge for 17 bytes with limit 16, got %v", err)
		}
	})

	t.Run("SDKLineMessenger enforces MaxImageBytes and respects ctx", func(t *testing.T) {
		var sawCtx atomic.Bool
		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if err := req.Context().Err(); err != nil {
					return nil, err
				}
				sawCtx.Store(true)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"image/jpeg"}},
					Body:       io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("x"), 64))),
				}, nil
			}),
		}

		blobAPI, err := messaging_api.NewMessagingApiBlobAPI(
			"test-token",
			messaging_api.WithBlobHTTPClient(client),
		)
		if err != nil {
			t.Fatalf("NewMessagingApiBlobAPI failed: %v", err)
		}
		m := &SDKLineMessenger{
			BlobApi:       blobAPI,
			MaxImageBytes: 32,
		}

		if _, err := m.GetMessageContent(context.Background(), "msg-big"); !errors.Is(err, ErrImageTooLarge) {
			t.Fatalf("expected ErrImageTooLarge, got %v", err)
		}
		if !sawCtx.Load() {
			t.Fatalf("expected custom HTTP transport to be called")
		}

		// Cancelled ctx should fail without hanging
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		m.MaxImageBytes = 1024
		if _, err := m.GetMessageContent(cancelledCtx, "msg-cancel"); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on cancelled context, got %v", err)
		}
	})

	t.Run("HandleImageEvent replies friendly message when image exceeds limit", func(t *testing.T) {
		ctx := context.Background()
		line := &fakeLineMessenger{
			contentErr: fmt.Errorf("%w (limit 20MB)", ErrImageTooLarge),
		}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		stateStore := internalmem.NewUserStateStore(nil)
		vision := &fakeVisionClient{singleJSON: testCardJSON}
		h := NewBotHandler(line, repo, stateStore, vision, nil)

		if err := h.HandleImageEvent(ctx, "tok-big", "user-1", "msg-big"); err != nil {
			t.Fatalf("expected friendly reply without returning error, got %v", err)
		}
		if vision.singleCall != 0 {
			t.Errorf("expected vision not to be called when image is too large, got %d calls", vision.singleCall)
		}
		if len(line.lastMsgs) != 1 || !strings.Contains(line.lastMsgs[0].Text, "圖片檔案過大") {
			t.Errorf("expected friendly size limit reply, got %+v", line.lastMsgs)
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
