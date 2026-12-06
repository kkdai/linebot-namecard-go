package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kkdai/linebot-namecard-go/internal/models"
)

type fakePrimaryStore struct {
	cards    map[string]map[string]models.Namecard
	migrated map[string]time.Time
	seq      int
}

func newFakePrimaryStore() *fakePrimaryStore {
	return &fakePrimaryStore{
		cards:    make(map[string]map[string]models.Namecard),
		migrated: make(map[string]time.Time),
	}
}

func (f *fakePrimaryStore) GetUserCards(_ context.Context, userID string) (map[string]models.Namecard, error) {
	out := make(map[string]models.Namecard, len(f.cards[userID]))
	for k, v := range f.cards[userID] {
		out[k] = v
	}
	return out, nil
}

func (f *fakePrimaryStore) GetCard(_ context.Context, userID, cardID string) (*models.Namecard, error) {
	c, ok := f.cards[userID][cardID]
	if !ok {
		return nil, nil
	}
	copied := c
	return &copied, nil
}

func (f *fakePrimaryStore) NewCardID(_ string) string {
	f.seq++
	return fmt.Sprintf("fs-%d", f.seq)
}

func (f *fakePrimaryStore) SetCard(_ context.Context, userID, cardID string, card models.Namecard) error {
	if f.cards[userID] == nil {
		f.cards[userID] = make(map[string]models.Namecard)
	}
	f.cards[userID][cardID] = card
	return nil
}

func (f *fakePrimaryStore) DeleteCard(_ context.Context, userID, cardID string) error {
	delete(f.cards[userID], cardID)
	return nil
}

func (f *fakePrimaryStore) IsMigratedFromRTDB(_ context.Context, userID string) (bool, error) {
	_, ok := f.migrated[userID]
	return ok, nil
}

func (f *fakePrimaryStore) MarkMigratedFromRTDB(_ context.Context, userID string, migratedAt time.Time) error {
	f.migrated[userID] = migratedAt
	return nil
}

type fakeLegacyReader struct {
	users map[string]map[string]models.Namecard
}

func (f *fakeLegacyReader) GetUserCards(_ context.Context, userID string) (map[string]models.Namecard, error) {
	out := make(map[string]models.Namecard, len(f.users[userID]))
	for k, v := range f.users[userID] {
		out[k] = v
	}
	return out, nil
}

func (f *fakeLegacyReader) GetAllUsersCards(_ context.Context) (map[string]map[string]models.Namecard, error) {
	out := make(map[string]map[string]models.Namecard, len(f.users))
	for uid, cards := range f.users {
		m := make(map[string]models.Namecard, len(cards))
		for cid, c := range cards {
			m[cid] = c
		}
		out[uid] = m
	}
	return out, nil
}

func TestRunMigration_DryRunAndApply(t *testing.T) {
	ctx := context.Background()
	primary := newFakePrimaryStore()
	primary.cards["u1"] = map[string]models.Namecard{
		"-existing": {CardID: "-existing", Name: "Firestore Version", Email: "fs@example.com"},
	}

	legacy := &fakeLegacyReader{
		users: map[string]map[string]models.Namecard{
			"u1": {
				"-existing": {CardID: "-existing", Name: "RTDB Old Version", Email: "rtdb@example.com"},
				"-onlyrtdb": {CardID: "-onlyrtdb", Name: "Legacy Card", Email: "legacy@example.com"},
			},
			"u2": {
				"-u2card": {CardID: "-u2card", Name: "User2 Card", Email: "u2@example.com"},
			},
		},
	}

	// 1. Dry-run: reports stats without writing anything to Firestore
	var dryBuf bytes.Buffer
	dryReport, err := runMigration(ctx, primary, legacy, "", true, &dryBuf)
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if !dryReport.DryRun || dryReport.UsersScanned != 2 || dryReport.TotalBackfilled != 2 || dryReport.TotalSkipped != 1 {
		t.Errorf("unexpected dry-run report: %+v", dryReport)
	}
	if !strings.Contains(dryBuf.String(), "DRY-RUN") {
		t.Errorf("expected DRY-RUN in output, got: %s", dryBuf.String())
	}
	if _, exists := primary.cards["u1"]["-onlyrtdb"]; exists {
		t.Errorf("dry-run must not write cards to Firestore")
	}
	if len(primary.migrated) != 0 {
		t.Errorf("dry-run must not write migration markers")
	}

	// 2. Apply: backfills missing cards with same card_id, preserves existing Firestore card, sets markers, leaves RTDB untouched
	var applyBuf bytes.Buffer
	applyReport, err := runMigration(ctx, primary, legacy, "", false, &applyBuf)
	if err != nil {
		t.Fatalf("apply failed: %v", err)
	}
	if applyReport.DryRun || applyReport.UsersMigrated != 2 || applyReport.TotalBackfilled != 2 || applyReport.TotalSkipped != 1 {
		t.Errorf("unexpected apply report: %+v", applyReport)
	}
	if got := primary.cards["u1"]["-existing"].Name; got != "Firestore Version" {
		t.Errorf("existing Firestore card was overwritten: got %q", got)
	}
	if got := primary.cards["u1"]["-onlyrtdb"].Name; got != "Legacy Card" {
		t.Errorf("expected -onlyrtdb to be backfilled with same card_id, got %+v", primary.cards["u1"]["-onlyrtdb"])
	}
	if got := primary.cards["u2"]["-u2card"].Name; got != "User2 Card" {
		t.Errorf("expected -u2card to be backfilled, got %+v", primary.cards["u2"]["-u2card"])
	}
	if _, ok := primary.migrated["u1"]; !ok {
		t.Errorf("expected u1 migration marker to be set")
	}
	if _, ok := primary.migrated["u2"]; !ok {
		t.Errorf("expected u2 migration marker to be set")
	}
	// RTDB untouched
	if len(legacy.users["u1"]) != 2 || len(legacy.users["u2"]) != 1 {
		t.Errorf("RTDB data must not be modified or deleted")
	}

	// 3. Re-running apply skips already-migrated users
	var rerunBuf bytes.Buffer
	rerunReport, err := runMigration(ctx, primary, legacy, "", false, &rerunBuf)
	if err != nil {
		t.Fatalf("rerun failed: %v", err)
	}
	if rerunReport.UsersAlreadyMigrated != 2 || rerunReport.UsersMigrated != 0 || rerunReport.TotalBackfilled != 0 {
		t.Errorf("expected all users to be skipped on rerun, got %+v", rerunReport)
	}
}
