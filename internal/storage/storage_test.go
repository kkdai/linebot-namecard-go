package storage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	gcs "cloud.google.com/go/storage"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/models"
)

func TestStoreRepository_CRUDAndStatistics(t *testing.T) {
	ctx := context.Background()
	repo := NewStoreRepository(nil, nil, nil, "test-bucket")

	card1 := models.Namecard{
		Name:      "王大明",
		Title:     "工程師",
		Company:   "Google",
		Email:     "daming@google.com",
		Phone:     "#886-02-1234-5678",
		CreatedAt: time.Now().Format(time.RFC3339),
	}
	cid1 := repo.AddNamecard(ctx, card1, "user-1")
	if cid1 == "" {
		t.Fatalf("expected non-empty cardID")
	}

	// Duplicate detection by email
	if existingID := repo.CheckIfCardExists(ctx, card1, "user-1"); existingID != cid1 {
		t.Errorf("expected existing card ID %q, got %q", cid1, existingID)
	}

	// Update field & memo
	if !repo.UpdateNamecardField(ctx, "user-1", cid1, "title", "資深工程師") {
		t.Errorf("expected UpdateNamecardField to succeed")
	}
	if !repo.UpdateNamecardMemo(ctx, cid1, "user-1", "在 GDG 活動認識") {
		t.Errorf("expected UpdateNamecardMemo to succeed")
	}

	updated := repo.GetCardByID(ctx, "user-1", cid1)
	if updated == nil || updated.Title != "資深工程師" || updated.Memo != "在 GDG 活動認識" {
		t.Errorf("unexpected updated card: %+v", updated)
	}

	// UpdateNamecard preserves CardID, Memo, and CreatedAt
	origCreatedAt := updated.CreatedAt
	if !repo.UpdateNamecard(ctx, "user-1", cid1, models.Namecard{
		Name:    "王大明 David Wang",
		Title:   "Staff Engineer",
		Company: "Google Taiwan",
		Address: "台北市信義區",
		Phone:   "#886-02-1234-5678",
		Email:   "daming@google.com",
	}) {
		t.Errorf("expected UpdateNamecard to succeed")
	}
	enriched := repo.GetCardByID(ctx, "user-1", cid1)
	if enriched == nil || enriched.Name != "王大明 David Wang" || enriched.Memo != "在 GDG 活動認識" || enriched.CreatedAt != origCreatedAt || enriched.CardID != cid1 {
		t.Errorf("expected UpdateNamecard to update fields while preserving memo/created_at/card_id, got %+v", enriched)
	}

	// Add duplicate email card and test RemoveRedundantData
	repo.AddNamecard(ctx, card1, "user-1")
	if len(repo.GetAllCards(ctx, "user-1")) != 2 {
		t.Fatalf("expected 2 cards before deduplication")
	}
	repo.RemoveRedundantData(ctx, "user-1")
	if len(repo.GetAllCards(ctx, "user-1")) != 1 {
		t.Errorf("expected 1 card after RemoveRedundantData, got %d", len(repo.GetAllCards(ctx, "user-1")))
	}

	stats := repo.GetNamecardStatistics(ctx, "user-1")
	if stats.Total != 1 || stats.ThisMonth != 1 || !strings.Contains(stats.TopCompany, "Google") {
		t.Errorf("unexpected statistics: %+v", stats)
	}
}

func TestStoreRepository_CheckIfCardExists_Normalized(t *testing.T) {
	ctx := context.Background()
	repo := NewStoreRepository(nil, nil, nil, "test-bucket")
	const userID = "user-norm"

	cidEmail := repo.AddNamecard(ctx, models.Namecard{
		Name:    "David Lin",
		Company: "Foo Inc",
		Email:   "David@Foo.com",
		Phone:   "N/A",
	}, userID)

	cidPhone := repo.AddNamecard(ctx, models.Namecard{
		Name:    "陳小美",
		Company: "ABC Corp",
		Email:   "N/A",
		Phone:   "#886-02-2345-6789",
	}, userID)

	cidNameComp := repo.AddNamecard(ctx, models.Namecard{
		Name:    "林 志 明",
		Company: "Ｇｏｏｇｌｅ　Ｔａｉｗａｎ",
		Email:   "N/A",
		Phone:   "N/A",
	}, userID)

	cidNA := repo.AddNamecard(ctx, models.Namecard{
		Name:    "N/A",
		Company: "N/A",
		Email:   "N/A",
		Phone:   "N/A",
	}, userID)
	_ = cidNA

	tests := []struct {
		name   string
		card   models.Namecard
		wantID string
	}{
		{
			name:   "case-insensitive and trimmed email matches",
			card:   models.Namecard{Name: "Other", Email: "  david@foo.com "},
			wantID: cidEmail,
		},
		{
			name:   "no email but normalized phone and name match",
			card:   models.Namecard{Name: "陳 小 美", Company: "Other", Email: "N/A", Phone: "+886 02 2345 6789"},
			wantID: cidPhone,
		},
		{
			name:   "same phone with NA name matches",
			card:   models.Namecard{Name: "N/A", Company: "Other", Email: "N/A", Phone: "+886 02 2345 6789"},
			wantID: cidPhone,
		},
		{
			name:   "same switchboard phone with different name does not match",
			card:   models.Namecard{Name: "張三", Company: "ABC Corp", Email: "N/A", Phone: "+886 02 2345 6789"},
			wantID: "",
		},
		{
			name:   "same phone with different extension does not match",
			card:   models.Namecard{Name: "陳小美", Company: "Other", Email: "N/A", Phone: "#886-02-2345-6789,999"},
			wantID: "",
		},
		{
			name:   "normalized name and company matches",
			card:   models.Namecard{Name: "林志明", Company: "google taiwan", Email: "N/A", Phone: "N/A"},
			wantID: cidNameComp,
		},
		{
			name:   "same name but different company does not match",
			card:   models.Namecard{Name: "林志明", Company: "Meta Taiwan", Email: "N/A", Phone: "N/A"},
			wantID: "",
		},
		{
			name:   "NA fields do not match existing NA card",
			card:   models.Namecard{Name: "N/A", Company: "N/A", Email: "N/A", Phone: "N/A"},
			wantID: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := repo.CheckIfCardExists(ctx, tt.card, userID); got != tt.wantID {
				t.Errorf("CheckIfCardExists(%+v) = %q, want %q", tt.card, got, tt.wantID)
			}
		})
	}
}

func TestStoreRepository_RemoveRedundantData_Normalized(t *testing.T) {
	ctx := context.Background()
	repo := NewStoreRepository(nil, nil, nil, "test-bucket")
	const userID = "user-dedup"

	// 1. Email duplicates (different case / whitespace) -> keep 1
	repo.AddNamecard(ctx, models.Namecard{Name: "David", Email: "David@Foo.com", Phone: "N/A", Company: "Foo"}, userID)
	repo.AddNamecard(ctx, models.Namecard{Name: "David", Email: " david@foo.com ", Phone: "N/A", Company: "Foo"}, userID)

	// 2. Phone duplicates without email (same name / one side N/A) -> keep 1
	repo.AddNamecard(ctx, models.Namecard{Name: "Amy", Email: "N/A", Phone: "#886-0912-345-678", Company: "Bar"}, userID)
	repo.AddNamecard(ctx, models.Namecard{Name: "N/A", Email: "", Phone: "+886 0912 345 678", Company: "Bar"}, userID)

	// 2b. Colleagues sharing same company switchboard phone (no ext) with different names -> NOT duplicate, keep both
	repo.AddNamecard(ctx, models.Namecard{Name: "Alice", Email: "N/A", Phone: "#886-02-8765-4321", Company: "Shared Corp"}, userID)
	repo.AddNamecard(ctx, models.Namecard{Name: "Bob", Email: "N/A", Phone: "+886 02 8765-4321", Company: "Shared Corp"}, userID)

	// 3. Name + Company duplicates (fullwidth / spaces / case) -> keep 1
	repo.AddNamecard(ctx, models.Namecard{Name: "王 大 明", Company: "ＡＢＣ　科技", Email: "N/A", Phone: "N/A"}, userID)
	repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Company: "abc科技", Email: "N/A", Phone: "N/A"}, userID)

	// 4. Same name, different company -> NOT duplicate, keep both
	repo.AddNamecard(ctx, models.Namecard{Name: "王大明", Company: "XYZ科技", Email: "N/A", Phone: "N/A"}, userID)

	// 5. Two N/A cards -> NOT duplicates, keep both
	repo.AddNamecard(ctx, models.Namecard{Name: "N/A", Company: "N/A", Email: "N/A", Phone: "N/A"}, userID)
	repo.AddNamecard(ctx, models.Namecard{Name: "n/a", Company: "n/a", Email: "n/a", Phone: "n/a"}, userID)

	if got := len(repo.GetAllCards(ctx, userID)); got != 11 {
		t.Fatalf("expected 11 cards before RemoveRedundantData, got %d", got)
	}

	repo.RemoveRedundantData(ctx, userID)

	// Expect: 1 (email) + 1 (phone) + 2 (colleagues sharing switchboard) + 1 (name+company) + 1 (diff company) + 2 (N/A) = 8
	if got := len(repo.GetAllCards(ctx, userID)); got != 8 {
		t.Errorf("expected 8 cards after RemoveRedundantData, got %d", got)
	}
}

// fakeCardStore is an in-memory thread-safe CardStore fake for testing Firestore-backed repository behavior.
type fakeCardStore struct {
	mu           sync.Mutex
	cards        map[string]map[string]models.Namecard
	migrated     map[string]time.Time
	getCounts    map[string]int
	setCounts    map[string]int
	deleteCounts map[string]int
	markCounts   map[string]int
	idSeq        int
	setErr       error
	deleteErr    error
}

func newFakeCardStore() *fakeCardStore {
	return &fakeCardStore{
		cards:        make(map[string]map[string]models.Namecard),
		migrated:     make(map[string]time.Time),
		getCounts:    make(map[string]int),
		setCounts:    make(map[string]int),
		deleteCounts: make(map[string]int),
		markCounts:   make(map[string]int),
	}
}

func (f *fakeCardStore) GetUserCards(_ context.Context, userID string) (map[string]models.Namecard, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCounts[userID]++
	return cloneCardMap(f.cards[userID]), nil
}

func (f *fakeCardStore) NewCardID(_ string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.idSeq++
	return fmt.Sprintf("fs-auto-%d", f.idSeq)
}

func (f *fakeCardStore) SetCard(_ context.Context, userID, cardID string, card models.Namecard) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setErr != nil {
		return f.setErr
	}
	if f.cards[userID] == nil {
		f.cards[userID] = make(map[string]models.Namecard)
	}
	f.cards[userID][cardID] = card
	f.setCounts[userID]++
	return nil
}

func (f *fakeCardStore) DeleteCard(_ context.Context, userID, cardID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.cards[userID], cardID)
	f.deleteCounts[userID]++
	return nil
}

func (f *fakeCardStore) IsMigratedFromRTDB(_ context.Context, userID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.migrated[userID]
	return ok, nil
}

func (f *fakeCardStore) MarkMigratedFromRTDB(_ context.Context, userID string, migratedAt time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.migrated[userID] = migratedAt
	f.markCounts[userID]++
	return nil
}

// fakeLegacyCardReader is a thread-safe read-only RTDB fake for testing lazy and batch migration.
type fakeLegacyCardReader struct {
	mu        sync.Mutex
	users     map[string]map[string]models.Namecard
	getCounts map[string]int
	readDelay time.Duration
}

func newFakeLegacyCardReader(users map[string]map[string]models.Namecard) *fakeLegacyCardReader {
	return &fakeLegacyCardReader{
		users:     users,
		getCounts: make(map[string]int),
	}
}

func (f *fakeLegacyCardReader) GetUserCards(_ context.Context, userID string) (map[string]models.Namecard, error) {
	if f.readDelay > 0 {
		time.Sleep(f.readDelay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCounts[userID]++
	return cloneCardMap(f.users[userID]), nil
}

func (f *fakeLegacyCardReader) GetAllUsersCards(_ context.Context) (map[string]map[string]models.Namecard, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]map[string]models.Namecard, len(f.users))
	for uid, cards := range f.users {
		out[uid] = cloneCardMap(cards)
	}
	return out, nil
}

func TestStoreRepository_CacheTTLAndInvalidation(t *testing.T) {
	ctx := context.Background()
	fs := newFakeCardStore()
	fs.cards["user-1"] = map[string]models.Namecard{
		"c1": {CardID: "c1", Name: "王大明", Company: "Google", Email: "daming@google.com"},
	}
	fs.cards["user-2"] = map[string]models.Namecard{
		"c2": {CardID: "c2", Name: "陳小美", Company: "Meta", Email: "amy@meta.com"},
	}

	repo := NewStoreRepositoryWithStores(fs, nil, nil, "test-bucket")
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	repo.nowFunc = func() time.Time { return now }

	// 1. First read loads from Firestore; subsequent GetAllCards and CheckIfCardExists within TTL hit cache
	if got := len(repo.GetAllCards(ctx, "user-1")); got != 1 {
		t.Fatalf("expected 1 card, got %d", got)
	}
	if fs.getCounts["user-1"] != 1 {
		t.Fatalf("expected 1 Firestore load, got %d", fs.getCounts["user-1"])
	}
	_ = repo.GetAllCards(ctx, "user-1")
	if existing := repo.CheckIfCardExists(ctx, models.Namecard{Email: "DAMING@google.com"}, "user-1"); existing != "c1" {
		t.Errorf("expected CheckIfCardExists to hit cached card c1, got %q", existing)
	}
	if fs.getCounts["user-1"] != 1 {
		t.Errorf("expected cache hit for GetAllCards and CheckIfCardExists, got %d Firestore loads", fs.getCounts["user-1"])
	}

	// Populate user-2 cache as well
	_ = repo.GetAllCards(ctx, "user-2")
	if fs.getCounts["user-2"] != 1 {
		t.Fatalf("expected 1 Firestore load for user-2, got %d", fs.getCounts["user-2"])
	}

	// 2. Advancing time past TTL expires cache
	now = now.Add(DefaultCacheTTL + time.Second)
	_ = repo.CheckIfCardExists(ctx, models.Namecard{Email: "daming@google.com"}, "user-1")
	if fs.getCounts["user-1"] != 2 {
		t.Errorf("expected cache miss after TTL expiry, got %d Firestore loads", fs.getCounts["user-1"])
	}

	// Refresh user-2 cache at new timestamp
	_ = repo.GetAllCards(ctx, "user-2")
	if fs.getCounts["user-2"] != 2 {
		t.Fatalf("expected 2 Firestore loads for user-2, got %d", fs.getCounts["user-2"])
	}

	// 3. AddNamecard invalidates user-1 cache only (not user-2)
	repo.AddNamecard(ctx, models.Namecard{CardID: "c3", Name: "新聯絡人", Email: "new@example.com"}, "user-1")
	_ = repo.GetAllCards(ctx, "user-1")
	if fs.getCounts["user-1"] != 3 {
		t.Errorf("expected cache invalidation after AddNamecard, got %d Firestore loads", fs.getCounts["user-1"])
	}
	_ = repo.GetAllCards(ctx, "user-2")
	if fs.getCounts["user-2"] != 2 {
		t.Errorf("expected user-2 cache to remain valid, got %d Firestore loads", fs.getCounts["user-2"])
	}

	// 4. UpdateNamecard invalidates cache
	repo.UpdateNamecard(ctx, "user-1", "c1", models.Namecard{Name: "王大明更新", Company: "Google", Email: "daming@google.com"})
	_ = repo.GetAllCards(ctx, "user-1")
	if fs.getCounts["user-1"] != 4 {
		t.Errorf("expected cache invalidation after UpdateNamecard, got %d Firestore loads", fs.getCounts["user-1"])
	}

	// 5. UpdateNamecardField invalidates cache
	repo.UpdateNamecardField(ctx, "user-1", "c1", "title", "Staff Engineer")
	_ = repo.GetAllCards(ctx, "user-1")
	if fs.getCounts["user-1"] != 5 {
		t.Errorf("expected cache invalidation after UpdateNamecardField, got %d Firestore loads", fs.getCounts["user-1"])
	}

	// 6. UpdateNamecardMemo invalidates cache
	repo.UpdateNamecardMemo(ctx, "c1", "user-1", "updated memo")
	_ = repo.GetAllCards(ctx, "user-1")
	if fs.getCounts["user-1"] != 6 {
		t.Errorf("expected cache invalidation after UpdateNamecardMemo, got %d Firestore loads", fs.getCounts["user-1"])
	}

	// 7. RemoveRedundantData invalidates cache
	repo.RemoveRedundantData(ctx, "user-1")
	_ = repo.GetAllCards(ctx, "user-1")
	if fs.getCounts["user-1"] != 7 {
		t.Errorf("expected cache invalidation after RemoveRedundantData, got %d Firestore loads", fs.getCounts["user-1"])
	}
}

func TestStoreRepository_LazyMigrationOnceAndNoOverwrite(t *testing.T) {
	ctx := context.Background()
	fs := newFakeCardStore()
	fs.cards["u1"] = map[string]models.Namecard{
		"-shared": {CardID: "-shared", Name: "Firestore Newer", Company: "FS Corp", Email: "fs@example.com"},
	}

	legacy := newFakeLegacyCardReader(map[string]map[string]models.Namecard{
		"u1": {
			"-shared":  {CardID: "-shared", Name: "RTDB Older", Company: "Old Corp", Email: "old@example.com"},
			"-legacy1": {CardID: "-legacy1", Name: "Legacy Only", Company: "Legacy Inc", Email: "legacy@example.com"},
		},
	})

	repo := NewStoreRepositoryWithStores(fs, legacy, nil, "test-bucket")
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	repo.nowFunc = func() time.Time { return now }

	// First read triggers lazy migration
	cards := repo.GetAllCards(ctx, "u1")
	if len(cards) != 2 {
		t.Fatalf("expected 2 cards after lazy migration, got %d", len(cards))
	}
	if cards["-shared"].Name != "Firestore Newer" {
		t.Errorf("expected existing Firestore card not to be overwritten, got %+v", cards["-shared"])
	}
	if cards["-legacy1"].Name != "Legacy Only" || cards["-legacy1"].CardID != "-legacy1" {
		t.Errorf("expected -legacy1 to be migrated with same card_id, got %+v", cards["-legacy1"])
	}
	if legacy.getCounts["u1"] != 1 {
		t.Errorf("expected RTDB to be read once, got %d", legacy.getCounts["u1"])
	}
	if fs.markCounts["u1"] != 1 {
		t.Errorf("expected migration marker to be written once, got %d", fs.markCounts["u1"])
	}

	// Expire cache and read again -> must NOT touch RTDB again
	now = now.Add(DefaultCacheTTL + time.Second)
	cards2 := repo.GetAllCards(ctx, "u1")
	if len(cards2) != 2 {
		t.Fatalf("expected 2 cards after TTL expiry, got %d", len(cards2))
	}
	if legacy.getCounts["u1"] != 1 {
		t.Errorf("expected RTDB NOT to be read again after migration, got %d", legacy.getCounts["u1"])
	}

	// Simulate fresh server restart (new StoreRepository with same Firestore + RTDB) -> sees marker, never reads RTDB
	repoRestarted := NewStoreRepositoryWithStores(fs, legacy, nil, "test-bucket")
	cards3 := repoRestarted.GetAllCards(ctx, "u1")
	if len(cards3) != 2 {
		t.Fatalf("expected 2 cards after restart, got %d", len(cards3))
	}
	if legacy.getCounts["u1"] != 1 {
		t.Errorf("expected restarted repo to honor Firestore marker and not read RTDB, got %d", legacy.getCounts["u1"])
	}
}

func TestStoreRepository_LazyMigrationConcurrentNoDuplicate(t *testing.T) {
	ctx := context.Background()
	fs := newFakeCardStore()
	legacy := newFakeLegacyCardReader(map[string]map[string]models.Namecard{
		"u-conc": {
			"-c1": {CardID: "-c1", Name: "Concurrent Card", Email: "conc@example.com"},
		},
	})
	legacy.readDelay = 20 * time.Millisecond

	repo := NewStoreRepositoryWithStores(fs, legacy, nil, "test-bucket")

	const goroutines = 12
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			cards := repo.GetAllCards(ctx, "u-conc")
			if len(cards) != 1 || cards["-c1"].Name != "Concurrent Card" {
				t.Errorf("unexpected cards from concurrent GetAllCards: %+v", cards)
			}
		}()
	}
	wg.Wait()

	if legacy.getCounts["u-conc"] != 1 {
		t.Errorf("expected concurrent requests to read RTDB only once, got %d", legacy.getCounts["u-conc"])
	}
	if fs.markCounts["u-conc"] != 1 {
		t.Errorf("expected migration marker to be set only once, got %d", fs.markCounts["u-conc"])
	}
}

func TestStoreRepository_WritesOnlyFirestoreAndNeverRTDB(t *testing.T) {
	ctx := context.Background()
	fs := newFakeCardStore()
	legacy := newFakeLegacyCardReader(map[string]map[string]models.Namecard{
		"u-write": {
			"-dup1": {CardID: "-dup1", Name: "王大明", Company: "Google", Email: "daming@google.com"},
			"-dup2": {CardID: "-dup2", Name: "王大明", Company: "Google", Email: "DAMING@google.com"},
		},
	})

	repo := NewStoreRepositoryWithStores(fs, legacy, nil, "test-bucket")

	// AddNamecard uses Firestore auto ID and writes only to Firestore
	newID := repo.AddNamecard(ctx, models.Namecard{Name: "新名片", Email: "new@example.com"}, "u-write")
	if !strings.HasPrefix(newID, "fs-auto-") {
		t.Errorf("expected Firestore auto-generated ID, got %q", newID)
	}
	if _, existsInFS := fs.cards["u-write"][newID]; !existsInFS {
		t.Errorf("expected new card %q to be written to Firestore", newID)
	}
	if _, existsInRTDB := legacy.users["u-write"][newID]; existsInRTDB {
		t.Errorf("new card must NOT be written to RTDB")
	}

	// RemoveRedundantData triggers lazy migration then deletes duplicate from Firestore only, never RTDB
	repo.RemoveRedundantData(ctx, "u-write")
	if len(fs.cards["u-write"]) != 2 {
		t.Errorf("expected 2 cards left in Firestore (1 deduped + 1 new), got %d", len(fs.cards["u-write"]))
	}
	if len(legacy.users["u-write"]) != 2 {
		t.Errorf("RTDB cards must NEVER be deleted by RemoveRedundantData, got %d", len(legacy.users["u-write"]))
	}
}

func TestStoreRepository_WithoutRTDB(t *testing.T) {
	ctx := context.Background()
	fs := newFakeCardStore()
	repo := NewStoreRepositoryWithStores(fs, nil, nil, "test-bucket")

	cid := repo.AddNamecard(ctx, models.Namecard{Name: "No RTDB", Email: "nortdb@example.com"}, "u-nortdb")
	cards := repo.GetAllCards(ctx, "u-nortdb")
	if len(cards) != 1 || cards[cid].Name != "No RTDB" {
		t.Errorf("unexpected cards when RTDB is nil: %+v", cards)
	}
	if fs.markCounts["u-nortdb"] != 0 {
		t.Errorf("expected no migration marker when RTDB is nil, got %d", fs.markCounts["u-nortdb"])
	}
}

func TestStoreRepository_PrimaryWriteAndDeleteFailures(t *testing.T) {
	ctx := context.Background()
	fs := newFakeCardStore()
	origCard := models.Namecard{
		CardID:    "c1",
		Name:      "王大明",
		Title:     "工程師",
		Company:   "Google",
		Email:     "daming@google.com",
		Phone:     "#886-02-1234-5678",
		Memo:      "初始備忘錄",
		CreatedAt: "2026-12-01T10:00:00Z",
	}
	fs.cards["u1"] = map[string]models.Namecard{
		"c1": origCard,
	}

	repo := NewStoreRepositoryWithStores(fs, nil, nil, "test-bucket")
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	repo.nowFunc = func() time.Time { return now }

	// Prime memCards and TTL cache
	if got := len(repo.GetAllCards(ctx, "u1")); got != 1 {
		t.Fatalf("expected 1 card initially, got %d", got)
	}
	if fs.getCounts["u1"] != 1 {
		t.Fatalf("expected 1 Firestore load, got %d", fs.getCounts["u1"])
	}

	// Inject Firestore write failure
	fs.setErr = errors.New("firestore write failed")

	// 1. AddNamecard must return "" and leave memCards + cache untouched
	if cid := repo.AddNamecard(ctx, models.Namecard{Name: "新名片", Email: "new@example.com"}, "u1"); cid != "" {
		t.Errorf("expected AddNamecard to return empty string on SetCard error, got %q", cid)
	}
	repo.mu.RLock()
	if len(repo.memCards["u1"]) != 1 {
		t.Errorf("expected memCards not polluted after failed AddNamecard, got %d cards", len(repo.memCards["u1"]))
	}
	if _, cached := repo.cardCache["u1"]; !cached {
		t.Errorf("expected cardCache to remain intact after failed AddNamecard")
	}
	repo.mu.RUnlock()
	if got := repo.GetAllCards(ctx, "u1"); len(got) != 1 || fs.getCounts["u1"] != 1 {
		t.Errorf("expected cached 1 card without extra Firestore load, got len=%d loads=%d", len(got), fs.getCounts["u1"])
	}

	// 2. UpdateNamecard must return false and leave memCards + cache untouched
	if ok := repo.UpdateNamecard(ctx, "u1", "c1", models.Namecard{Name: "被污染的名字", Company: "BadCorp", Email: "bad@example.com"}); ok {
		t.Errorf("expected UpdateNamecard to return false on SetCard error")
	}
	repo.mu.RLock()
	if repo.memCards["u1"]["c1"].Name != "王大明" {
		t.Errorf("expected memCards not mutated after failed UpdateNamecard, got %+v", repo.memCards["u1"]["c1"])
	}
	if _, cached := repo.cardCache["u1"]; !cached {
		t.Errorf("expected cardCache to remain intact after failed UpdateNamecard")
	}
	repo.mu.RUnlock()
	if c := repo.GetCardByID(ctx, "u1", "c1"); c == nil || c.Name != "王大明" || fs.getCounts["u1"] != 1 {
		t.Errorf("expected original cached card after failed UpdateNamecard, got %+v loads=%d", c, fs.getCounts["u1"])
	}

	// 3. UpdateNamecardField must return false and leave memCards + cache untouched
	if ok := repo.UpdateNamecardField(ctx, "u1", "c1", "title", "CTO"); ok {
		t.Errorf("expected UpdateNamecardField to return false on SetCard error")
	}
	repo.mu.RLock()
	if repo.memCards["u1"]["c1"].Title != "工程師" {
		t.Errorf("expected memCards title unchanged after failed UpdateNamecardField, got %q", repo.memCards["u1"]["c1"].Title)
	}
	repo.mu.RUnlock()
	if c := repo.GetCardByID(ctx, "u1", "c1"); c == nil || c.Title != "工程師" || fs.getCounts["u1"] != 1 {
		t.Errorf("expected original cached title after failed UpdateNamecardField, got %+v loads=%d", c, fs.getCounts["u1"])
	}

	// 4. UpdateNamecardMemo must return false and leave memCards + cache untouched
	if ok := repo.UpdateNamecardMemo(ctx, "c1", "u1", "新備忘錄"); ok {
		t.Errorf("expected UpdateNamecardMemo to return false on SetCard error")
	}
	repo.mu.RLock()
	if repo.memCards["u1"]["c1"].Memo != "初始備忘錄" {
		t.Errorf("expected memCards memo unchanged after failed UpdateNamecardMemo, got %q", repo.memCards["u1"]["c1"].Memo)
	}
	repo.mu.RUnlock()
	if c := repo.GetCardByID(ctx, "u1", "c1"); c == nil || c.Memo != "初始備忘錄" || fs.getCounts["u1"] != 1 {
		t.Errorf("expected original cached memo after failed UpdateNamecardMemo, got %+v loads=%d", c, fs.getCounts["u1"])
	}

	// 5. RemoveRedundantData must not delete from memCards or invalidate cache when DeleteCard fails
	fs.setErr = nil
	dupCard := origCard
	dupCard.CardID = "c2"
	dupCard.CreatedAt = "2026-12-02T10:00:00Z"
	if cid := repo.AddNamecard(ctx, dupCard, "u1"); cid != "c2" {
		t.Fatalf("expected seeding duplicate card c2 to succeed, got %q", cid)
	}
	// Prime cache with both cards
	if got := len(repo.GetAllCards(ctx, "u1")); got != 2 {
		t.Fatalf("expected 2 cards before RemoveRedundantData, got %d", got)
	}
	loadsBeforeDelete := fs.getCounts["u1"]

	fs.deleteErr = errors.New("firestore delete failed")
	deleted, failed := repo.RemoveRedundantData(ctx, "u1")
	if deleted != 0 || failed != 1 {
		t.Errorf("expected RemoveRedundantData to report deleted=0 failed=1, got deleted=%d failed=%d", deleted, failed)
	}

	repo.mu.RLock()
	if len(repo.memCards["u1"]) != 2 {
		t.Errorf("expected memCards to retain both cards after failed DeleteCard, got %d", len(repo.memCards["u1"]))
	}
	if _, cached := repo.cardCache["u1"]; !cached {
		t.Errorf("expected cardCache to remain intact when all DeleteCard calls fail")
	}
	repo.mu.RUnlock()
	if got := len(repo.GetAllCards(ctx, "u1")); got != 2 || fs.getCounts["u1"] != loadsBeforeDelete {
		t.Errorf("expected 2 cached cards without extra Firestore load after failed RemoveRedundantData, got len=%d loads=%d (want %d)", got, fs.getCounts["u1"], loadsBeforeDelete)
	}
}

type fakeQRObjectStore struct {
	writtenBlobs []string
	lastOpts     *gcs.SignedURLOptions
	writeErr     error
	signErr      error
	signedURL    string
}

func (f *fakeQRObjectStore) WritePNG(_ context.Context, blobName string, _ []byte) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	f.writtenBlobs = append(f.writtenBlobs, blobName)
	return nil
}

func (f *fakeQRObjectStore) SignedURL(_ string, opts *gcs.SignedURLOptions) (string, error) {
	f.lastOpts = opts
	if f.signErr != nil {
		return "", f.signErr
	}
	return f.signedURL, nil
}

func TestUploadQRCodeToStorage_V4SignedURLAndRandomPath(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	t.Run("uploads to random path and returns V4 Signed URL with 1h expiry", func(t *testing.T) {
		qrStore := &fakeQRObjectStore{
			signedURL: "https://storage.googleapis.com/bucket/qrcodes/u1/c1-rand.png?X-Goog-Algorithm=GOOG4-RSA-SHA256",
		}
		repo := NewStoreRepository(nil, nil, nil, "test-bucket")
		repo.qrStore = qrStore
		repo.nowFunc = func() time.Time { return fixedNow }

		url1 := repo.UploadQRCodeToStorage(ctx, []byte("png1"), "u1", "c1")
		url2 := repo.UploadQRCodeToStorage(ctx, []byte("png2"), "u1", "c1")

		if url1 != qrStore.signedURL || url2 != qrStore.signedURL {
			t.Fatalf("expected signed URL %q, got %q and %q", qrStore.signedURL, url1, url2)
		}
		if len(qrStore.writtenBlobs) != 2 {
			t.Fatalf("expected 2 uploads, got %d", len(qrStore.writtenBlobs))
		}
		if qrStore.writtenBlobs[0] == qrStore.writtenBlobs[1] {
			t.Errorf("expected distinct randomized blob paths, both were %q", qrStore.writtenBlobs[0])
		}
		for _, blob := range qrStore.writtenBlobs {
			if !strings.HasPrefix(blob, "qrcodes/u1/c1-") || !strings.HasSuffix(blob, ".png") {
				t.Errorf("unexpected blob path format: %q", blob)
			}
			if blob == "qrcodes/u1/c1.png" {
				t.Errorf("blob path must not be predictable: %q", blob)
			}
		}
		if qrStore.lastOpts == nil {
			t.Fatalf("expected SignedURLOptions to be captured")
		}
		if qrStore.lastOpts.Scheme != gcs.SigningSchemeV4 {
			t.Errorf("expected SigningSchemeV4, got %v", qrStore.lastOpts.Scheme)
		}
		if qrStore.lastOpts.Method != http.MethodGet {
			t.Errorf("expected GET method, got %q", qrStore.lastOpts.Method)
		}
		wantExpiry := fixedNow.Add(time.Duration(config.QRCodeSignedURLTTLSeconds) * time.Second)
		if !qrStore.lastOpts.Expires.Equal(wantExpiry) {
			t.Errorf("expected Expires=%v, got %v", wantExpiry, qrStore.lastOpts.Expires)
		}
	})

	t.Run("returns empty string on signing error without falling back to public URL", func(t *testing.T) {
		qrStore := &fakeQRObjectStore{
			signErr: errors.New("iam.serviceAccounts.signBlob permission denied"),
		}
		repo := NewStoreRepository(nil, nil, nil, "test-bucket")
		repo.qrStore = qrStore

		if got := repo.UploadQRCodeToStorage(ctx, []byte("png"), "u1", "c1"); got != "" {
			t.Errorf("expected empty string when signing fails, got %q", got)
		}
	})

	t.Run("returns empty string on write error", func(t *testing.T) {
		qrStore := &fakeQRObjectStore{
			writeErr: errors.New("storage write failed"),
		}
		repo := NewStoreRepository(nil, nil, nil, "test-bucket")
		repo.qrStore = qrStore

		if got := repo.UploadQRCodeToStorage(ctx, []byte("png"), "u1", "c1"); got != "" {
			t.Errorf("expected empty string when write fails, got %q", got)
		}
		if qrStore.lastOpts != nil {
			t.Errorf("expected SignedURL not to be called after write error")
		}
	})
}
