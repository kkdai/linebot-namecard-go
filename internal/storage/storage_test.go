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
