package storage

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/firestore"
	gcs "cloud.google.com/go/storage"
	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/db"
	"github.com/google/uuid"
	"google.golang.org/api/option"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/redact"
)

// CardRepository defines all namecard data and QR storage operations.
type CardRepository interface {
	GetAllCards(ctx context.Context, userID string) map[string]models.Namecard
	GetCardByID(ctx context.Context, userID, cardID string) *models.Namecard
	GetNameFromCard(ctx context.Context, userID, cardID string) string
	AddNamecard(ctx context.Context, card models.Namecard, userID string) string
	UpdateNamecard(ctx context.Context, userID, cardID string, updated models.Namecard) bool
	UpdateNamecardMemo(ctx context.Context, userID, cardID, memo string) bool
	UpdateNamecardField(ctx context.Context, userID, cardID, field, value string) bool
	CheckIfCardExists(ctx context.Context, card models.Namecard, userID string) string
	RemoveRedundantData(ctx context.Context, userID string) (deleted int, failed int)
	GetNamecardStatistics(ctx context.Context, userID string) models.Statistics
	UploadQRCodeToStorage(ctx context.Context, pngBytes []byte, userID, cardID string) string
}

// DefaultCacheTTL is the default time-to-live for per-user in-memory card cache.
const DefaultCacheTTL = 30 * time.Second

type cardCacheEntry struct {
	cards     map[string]models.Namecard
	expiresAt time.Time
}

// StoreRepository implements CardRepository using Shared Memory + Cloud Firestore (with optional read-only RTDB lazy migration + Cloud Storage).
type StoreRepository struct {
	mu            sync.RWMutex
	memCards      map[string]map[string]models.Namecard
	cardCache     map[string]cardCacheEntry
	cacheTTL      time.Duration
	nowFunc       func() time.Time
	migratedUsers map[string]bool

	migMu        sync.Mutex
	userMigLocks map[string]*sync.Mutex

	primary       CardStore
	legacy        LegacyCardReader
	storageBucket *gcs.BucketHandle
	qrStore       qrObjectStore
	bucketName    string
}

type qrObjectStore interface {
	WritePNG(ctx context.Context, blobName string, pngBytes []byte) error
	SignedURL(blobName string, opts *gcs.SignedURLOptions) (string, error)
}

type gcsQRObjectStore struct {
	bucket *gcs.BucketHandle
}

func (g *gcsQRObjectStore) WritePNG(ctx context.Context, blobName string, pngBytes []byte) error {
	w := g.bucket.Object(blobName).NewWriter(ctx)
	w.ContentType = "image/png"
	if _, err := w.Write(pngBytes); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

func (g *gcsQRObjectStore) SignedURL(blobName string, opts *gcs.SignedURLOptions) (string, error) {
	return g.bucket.SignedURL(blobName, opts)
}

// NewStoreRepository creates a StoreRepository. If cloud clients are nil, it operates in shared-memory mode.
func NewStoreRepository(fsClient *firestore.Client, rtdbClient *db.Client, bucket *gcs.BucketHandle, bucketName string) *StoreRepository {
	var primary CardStore
	if fsClient != nil {
		primary = NewFirestoreCardStore(fsClient)
	}
	var legacy LegacyCardReader
	if rtdbClient != nil {
		legacy = NewRTDBCardReader(rtdbClient)
	}
	return NewStoreRepositoryWithStores(primary, legacy, bucket, bucketName)
}

// NewStoreRepositoryWithStores creates a StoreRepository backed by the given CardStore and optional LegacyCardReader.
func NewStoreRepositoryWithStores(primary CardStore, legacy LegacyCardReader, bucket *gcs.BucketHandle, bucketName string) *StoreRepository {
	var memCards map[string]map[string]models.Namecard
	if primary == nil {
		memCards = make(map[string]map[string]models.Namecard)
	}
	return &StoreRepository{
		memCards:      memCards,
		cardCache:     make(map[string]cardCacheEntry),
		cacheTTL:      DefaultCacheTTL,
		nowFunc:       time.Now,
		migratedUsers: make(map[string]bool),
		userMigLocks:  make(map[string]*sync.Mutex),
		primary:       primary,
		legacy:        legacy,
		storageBucket: bucket,
		bucketName:    bucketName,
	}
}

// InitCloudClients initializes Firestore, Firebase RTDB (if FIREBASE_URL is set), and Cloud Storage Bucket.
func InitCloudClients(ctx context.Context, cfg *config.Config) (*firestore.Client, *db.Client, *gcs.BucketHandle, error) {
	var opts []option.ClientOption
	if cfg.CredentialsJSON != "" {
		opts = append(opts, option.WithAuthCredentialsJSON(option.ServiceAccount, []byte(cfg.CredentialsJSON)))
	}

	var fsClient *firestore.Client
	var err error
	if cfg.FirestoreDatabaseID != "" && cfg.FirestoreDatabaseID != "(default)" {
		fsClient, err = firestore.NewClientWithDatabase(ctx, cfg.ProjectID, cfg.FirestoreDatabaseID, opts...)
	} else {
		fsClient, err = firestore.NewClient(ctx, cfg.ProjectID, opts...)
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to init firestore client: %w", err)
	}

	fbConfig := &firebase.Config{
		ProjectID:     cfg.ProjectID,
		DatabaseURL:   cfg.FirebaseURL,
		StorageBucket: cfg.FirebaseStorageBucket,
	}
	app, err := firebase.NewApp(ctx, fbConfig, opts...)
	if err != nil {
		log.Printf("storage.InitCloudClients: firebase.NewApp failed: %v", err)
		return fsClient, nil, nil, nil
	}

	var rtdbClient *db.Client
	if cfg.FirebaseURL != "" {
		if rtdbClient, err = app.Database(ctx); err != nil {
			log.Printf("storage.InitCloudClients: app.Database failed: %v", err)
		}
	}

	var bucketHandle *gcs.BucketHandle
	if cfg.FirebaseStorageBucket != "" {
		stClient, err := app.Storage(ctx)
		if err != nil {
			log.Printf("storage.InitCloudClients: app.Storage failed: %v", err)
		} else if bucketHandle, err = stClient.DefaultBucket(); err != nil {
			log.Printf("storage.InitCloudClients: DefaultBucket failed: %v", err)
		}
	}

	return fsClient, rtdbClient, bucketHandle, nil
}

func (r *StoreRepository) now() time.Time {
	if r.nowFunc != nil {
		return r.nowFunc()
	}
	return time.Now()
}

func cloneCardMap(src map[string]models.Namecard) map[string]models.Namecard {
	if len(src) == 0 {
		return map[string]models.Namecard{}
	}
	dst := make(map[string]models.Namecard, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func (r *StoreRepository) getCachedCards(userID string) (map[string]models.Namecard, bool) {
	if r.cacheTTL <= 0 {
		return nil, false
	}
	r.mu.RLock()
	entry, ok := r.cardCache[userID]
	if !ok || !r.now().Before(entry.expiresAt) {
		r.mu.RUnlock()
		return nil, false
	}
	copied := cloneCardMap(entry.cards)
	r.mu.RUnlock()
	return copied, true
}

func (r *StoreRepository) setCachedCards(userID string, cards map[string]models.Namecard) {
	if r.cacheTTL <= 0 {
		return
	}
	r.mu.Lock()
	if r.cardCache == nil {
		r.cardCache = make(map[string]cardCacheEntry)
	}
	r.cardCache[userID] = cardCacheEntry{
		cards:     cloneCardMap(cards),
		expiresAt: r.now().Add(r.cacheTTL),
	}
	r.mu.Unlock()
}

func (r *StoreRepository) getCachedCard(userID, cardID string) (*models.Namecard, bool) {
	if r.cacheTTL <= 0 {
		return nil, false
	}
	r.mu.RLock()
	entry, ok := r.cardCache[userID]
	if !ok || !r.now().Before(entry.expiresAt) {
		r.mu.RUnlock()
		return nil, false
	}
	c, exists := entry.cards[cardID]
	r.mu.RUnlock()
	if !exists {
		return nil, true
	}
	copied := c
	return &copied, true
}

func (r *StoreRepository) updateCachedCard(userID, cardID string, card models.Namecard) {
	if r.cacheTTL <= 0 {
		return
	}
	r.mu.Lock()
	if entry, ok := r.cardCache[userID]; ok && r.now().Before(entry.expiresAt) {
		if entry.cards == nil {
			entry.cards = make(map[string]models.Namecard)
		}
		entry.cards[cardID] = card
		r.cardCache[userID] = entry
	}
	r.mu.Unlock()
}

func (r *StoreRepository) invalidateCache(userID string) {
	r.mu.Lock()
	delete(r.cardCache, userID)
	r.mu.Unlock()
}

func (r *StoreRepository) getUserMigrationLock(userID string) *sync.Mutex {
	r.migMu.Lock()
	defer r.migMu.Unlock()
	if r.userMigLocks == nil {
		r.userMigLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := r.userMigLocks[userID]
	if !ok {
		mu = &sync.Mutex{}
		r.userMigLocks[userID] = mu
	}
	return mu
}

func (r *StoreRepository) isMigratedLocal(userID string) bool {
	r.mu.RLock()
	migrated := r.migratedUsers[userID]
	r.mu.RUnlock()
	return migrated
}

func (r *StoreRepository) markMigratedLocal(userID string) {
	r.mu.Lock()
	if r.migratedUsers == nil {
		r.migratedUsers = make(map[string]bool)
	}
	r.migratedUsers[userID] = true
	r.mu.Unlock()
}

// ensureUserMigrated lazily migrates a user's legacy RTDB cards into Firestore at most once.
// Concurrent requests for the same user are serialized by a per-user mutex.
func (r *StoreRepository) ensureUserMigrated(ctx context.Context, userID string) {
	if r.primary == nil || r.legacy == nil || r.isMigratedLocal(userID) {
		return
	}

	userMu := r.getUserMigrationLock(userID)
	userMu.Lock()
	defer userMu.Unlock()

	if r.isMigratedLocal(userID) {
		return
	}

	res, err := MigrateUserFromRTDB(ctx, r.primary, r.legacy, userID, false, r.now)
	if err != nil {
		log.Printf("storage.ensureUserMigrated: lazy migration failed (userID=%s): %v", redact.UserID(userID), err)
		return
	}
	if res.AlreadyMigrated || res.MarkedMigrated {
		r.markMigratedLocal(userID)
	}
	if res.MarkedMigrated {
		r.invalidateCache(userID)
	}
}

func (r *StoreRepository) GetAllCards(ctx context.Context, userID string) map[string]models.Namecard {
	// 0. Check per-user short-TTL in-memory cache first
	if cached, ok := r.getCachedCards(userID); ok {
		return cached
	}

	// 1. Firestore-primary read with one-time per-user lazy migration from RTDB
	if r.primary != nil {
		if r.legacy != nil {
			r.ensureUserMigrated(ctx, userID)
		}
		res, err := r.primary.GetUserCards(ctx, userID)
		if err != nil {
			log.Printf("storage.GetAllCards: Firestore list failed (userID=%s): %v", redact.UserID(userID), err)
			return map[string]models.Namecard{}
		}
		r.setCachedCards(userID, res)
		return cloneCardMap(res)
	}

	// 2. Pure in-memory mode (primary == nil)
	r.mu.RLock()
	copied := cloneCardMap(r.memCards[userID])
	r.mu.RUnlock()
	r.setCachedCards(userID, copied)
	return copied
}

func (r *StoreRepository) GetCardByID(ctx context.Context, userID, cardID string) *models.Namecard {
	if cardID == "" {
		return nil
	}

	// 1. Check per-user short-TTL in-memory cache first
	if card, hit := r.getCachedCard(userID, cardID); hit {
		return card
	}

	// 2. Firestore-primary single-document read
	if r.primary != nil {
		if r.legacy != nil {
			r.ensureUserMigrated(ctx, userID)
		}
		card, err := r.primary.GetCard(ctx, userID, cardID)
		if err != nil {
			log.Printf("storage.GetCardByID: Firestore get failed (userID=%s cardID=%s): %v", redact.UserID(userID), cardID, err)
			return nil
		}
		if card == nil {
			return nil
		}
		copied := *card
		return &copied
	}

	// 3. Pure in-memory mode (primary == nil)
	r.mu.RLock()
	c, ok := r.memCards[userID][cardID]
	r.mu.RUnlock()
	if !ok {
		return nil
	}
	copied := c
	return &copied
}

func (r *StoreRepository) GetNameFromCard(ctx context.Context, userID, cardID string) string {
	c := r.GetCardByID(ctx, userID, cardID)
	if c == nil {
		return ""
	}
	if strings.TrimSpace(c.Name) == "" {
		return "這位聯絡人"
	}
	return c.Name
}

func (r *StoreRepository) AddNamecard(ctx context.Context, card models.Namecard, userID string) string {
	if card.CreatedAt == "" {
		card.CreatedAt = r.now().Format(time.RFC3339)
	}
	cardID := card.CardID
	if cardID == "" {
		if r.primary != nil {
			cardID = r.primary.NewCardID(userID)
		} else {
			cardID = "-" + strings.ReplaceAll(uuid.NewString()[:16], "-", "")
		}
	}
	card.CardID = cardID

	// Save to Firestore only (never write to legacy RTDB)
	if r.primary != nil {
		if err := r.primary.SetCard(ctx, userID, cardID, card); err != nil {
			log.Printf("storage.AddNamecard: Firestore set failed (userID=%s cardID=%s): %v", redact.UserID(userID), cardID, err)
			return ""
		}
		r.invalidateCache(userID)
		return cardID
	}

	// Pure in-memory mode (primary == nil)
	r.mu.Lock()
	if r.memCards == nil {
		r.memCards = make(map[string]map[string]models.Namecard)
	}
	if r.memCards[userID] == nil {
		r.memCards[userID] = make(map[string]models.Namecard)
	}
	r.memCards[userID][cardID] = card
	delete(r.cardCache, userID)
	r.mu.Unlock()

	return cardID
}

func (r *StoreRepository) UpdateNamecard(ctx context.Context, userID, cardID string, updated models.Namecard) bool {
	existing := r.GetCardByID(ctx, userID, cardID)
	if existing == nil {
		return false
	}
	existing.Name = updated.Name
	existing.Title = updated.Title
	existing.Company = updated.Company
	existing.Address = updated.Address
	existing.Phone = updated.Phone
	existing.Email = updated.Email

	if r.primary != nil {
		if err := r.primary.SetCard(ctx, userID, cardID, *existing); err != nil {
			log.Printf("storage.UpdateNamecard: Firestore set failed (userID=%s cardID=%s): %v", redact.UserID(userID), cardID, err)
			return false
		}
		r.updateCachedCard(userID, cardID, *existing)
		return true
	}

	r.mu.Lock()
	if r.memCards == nil {
		r.memCards = make(map[string]map[string]models.Namecard)
	}
	if r.memCards[userID] == nil {
		r.memCards[userID] = make(map[string]models.Namecard)
	}
	r.memCards[userID][cardID] = *existing
	if entry, ok := r.cardCache[userID]; ok && r.now().Before(entry.expiresAt) {
		if entry.cards == nil {
			entry.cards = make(map[string]models.Namecard)
		}
		entry.cards[cardID] = *existing
		r.cardCache[userID] = entry
	}
	r.mu.Unlock()
	return true
}

func (r *StoreRepository) UpdateNamecardMemo(ctx context.Context, userID, cardID, memo string) bool {
	return r.UpdateNamecardField(ctx, userID, cardID, "memo", memo)
}

func (r *StoreRepository) UpdateNamecardField(ctx context.Context, userID, cardID, field, value string) bool {
	card := r.GetCardByID(ctx, userID, cardID)
	if card == nil {
		return false
	}
	switch strings.ToLower(field) {
	case "name":
		card.Name = value
	case "title":
		card.Title = value
	case "company":
		card.Company = value
	case "address":
		card.Address = value
	case "phone":
		card.Phone = value
	case "email":
		card.Email = value
	case "memo":
		card.Memo = value
	default:
		return false
	}

	if r.primary != nil {
		if err := r.primary.SetCard(ctx, userID, cardID, *card); err != nil {
			log.Printf("storage.UpdateNamecardField: Firestore set failed (userID=%s cardID=%s field=%s): %v", redact.UserID(userID), cardID, field, err)
			return false
		}
		r.updateCachedCard(userID, cardID, *card)
		return true
	}

	r.mu.Lock()
	if r.memCards == nil {
		r.memCards = make(map[string]map[string]models.Namecard)
	}
	if r.memCards[userID] == nil {
		r.memCards[userID] = make(map[string]models.Namecard)
	}
	r.memCards[userID][cardID] = *card
	if entry, ok := r.cardCache[userID]; ok && r.now().Before(entry.expiresAt) {
		if entry.cards == nil {
			entry.cards = make(map[string]models.Namecard)
		}
		entry.cards[cardID] = *card
		r.cardCache[userID] = entry
	}
	r.mu.Unlock()
	return true
}

func (r *StoreRepository) CheckIfCardExists(ctx context.Context, card models.Namecard, userID string) string {
	all := r.GetAllCards(ctx, userID)
	if len(all) == 0 {
		return ""
	}
	cids := sortedCardIDs(all)
	for _, cid := range cids {
		if models.IsDuplicateCard(all[cid], card) {
			return cid
		}
	}
	return ""
}

func findRedundantCardIDs(all map[string]models.Namecard) []string {
	if len(all) <= 1 {
		return nil
	}

	cids := sortedCardIDs(all)
	kept := make([]models.Namecard, 0, len(cids))
	var redundant []string

	for _, cid := range cids {
		card := all[cid]
		isDup := false
		for _, k := range kept {
			if models.IsDuplicateCard(k, card) {
				isDup = true
				break
			}
		}
		if isDup {
			redundant = append(redundant, cid)
		} else {
			kept = append(kept, card)
		}
	}
	return redundant
}

// CountRedundantCards returns the number of duplicate cards that RemoveRedundantData would remove.
func CountRedundantCards(all map[string]models.Namecard) int {
	return len(findRedundantCardIDs(all))
}

func (r *StoreRepository) RemoveRedundantData(ctx context.Context, userID string) (deleted int, failed int) {
	all := r.GetAllCards(ctx, userID)
	if len(all) <= 1 {
		r.invalidateCache(userID)
		return 0, 0
	}

	redundant := findRedundantCardIDs(all)

	for _, cid := range redundant {
		// Delete duplicate from Firestore only (never delete from legacy RTDB)
		if r.primary != nil {
			if err := r.primary.DeleteCard(ctx, userID, cid); err != nil {
				log.Printf("storage.RemoveRedundantData: Firestore delete failed (userID=%s cardID=%s): %v", redact.UserID(userID), cid, err)
				failed++
				continue
			}
		} else {
			r.mu.Lock()
			if r.memCards[userID] != nil {
				delete(r.memCards[userID], cid)
			}
			r.mu.Unlock()
		}
		deleted++
	}

	if failed == 0 || deleted > 0 {
		r.invalidateCache(userID)
	}
	return deleted, failed
}

func sortedCardIDs(cards map[string]models.Namecard) []string {
	cids := make([]string, 0, len(cards))
	for cid := range cards {
		cids = append(cids, cid)
	}
	sort.Slice(cids, func(i, j int) bool {
		ci, cj := cards[cids[i]], cards[cids[j]]
		if ci.CreatedAt != cj.CreatedAt {
			return ci.CreatedAt < cj.CreatedAt
		}
		return cids[i] < cids[j]
	})
	return cids
}

func (r *StoreRepository) GetNamecardStatistics(ctx context.Context, userID string) models.Statistics {
	all := r.GetAllCards(ctx, userID)
	if len(all) == 0 {
		return models.Statistics{
			Total:      0,
			ThisMonth:  0,
			TopCompany: "無",
		}
	}

	total := len(all)
	now := time.Now()
	thisMonthCount := 0
	companyCounts := make(map[string]int)

	for _, card := range all {
		if card.CreatedAt != "" {
			if t, err := parseISO(card.CreatedAt); err == nil {
				if t.Year() == now.Year() && t.Month() == now.Month() {
					thisMonthCount++
				}
			}
		}
		comp := strings.TrimSpace(card.Company)
		if comp != "" && !strings.EqualFold(comp, "N/A") {
			companyCounts[comp]++
		}
	}

	topCompany := "無"
	maxCount := 0
	for comp, count := range companyCounts {
		if count > maxCount {
			maxCount = count
			topCompany = fmt.Sprintf("%s (%d張)", comp, count)
		}
	}

	return models.Statistics{
		Total:      total,
		ThisMonth:  thisMonthCount,
		TopCompany: topCompany,
	}
}

func parseISO(s string) (time.Time, error) {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid time: %s", s)
}

func (r *StoreRepository) UploadQRCodeToStorage(ctx context.Context, pngBytes []byte, userID, cardID string) string {
	store := r.qrStore
	if store == nil && r.storageBucket != nil {
		store = &gcsQRObjectStore{bucket: r.storageBucket}
	}
	if store == nil {
		return ""
	}

	blobName := fmt.Sprintf("qrcodes/%s/%s-%s.png", userID, cardID, uuid.NewString())
	if err := store.WritePNG(ctx, blobName, pngBytes); err != nil {
		log.Printf("storage.UploadQRCodeToStorage: write failed (userID=%s cardID=%s): %v", redact.UserID(userID), cardID, err)
		return ""
	}

	now := time.Now()
	if r.nowFunc != nil {
		now = r.nowFunc()
	}
	signedURL, err := store.SignedURL(blobName, &gcs.SignedURLOptions{
		Scheme:  gcs.SigningSchemeV4,
		Method:  http.MethodGet,
		Expires: now.Add(time.Duration(config.QRCodeSignedURLTTLSeconds) * time.Second),
	})
	if err != nil {
		log.Printf("storage.UploadQRCodeToStorage: V4 SignedURL failed (ensure service account has iam.serviceAccounts.signBlob) (userID=%s cardID=%s): %v", redact.UserID(userID), cardID, err)
		return ""
	}
	return signedURL
}
