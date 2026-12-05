package storage

import (
	"context"
	"strings"
	"testing"
	"time"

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

func TestStoreRepository_CacheTTLAndInvalidation(t *testing.T) {
	ctx := context.Background()
	repo := NewStoreRepository(nil, nil, nil, "test-bucket")

	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	repo.nowFunc = func() time.Time { return now }

	remoteData := map[string]map[string]models.Namecard{
		"user-1": {
			"c1": {CardID: "c1", Name: "王大明", Company: "Google", Email: "daming@google.com"},
		},
		"user-2": {
			"c2": {CardID: "c2", Name: "陳小美", Company: "Meta", Email: "amy@meta.com"},
		},
	}
	loadCounts := map[string]int{}
	repo.remoteLoader = func(_ context.Context, userID string) (map[string]models.Namecard, bool) {
		loadCounts[userID]++
		return cloneCardMap(remoteData[userID]), true
	}

	// 1. First read loads from remote; subsequent GetAllCards and CheckIfCardExists within TTL hit cache
	if got := len(repo.GetAllCards(ctx, "user-1")); got != 1 {
		t.Fatalf("expected 1 card, got %d", got)
	}
	if loadCounts["user-1"] != 1 {
		t.Fatalf("expected 1 remote load, got %d", loadCounts["user-1"])
	}
	_ = repo.GetAllCards(ctx, "user-1")
	if existing := repo.CheckIfCardExists(ctx, models.Namecard{Email: "DAMING@google.com"}, "user-1"); existing != "c1" {
		t.Errorf("expected CheckIfCardExists to hit cached card c1, got %q", existing)
	}
	if loadCounts["user-1"] != 1 {
		t.Errorf("expected cache hit for GetAllCards and CheckIfCardExists, got %d remote loads", loadCounts["user-1"])
	}

	// Populate user-2 cache as well
	_ = repo.GetAllCards(ctx, "user-2")
	if loadCounts["user-2"] != 1 {
		t.Fatalf("expected 1 remote load for user-2, got %d", loadCounts["user-2"])
	}

	// 2. Advancing time past TTL expires cache
	now = now.Add(DefaultCacheTTL + time.Second)
	_ = repo.CheckIfCardExists(ctx, models.Namecard{Email: "daming@google.com"}, "user-1")
	if loadCounts["user-1"] != 2 {
		t.Errorf("expected cache miss after TTL expiry, got %d remote loads", loadCounts["user-1"])
	}

	// Refresh user-2 cache at new timestamp
	_ = repo.GetAllCards(ctx, "user-2")
	if loadCounts["user-2"] != 2 {
		t.Fatalf("expected 2 remote loads for user-2, got %d", loadCounts["user-2"])
	}

	// 3. AddNamecard invalidates user-1 cache only (not user-2)
	repo.AddNamecard(ctx, models.Namecard{CardID: "c3", Name: "新聯絡人", Email: "new@example.com"}, "user-1")
	_ = repo.GetAllCards(ctx, "user-1")
	if loadCounts["user-1"] != 3 {
		t.Errorf("expected cache invalidation after AddNamecard, got %d remote loads", loadCounts["user-1"])
	}
	_ = repo.GetAllCards(ctx, "user-2")
	if loadCounts["user-2"] != 2 {
		t.Errorf("expected user-2 cache to remain valid, got %d remote loads", loadCounts["user-2"])
	}

	// 4. UpdateNamecard invalidates cache
	repo.UpdateNamecard(ctx, "user-1", "c1", models.Namecard{Name: "王大明更新", Company: "Google", Email: "daming@google.com"})
	_ = repo.GetAllCards(ctx, "user-1")
	if loadCounts["user-1"] != 4 {
		t.Errorf("expected cache invalidation after UpdateNamecard, got %d remote loads", loadCounts["user-1"])
	}

	// 5. UpdateNamecardField invalidates cache
	repo.UpdateNamecardField(ctx, "user-1", "c1", "title", "Staff Engineer")
	_ = repo.GetAllCards(ctx, "user-1")
	if loadCounts["user-1"] != 5 {
		t.Errorf("expected cache invalidation after UpdateNamecardField, got %d remote loads", loadCounts["user-1"])
	}

	// 6. UpdateNamecardMemo invalidates cache
	repo.UpdateNamecardMemo(ctx, "c1", "user-1", "updated memo")
	_ = repo.GetAllCards(ctx, "user-1")
	if loadCounts["user-1"] != 6 {
		t.Errorf("expected cache invalidation after UpdateNamecardMemo, got %d remote loads", loadCounts["user-1"])
	}

	// 7. RemoveRedundantData invalidates cache
	repo.RemoveRedundantData(ctx, "user-1")
	_ = repo.GetAllCards(ctx, "user-1")
	if loadCounts["user-1"] != 7 {
		t.Errorf("expected cache invalidation after RemoveRedundantData, got %d remote loads", loadCounts["user-1"])
	}
}
