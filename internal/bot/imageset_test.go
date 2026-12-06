package bot

import (
	"bytes"
	"context"
	"fmt"
	"image/color"
	"sync"
	"testing"
	"time"

	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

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
