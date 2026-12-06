package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/adk/session"
	"google.golang.org/genai"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/models"
)

// fakeDocStore is an in-memory fake simulating Cloud Firestore documents to verify persistence.
type fakeDocStore struct {
	mu         sync.Mutex
	docs       map[string]map[string]map[string]any
	loadCounts map[string]int
	loadErr    error
}

func newFakeDocStore() *fakeDocStore {
	return &fakeDocStore{
		docs:       make(map[string]map[string]map[string]any),
		loadCounts: make(map[string]int),
	}
}

func (f *fakeDocStore) SaveDoc(_ context.Context, collection, docID string, data map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.docs[collection] == nil {
		f.docs[collection] = make(map[string]map[string]any)
	}
	f.docs[collection][docID] = data
	return nil
}

func (f *fakeDocStore) LoadDoc(_ context.Context, collection, docID string) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadCounts[docID]++
	if f.loadErr != nil {
		return nil, f.loadErr
	}
	if f.docs[collection] == nil {
		return nil, nil
	}
	return f.docs[collection][docID], nil
}

func (f *fakeDocStore) DeleteDoc(_ context.Context, collection, docID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.docs[collection] != nil {
		delete(f.docs[collection], docID)
	}
	return nil
}

func (f *fakeDocStore) ListDocs(_ context.Context, collection string) (map[string]map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.docs[collection], nil
}

func TestUserStateStore_SharedMemoryAndFirestorePersistence(t *testing.T) {
	ctx := context.Background()
	firestoreBacking := newFakeDocStore()

	// Instance 1 writes user state
	now := 500.0
	store1 := NewUserStateStore(firestoreBacking)
	store1.NowFunc = func() float64 { return now }
	store1.Set(ctx, "user-1", models.UserState{
		Action:    models.ActionAwaitingBacksideImage,
		CardID:    "card-abc",
		ExpiresAt: 1000,
	})

	// Instance 2 (simulating another Cloud Run instance or restart) reads from Firestore
	store2 := NewUserStateStore(firestoreBacking)
	store2.NowFunc = func() float64 { return now }
	st, ok := store2.Get(ctx, "user-1")
	if !ok {
		t.Fatalf("expected user-1 state to be hydrated from Firestore")
	}
	if st.Action != models.ActionAwaitingBacksideImage || st.CardID != "card-abc" {
		t.Errorf("unexpected hydrated state: %+v", st)
	}

	// Sweep expired states
	store2.SweepExpiredStates(ctx, 2000)
	if _, ok := store2.Get(ctx, "user-1"); ok {
		t.Errorf("expected expired state to be swept from both memory and Firestore")
	}
}

func TestUserStateStore_GetExpiresAndDeletes(t *testing.T) {
	ctx := context.Background()

	t.Run("expired in memory cache is deleted from memory and Firestore", func(t *testing.T) {
		backing := newFakeDocStore()
		now := 1000.0
		store := NewUserStateStore(backing)
		store.NowFunc = func() float64 { return now }

		store.Set(ctx, "user-1", models.UserState{
			Action:    models.ActionEditingField,
			CardID:    "card-1",
			Field:     "phone",
			ExpiresAt: 1600,
		})

		if _, ok := store.Get(ctx, "user-1"); !ok {
			t.Fatalf("expected state to exist before expiry")
		}

		// Advance past ExpiresAt
		now = 1600.0
		if _, ok := store.Get(ctx, "user-1"); ok {
			t.Fatalf("expected expired state to be treated as non-existent")
		}
		doc, _ := backing.LoadDoc(ctx, config.FirestoreUserStateCollection, "user-1")
		if doc != nil {
			t.Errorf("expected expired state to be deleted from Firestore, got %+v", doc)
		}
	})

	t.Run("expired in Firestore on cold start is deleted", func(t *testing.T) {
		backing := newFakeDocStore()
		store1 := NewUserStateStore(backing)
		store1.Set(ctx, "user-2", models.UserState{
			Action:    models.ActionAddingMemo,
			CardID:    "card-2",
			ExpiresAt: 1500,
		})

		store2 := NewUserStateStore(backing)
		store2.NowFunc = func() float64 { return 2000 }
		if _, ok := store2.Get(ctx, "user-2"); ok {
			t.Fatalf("expected expired Firestore state to be treated as non-existent")
		}
		doc, _ := backing.LoadDoc(ctx, config.FirestoreUserStateCollection, "user-2")
		if doc != nil {
			t.Errorf("expected expired Firestore state to be deleted, got %+v", doc)
		}
	})

	t.Run("legacy state with ExpiresAt==0 is treated as expired and deleted", func(t *testing.T) {
		backing := newFakeDocStore()
		store1 := NewUserStateStore(backing)
		store1.Set(ctx, "user-legacy-mem", models.UserState{
			Action: models.ActionEditingField,
			CardID: "card-legacy",
			Field:  "phone",
		})
		if _, ok := store1.Get(ctx, "user-legacy-mem"); ok {
			t.Fatalf("expected legacy in-memory state with ExpiresAt==0 to be ignored")
		}
		if doc, _ := backing.LoadDoc(ctx, config.FirestoreUserStateCollection, "user-legacy-mem"); doc != nil {
			t.Errorf("expected legacy in-memory state to be deleted from Firestore, got %+v", doc)
		}

		// Also verify cold-start hydration of legacy Firestore document
		store1.Set(ctx, "user-legacy-fs", models.UserState{
			Action: models.ActionAddingMemo,
			CardID: "card-legacy-fs",
		})
		store2 := NewUserStateStore(backing)
		if _, ok := store2.Get(ctx, "user-legacy-fs"); ok {
			t.Fatalf("expected legacy Firestore state with ExpiresAt==0 to be ignored")
		}
		if doc, _ := backing.LoadDoc(ctx, config.FirestoreUserStateCollection, "user-legacy-fs"); doc != nil {
			t.Errorf("expected legacy Firestore state to be deleted, got %+v", doc)
		}
	})
}

func TestUserStateStore_SweepExpiredStatesIncludesLegacyZeroExpiresAt(t *testing.T) {
	ctx := context.Background()
	backing := newFakeDocStore()
	now := 1000.0
	store := NewUserStateStore(backing)
	store.NowFunc = func() float64 { return now }

	store.Set(ctx, "legacy-user", models.UserState{
		Action: models.ActionAddingMemo,
		CardID: "card-1",
	})
	store.Set(ctx, "expired-user", models.UserState{
		Action:    models.ActionEditingField,
		CardID:    "card-2",
		Field:     "phone",
		ExpiresAt: 900,
	})
	store.Set(ctx, "active-user", models.UserState{
		Action:    models.ActionPendingUpdate,
		CardID:    "card-3",
		ExpiresAt: 1600,
	})

	store.SweepExpiredStates(ctx, now)

	if doc, _ := backing.LoadDoc(ctx, config.FirestoreUserStateCollection, "legacy-user"); doc != nil {
		t.Errorf("expected legacy-user (ExpiresAt==0) to be swept from Firestore")
	}
	if doc, _ := backing.LoadDoc(ctx, config.FirestoreUserStateCollection, "expired-user"); doc != nil {
		t.Errorf("expected expired-user to be swept from Firestore")
	}
	st, ok := store.Get(ctx, "active-user")
	if !ok || st.CardID != "card-3" {
		t.Errorf("expected active-user to remain after sweep, got %+v (ok=%v)", st, ok)
	}
}

func TestFirestoreSessionService_PersistenceAndHydration(t *testing.T) {
	ctx := context.Background()
	firestoreBacking := newFakeDocStore()

	svc1 := NewFirestoreSessionService(firestoreBacking)
	createResp, err := svc1.Create(ctx, &session.CreateRequest{
		AppName:   "namecard_bot_app",
		UserID:    "user-1",
		SessionID: "user-1",
		State: map[string]any{
			"last_card_id": "card-999",
		},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	ev := session.NewEventWithContext(ctx, "inv-1")
	ev.Author = "user"
	ev.Content = genai.NewContentFromText("找王大明", genai.RoleUser)
	if err := svc1.AppendEvent(ctx, createResp.Session, ev); err != nil {
		t.Fatalf("AppendEvent failed: %v", err)
	}

	// Create a new service instance (cold start) backed by the same Firestore store
	svc2 := NewFirestoreSessionService(firestoreBacking)
	getResp, err := svc2.Get(ctx, &session.GetRequest{
		AppName:   "namecard_bot_app",
		UserID:    "user-1",
		SessionID: "user-1",
	})
	if err != nil {
		t.Fatalf("expected session to hydrate from Firestore on cold start, got error: %v", err)
	}
	val, err := getResp.Session.State().Get("last_card_id")
	if err != nil || val != "card-999" {
		t.Errorf("expected state last_card_id='card-999', got %v (err=%v)", val, err)
	}
	if getResp.Session.Events().Len() != 1 {
		t.Errorf("expected 1 hydrated event, got %d", getResp.Session.Events().Len())
	}
}

func TestFirestoreSessionService_BoundedPersistenceAndAtomicFunctionPairs(t *testing.T) {
	ctx := context.Background()
	backing := newFakeDocStore()

	svc := NewFirestoreSessionService(backing)
	svc.MaxEvents = 8
	svc.MaxPayloadBytes = 4096

	createResp, err := svc.Create(ctx, &session.CreateRequest{
		AppName:   "namecard_bot_app",
		UserID:    "user-long",
		SessionID: "sess-long",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	docID := sessionDocKey("namecard_bot_app", "user-long", "sess-long")

	// Append 10 turns, each with 4 events: user -> function_call -> function_response -> model text
	for i := 0; i < 10; i++ {
		invID := fmt.Sprintf("inv-%d", i)
		turnEvents := []*session.Event{
			{
				InvocationID: invID,
				Author:       "user",
				LLMResponse:  session.NewEventWithContext(ctx, invID).LLMResponse,
			},
			session.NewEventWithContext(ctx, invID),
			session.NewEventWithContext(ctx, invID),
			session.NewEventWithContext(ctx, invID),
		}
		turnEvents[0].Content = genai.NewContentFromText(fmt.Sprintf("查詢第 %d 次", i), genai.RoleUser)
		turnEvents[1].Author = "namecard_agent"
		turnEvents[1].Content = &genai.Content{
			Role: genai.RoleModel,
			Parts: []*genai.Part{
				genai.NewPartFromFunctionCall("search_namecards", map[string]any{"query": fmt.Sprintf("q-%d", i)}),
			},
		}
		turnEvents[2].Author = "namecard_agent"
		turnEvents[2].Content = &genai.Content{
			Role: genai.RoleUser,
			Parts: []*genai.Part{
				genai.NewPartFromFunctionResponse("search_namecards", map[string]any{
					"result": strings.Repeat("名片資料內容", 40),
					"turn":   i,
				}),
			},
		}
		turnEvents[3].Author = "namecard_agent"
		turnEvents[3].Content = genai.NewContentFromText(fmt.Sprintf("回覆第 %d 次", i), genai.RoleModel)

		for _, ev := range turnEvents {
			if err := svc.AppendEvent(ctx, createResp.Session, ev); err != nil {
				t.Fatalf("AppendEvent turn %d failed: %v", i, err)
			}
		}

		// Verify persisted payload never exceeds MaxPayloadBytes
		rawDoc, _ := backing.LoadDoc(ctx, config.FirestoreADKSessionCollection, docID)
		payloadJSON, _ := rawDoc["payload_json"].(string)
		if len(payloadJSON) > svc.MaxPayloadBytes {
			t.Fatalf("turn %d: payload_json size %d exceeds cap %d", i, len(payloadJSON), svc.MaxPayloadBytes)
		}
	}

	// Hydrate on a fresh cold-start service and verify event count & unbroken function_call/response pairs
	svcCold := NewFirestoreSessionService(backing)
	gotResp, err := svcCold.Get(ctx, &session.GetRequest{
		AppName:   "namecard_bot_app",
		UserID:    "user-long",
		SessionID: "sess-long",
	})
	if err != nil {
		t.Fatalf("cold start Get failed: %v", err)
	}

	var hydrated []*session.Event
	for ev := range gotResp.Session.Events().All() {
		hydrated = append(hydrated, ev)
	}
	if len(hydrated) == 0 || len(hydrated) > svc.MaxEvents {
		t.Fatalf("expected 1..%d hydrated events, got %d", svc.MaxEvents, len(hydrated))
	}
	if eventHasFunctionResponse(hydrated[0]) {
		t.Fatalf("hydrated history must not start with orphaned function_response")
	}
	for i, ev := range hydrated {
		if eventHasFunctionCall(ev) {
			if i+1 >= len(hydrated) || !eventHasFunctionResponse(hydrated[i+1]) {
				t.Fatalf("function_call at index %d was split from its function_response (len=%d)", i, len(hydrated))
			}
		}
		if eventHasFunctionResponse(ev) {
			if i == 0 || !eventHasFunctionCall(hydrated[i-1]) {
				t.Fatalf("function_response at index %d has no preceding function_call", i)
			}
		}
	}

	// Also verify empty InvocationID still keeps function_call/response paired when trimming
	untaggedDoc := persistedSessionDoc{
		AppName:   "namecard_bot_app",
		UserID:    "u",
		SessionID: "s",
		Events: []*session.Event{
			{Content: genai.NewContentFromText("old user msg", genai.RoleUser)},
			{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{genai.NewPartFromFunctionCall("fn1", map[string]any{})}}},
			{Content: &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromFunctionResponse("fn1", map[string]any{"ok": true})}}},
			{Content: genai.NewContentFromText("recent reply", genai.RoleModel)},
		},
	}
	// Cap at 2 events: dropping [old user msg] leaves 3 (>2), dropping [fn1 call + fn1 resp] together leaves [recent reply] (1 event), never an orphan!
	raw, err := marshalBoundedSessionDoc(untaggedDoc, 2, 1024*1024)
	if err != nil {
		t.Fatalf("marshalBoundedSessionDoc failed: %v", err)
	}
	var decoded persistedSessionDoc
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if len(decoded.Events) != 1 || eventHasFunctionCall(decoded.Events[0]) || eventHasFunctionResponse(decoded.Events[0]) {
		t.Errorf("expected orphaned call/response to never appear after trim, got %d events", len(decoded.Events))
	}
}

type blockingDocStore struct {
	*fakeDocStore
	blockDocSubstr string
	slowStarted    chan struct{}
	releaseSlow    chan struct{}
	once           sync.Once
}

func (b *blockingDocStore) SaveDoc(ctx context.Context, collection, docID string, data map[string]any) error {
	if strings.Contains(docID, b.blockDocSubstr) {
		b.once.Do(func() {
			close(b.slowStarted)
		})
		<-b.releaseSlow
	}
	return b.fakeDocStore.SaveDoc(ctx, collection, docID, data)
}

func TestFirestoreSessionService_PerSessionLockingNoCrossUserBlocking(t *testing.T) {
	ctx := context.Background()
	store := &blockingDocStore{
		fakeDocStore:   newFakeDocStore(),
		blockDocSubstr: "user-slow",
		slowStarted:    make(chan struct{}),
		releaseSlow:    make(chan struct{}),
	}
	svc := NewFirestoreSessionService(store)

	slowDone := make(chan error, 1)
	go func() {
		_, err := svc.Create(ctx, &session.CreateRequest{
			AppName:   "namecard_bot_app",
			UserID:    "user-slow",
			SessionID: "sess-slow",
		})
		slowDone <- err
	}()

	// Wait until user-slow is blocked inside SaveDoc
	select {
	case <-store.slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for user-slow to enter SaveDoc")
	}

	// While user-slow is blocked in Firestore I/O, user-fast must complete without blocking
	fastDone := make(chan error, 1)
	go func() {
		resp, err := svc.Create(ctx, &session.CreateRequest{
			AppName:   "namecard_bot_app",
			UserID:    "user-fast",
			SessionID: "sess-fast",
		})
		if err != nil {
			fastDone <- err
			return
		}
		ev := session.NewEventWithContext(ctx, "inv-fast")
		ev.Author = "user"
		ev.Content = genai.NewContentFromText("hello", genai.RoleUser)
		fastDone <- svc.AppendEvent(ctx, resp.Session, ev)
	}()

	select {
	case err := <-fastDone:
		if err != nil {
			t.Fatalf("user-fast failed while user-slow was blocked: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(store.releaseSlow)
		t.Fatal("user-fast was blocked by user-slow's Firestore I/O (global lock regression)")
	}

	close(store.releaseSlow)
	if err := <-slowDone; err != nil {
		t.Fatalf("user-slow failed after release: %v", err)
	}

	// Verify sessionLocks entries are cleaned up once no operations are in flight
	if err := svc.Delete(ctx, &session.DeleteRequest{
		AppName:   "namecard_bot_app",
		UserID:    "user-slow",
		SessionID: "sess-slow",
	}); err != nil {
		t.Fatalf("Delete user-slow failed: %v", err)
	}
	svc.locksMu.Lock()
	remainingLocks := len(svc.sessionLocks)
	svc.locksMu.Unlock()
	if remainingLocks != 0 {
		t.Errorf("expected sessionLocks map to be empty when idle, got %d entries", remainingLocks)
	}
}

func TestFirestoreDocStore_LoadDocNotFoundReturnsNilWithoutLoggingError(t *testing.T) {
	ctx := context.Background()

	t.Run("NotFound returns (nil, nil) and UserStateStore.Get logs no error", func(t *testing.T) {
		var logBuf bytes.Buffer
		origOut := log.Writer()
		log.SetOutput(&logBuf)
		defer log.SetOutput(origOut)

		loadCalls := 0
		docStore := &FirestoreDocStore{
			getDoc: func(_ context.Context, _, _ string) (map[string]any, error) {
				loadCalls++
				return nil, status.Error(codes.NotFound, "document not found")
			},
		}

		data, err := docStore.LoadDoc(ctx, config.FirestoreUserStateCollection, "missing-user")
		if err != nil || data != nil {
			t.Fatalf("expected (nil, nil) on codes.NotFound, got (%v, %v)", data, err)
		}

		stateStore := NewUserStateStore(docStore)
		if _, ok := stateStore.Get(ctx, "missing-user"); ok {
			t.Fatalf("expected no state for missing-user")
		}
		if strings.Contains(logBuf.String(), "LoadDoc failed") {
			t.Errorf("expected no LoadDoc error log on NotFound, got: %s", logBuf.String())
		}
		if loadCalls != 2 {
			t.Errorf("expected 2 LoadDoc calls total (1 direct + 1 via Get), got %d", loadCalls)
		}
	})

	t.Run("non-NotFound error is returned and logged without poisoning negative cache", func(t *testing.T) {
		var logBuf bytes.Buffer
		origOut := log.Writer()
		log.SetOutput(&logBuf)
		defer log.SetOutput(origOut)

		loadCalls := 0
		docStore := &FirestoreDocStore{
			getDoc: func(_ context.Context, _, _ string) (map[string]any, error) {
				loadCalls++
				return nil, status.Error(codes.Unavailable, "firestore unavailable")
			},
		}

		stateStore := NewUserStateStore(docStore)
		if _, ok := stateStore.Get(ctx, "err-user"); ok {
			t.Fatalf("expected false on Firestore error")
		}
		if !strings.Contains(logBuf.String(), "LoadDoc failed") {
			t.Errorf("expected LoadDoc error log on Unavailable, got: %q", logBuf.String())
		}
		// Second Get must retry Firestore because transient errors must not be negatively cached
		if _, ok := stateStore.Get(ctx, "err-user"); ok {
			t.Fatalf("expected false on second Firestore error")
		}
		if loadCalls != 2 {
			t.Errorf("expected transient error not to be negatively cached (want 2 calls, got %d)", loadCalls)
		}
	})
}

func TestUserStateStore_NegativeCache(t *testing.T) {
	ctx := context.Background()
	backing := newFakeDocStore()
	now := 1000.0
	store := NewUserStateStore(backing)
	store.NowFunc = func() float64 { return now }
	store.NegativeCacheTTL = 60 * time.Second

	// 1. First Get misses memory and hits Firestore once, then caches absence
	if _, ok := store.Get(ctx, "user-none"); ok {
		t.Fatalf("expected no state for user-none")
	}
	if backing.loadCounts["user-none"] != 1 {
		t.Fatalf("expected 1 Firestore LoadDoc on initial miss, got %d", backing.loadCounts["user-none"])
	}

	// Subsequent Gets within TTL must NOT hit Firestore
	now = 1030.0
	if _, ok := store.Get(ctx, "user-none"); ok {
		t.Fatalf("expected negative cache hit to return false")
	}
	if _, ok := store.Get(ctx, "user-none"); ok {
		t.Fatalf("expected negative cache hit to return false")
	}
	if backing.loadCounts["user-none"] != 1 {
		t.Errorf("expected negative cache to suppress Firestore LoadDoc, got %d calls", backing.loadCounts["user-none"])
	}

	// 2. Advancing past NegativeCacheTTL expires negative cache and re-queries Firestore
	now = 1060.0
	if _, ok := store.Get(ctx, "user-none"); ok {
		t.Fatalf("expected no state after negative cache expiry")
	}
	if backing.loadCounts["user-none"] != 2 {
		t.Errorf("expected Firestore LoadDoc after negative cache expiry, got %d calls", backing.loadCounts["user-none"])
	}

	// 3. Set clears negative cache and returns active state
	store.Set(ctx, "user-none", models.UserState{
		Action:    models.ActionAddingMemo,
		CardID:    "card-1",
		ExpiresAt: now + 300,
	})
	st, ok := store.Get(ctx, "user-none")
	if !ok || st.CardID != "card-1" {
		t.Fatalf("expected active state after Set, got %+v (ok=%v)", st, ok)
	}
	if backing.loadCounts["user-none"] != 2 {
		t.Errorf("expected memory hit after Set, got %d LoadDoc calls", backing.loadCounts["user-none"])
	}

	// 4. Delete updates negative cache so immediate Get does NOT hit Firestore
	store.Delete(ctx, "user-none")
	if _, ok := store.Get(ctx, "user-none"); ok {
		t.Fatalf("expected no state after Delete")
	}
	if backing.loadCounts["user-none"] != 2 {
		t.Errorf("expected Delete to populate negative cache and skip Firestore LoadDoc, got %d calls", backing.loadCounts["user-none"])
	}
}
