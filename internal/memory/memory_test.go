package memory

import (
	"context"
	"sync"
	"testing"

	"google.golang.org/adk/session"
	"google.golang.org/genai"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/models"
)

// fakeDocStore is an in-memory fake simulating Cloud Firestore documents to verify persistence.
type fakeDocStore struct {
	mu   sync.Mutex
	docs map[string]map[string]map[string]any
}

func newFakeDocStore() *fakeDocStore {
	return &fakeDocStore{
		docs: make(map[string]map[string]map[string]any),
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
