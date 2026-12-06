package storage

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"firebase.google.com/go/v4/db"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/models"
)

const rtdbMigratedAtField = "rtdb_migrated_at"

// CardStore defines primary Firestore persistence operations for user namecards
// and per-user RTDB migration markers.
type CardStore interface {
	GetUserCards(ctx context.Context, userID string) (map[string]models.Namecard, error)
	GetCard(ctx context.Context, userID, cardID string) (*models.Namecard, error)
	NewCardID(userID string) string
	SetCard(ctx context.Context, userID, cardID string, card models.Namecard) error
	DeleteCard(ctx context.Context, userID, cardID string) error
	IsMigratedFromRTDB(ctx context.Context, userID string) (bool, error)
	MarkMigratedFromRTDB(ctx context.Context, userID string, migratedAt time.Time) error
}

// LegacyCardReader defines read-only access to legacy Firebase RTDB namecards
// used strictly for one-way migration into Firestore.
type LegacyCardReader interface {
	GetUserCards(ctx context.Context, userID string) (map[string]models.Namecard, error)
	GetAllUsersCards(ctx context.Context) (map[string]map[string]models.Namecard, error)
}

// FirestoreCardStore implements CardStore backed by Google Cloud Firestore.
type FirestoreCardStore struct {
	client *firestore.Client
	getDoc func(ctx context.Context, userID, cardID string) (map[string]any, string, error)
}

// NewFirestoreCardStore wraps a *firestore.Client as a CardStore.
func NewFirestoreCardStore(client *firestore.Client) *FirestoreCardStore {
	if client == nil {
		return nil
	}
	return &FirestoreCardStore{client: client}
}

func (f *FirestoreCardStore) userDoc(userID string) *firestore.DocumentRef {
	return f.client.Collection(config.FirestoreNamecardCollection).Doc(userID)
}

func (f *FirestoreCardStore) cardsCol(userID string) *firestore.CollectionRef {
	return f.userDoc(userID).Collection("cards")
}

func (f *FirestoreCardStore) GetUserCards(ctx context.Context, userID string) (map[string]models.Namecard, error) {
	snaps, err := f.cardsCol(userID).Documents(ctx).GetAll()
	if err != nil {
		return nil, err
	}
	res := make(map[string]models.Namecard, len(snaps))
	for _, s := range snaps {
		card := models.NamecardFromMap(s.Data())
		card.CardID = s.Ref.ID
		res[s.Ref.ID] = card
	}
	return res, nil
}

func (f *FirestoreCardStore) GetCard(ctx context.Context, userID, cardID string) (*models.Namecard, error) {
	var (
		data map[string]any
		id   string
		err  error
	)
	if f.getDoc != nil {
		data, id, err = f.getDoc(ctx, userID, cardID)
	} else {
		var snap *firestore.DocumentSnapshot
		snap, err = f.cardsCol(userID).Doc(cardID).Get(ctx)
		if err == nil && snap != nil && snap.Exists() {
			data = snap.Data()
			id = snap.Ref.ID
		}
	}
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, nil
		}
		return nil, err
	}
	if data == nil {
		return nil, nil
	}
	card := models.NamecardFromMap(data)
	if id != "" {
		card.CardID = id
	} else {
		card.CardID = cardID
	}
	return &card, nil
}

func (f *FirestoreCardStore) NewCardID(userID string) string {
	return f.cardsCol(userID).NewDoc().ID
}

func (f *FirestoreCardStore) SetCard(ctx context.Context, userID, cardID string, card models.Namecard) error {
	_, err := f.cardsCol(userID).Doc(cardID).Set(ctx, card.ToMap())
	return err
}

func (f *FirestoreCardStore) DeleteCard(ctx context.Context, userID, cardID string) error {
	_, err := f.cardsCol(userID).Doc(cardID).Delete(ctx)
	return err
}

func (f *FirestoreCardStore) IsMigratedFromRTDB(ctx context.Context, userID string) (bool, error) {
	snap, err := f.userDoc(userID).Get(ctx)
	if err != nil {
		if snap != nil && !snap.Exists() {
			return false, nil
		}
		return false, err
	}
	if !snap.Exists() {
		return false, nil
	}
	data := snap.Data()
	v, ok := data[rtdbMigratedAtField]
	if !ok || v == nil {
		return false, nil
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) != "", nil
	}
	return true, nil
}

func (f *FirestoreCardStore) MarkMigratedFromRTDB(ctx context.Context, userID string, migratedAt time.Time) error {
	_, err := f.userDoc(userID).Set(ctx, map[string]any{
		rtdbMigratedAtField: migratedAt.UTC().Format(time.RFC3339),
	}, firestore.MergeAll)
	return err
}

// RTDBCardReader implements LegacyCardReader backed by Firebase Realtime Database (read-only).
type RTDBCardReader struct {
	client *db.Client
}

// NewRTDBCardReader wraps a Firebase RTDB *db.Client as a read-only LegacyCardReader.
func NewRTDBCardReader(client *db.Client) *RTDBCardReader {
	if client == nil {
		return nil
	}
	return &RTDBCardReader{client: client}
}

func (r *RTDBCardReader) GetUserCards(ctx context.Context, userID string) (map[string]models.Namecard, error) {
	ref := r.client.NewRef(fmt.Sprintf("%s/%s", config.NamecardPath, userID))
	var raw map[string]map[string]any
	if err := ref.Get(ctx, &raw); err != nil {
		return nil, err
	}
	res := make(map[string]models.Namecard, len(raw))
	for cid, data := range raw {
		card := models.NamecardFromMap(data)
		card.CardID = cid
		res[cid] = card
	}
	return res, nil
}

func (r *RTDBCardReader) GetAllUsersCards(ctx context.Context) (map[string]map[string]models.Namecard, error) {
	ref := r.client.NewRef(config.NamecardPath)
	var raw map[string]map[string]map[string]any
	if err := ref.Get(ctx, &raw); err != nil {
		return nil, err
	}
	res := make(map[string]map[string]models.Namecard, len(raw))
	for uid, userRaw := range raw {
		cards := make(map[string]models.Namecard, len(userRaw))
		for cid, data := range userRaw {
			card := models.NamecardFromMap(data)
			card.CardID = cid
			cards[cid] = card
		}
		res[uid] = cards
	}
	return res, nil
}

// UserMigrationResult summarizes the RTDB -> Firestore migration result for a single user.
type UserMigrationResult struct {
	UserID          string
	AlreadyMigrated bool
	RTDBCards       int
	ExistingCards   int
	BackfilledCards int
	SkippedCards    int
	MarkedMigrated  bool
}

// BatchMigrationReport summarizes a batch RTDB -> Firestore migration run.
type BatchMigrationReport struct {
	DryRun               bool
	UsersScanned         int
	UsersAlreadyMigrated int
	UsersMigrated        int
	TotalRTDBCards       int
	TotalBackfilled      int
	TotalSkipped         int
	UserResults          []UserMigrationResult
}

// MigrateUserFromRTDB performs one-way migration for a single user from RTDB to Firestore.
// Existing Firestore cards with the same card_id are never overwritten, and RTDB is never modified.
func MigrateUserFromRTDB(
	ctx context.Context,
	primary CardStore,
	legacy LegacyCardReader,
	userID string,
	dryRun bool,
	nowFn func() time.Time,
) (UserMigrationResult, error) {
	if primary == nil || legacy == nil {
		return UserMigrationResult{UserID: userID}, nil
	}
	migrated, err := primary.IsMigratedFromRTDB(ctx, userID)
	if err != nil {
		return UserMigrationResult{UserID: userID}, fmt.Errorf("check migration marker for %s: %w", userID, err)
	}
	if migrated {
		return UserMigrationResult{UserID: userID, AlreadyMigrated: true}, nil
	}

	rtdbCards, err := legacy.GetUserCards(ctx, userID)
	if err != nil {
		return UserMigrationResult{UserID: userID}, fmt.Errorf("read RTDB cards for %s: %w", userID, err)
	}
	return migrateUserCards(ctx, primary, userID, rtdbCards, dryRun, nowFn)
}

func migrateUserCards(
	ctx context.Context,
	primary CardStore,
	userID string,
	rtdbCards map[string]models.Namecard,
	dryRun bool,
	nowFn func() time.Time,
) (UserMigrationResult, error) {
	res := UserMigrationResult{
		UserID:    userID,
		RTDBCards: len(rtdbCards),
	}

	fsCards, err := primary.GetUserCards(ctx, userID)
	if err != nil {
		return res, fmt.Errorf("read Firestore cards for %s: %w", userID, err)
	}
	res.ExistingCards = len(fsCards)

	cids := make([]string, 0, len(rtdbCards))
	for cid := range rtdbCards {
		cids = append(cids, cid)
	}
	sort.Strings(cids)

	for _, cid := range cids {
		if _, exists := fsCards[cid]; exists {
			res.SkippedCards++
			continue
		}
		card := rtdbCards[cid]
		card.CardID = cid
		if !dryRun {
			if err := primary.SetCard(ctx, userID, cid, card); err != nil {
				return res, fmt.Errorf("backfill card %s for %s: %w", cid, userID, err)
			}
		}
		res.BackfilledCards++
	}

	if !dryRun {
		now := time.Now
		if nowFn != nil {
			now = nowFn
		}
		if err := primary.MarkMigratedFromRTDB(ctx, userID, now()); err != nil {
			return res, fmt.Errorf("mark migrated for %s: %w", userID, err)
		}
		res.MarkedMigrated = true
	}

	return res, nil
}

// MigrateAllFromRTDB migrates either a single targetUserID or all users present in RTDB into Firestore.
// When dryRun is true, no writes are performed against Firestore; RTDB is never modified in any mode.
func MigrateAllFromRTDB(
	ctx context.Context,
	primary CardStore,
	legacy LegacyCardReader,
	targetUserID string,
	dryRun bool,
	nowFn func() time.Time,
) (*BatchMigrationReport, error) {
	if primary == nil {
		return nil, fmt.Errorf("primary Firestore CardStore is nil")
	}
	if legacy == nil {
		return nil, fmt.Errorf("legacy RTDB reader is nil")
	}

	report := &BatchMigrationReport{DryRun: dryRun}

	if targetUserID != "" {
		res, err := MigrateUserFromRTDB(ctx, primary, legacy, targetUserID, dryRun, nowFn)
		if err != nil {
			return report, err
		}
		report.appendUserResult(res)
		return report, nil
	}

	allUsers, err := legacy.GetAllUsersCards(ctx)
	if err != nil {
		return report, fmt.Errorf("read all RTDB users: %w", err)
	}

	uids := make([]string, 0, len(allUsers))
	for uid := range allUsers {
		uids = append(uids, uid)
	}
	sort.Strings(uids)

	for _, uid := range uids {
		migrated, err := primary.IsMigratedFromRTDB(ctx, uid)
		if err != nil {
			return report, fmt.Errorf("check migration marker for %s: %w", uid, err)
		}
		if migrated {
			report.appendUserResult(UserMigrationResult{
				UserID:          uid,
				AlreadyMigrated: true,
				RTDBCards:       len(allUsers[uid]),
			})
			continue
		}
		res, err := migrateUserCards(ctx, primary, uid, allUsers[uid], dryRun, nowFn)
		if err != nil {
			return report, err
		}
		report.appendUserResult(res)
	}

	return report, nil
}

func (r *BatchMigrationReport) appendUserResult(res UserMigrationResult) {
	r.UsersScanned++
	r.TotalRTDBCards += res.RTDBCards
	if res.AlreadyMigrated {
		r.UsersAlreadyMigrated++
	} else {
		r.UsersMigrated++
		r.TotalBackfilled += res.BackfilledCards
		r.TotalSkipped += res.SkippedCards
	}
	r.UserResults = append(r.UserResults, res)
}
