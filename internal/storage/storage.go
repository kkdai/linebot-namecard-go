package storage

import (
	"context"
	"fmt"
	"log"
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
)

// CardRepository defines all namecard data and QR storage operations.
type CardRepository interface {
	GetAllCards(ctx context.Context, userID string) map[string]models.Namecard
	GetCardByID(ctx context.Context, userID, cardID string) *models.Namecard
	GetNameFromCard(ctx context.Context, userID, cardID string) string
	AddNamecard(ctx context.Context, card models.Namecard, userID string) string
	UpdateNamecard(ctx context.Context, userID, cardID string, updated models.Namecard) bool
	UpdateNamecardMemo(ctx context.Context, cardID, userID, memo string) bool
	UpdateNamecardField(ctx context.Context, userID, cardID, field, value string) bool
	CheckIfCardExists(ctx context.Context, card models.Namecard, userID string) string
	RemoveRedundantData(ctx context.Context, userID string)
	GetNamecardStatistics(ctx context.Context, userID string) models.Statistics
	UploadQRCodeToStorage(ctx context.Context, pngBytes []byte, userID, cardID string) string
}

// DefaultCacheTTL is the default time-to-live for per-user in-memory card cache.
const DefaultCacheTTL = 30 * time.Second

type cardCacheEntry struct {
	cards     map[string]models.Namecard
	expiresAt time.Time
}

// StoreRepository implements CardRepository using Shared Memory + Cloud Firestore (and optional Firebase RTDB + Cloud Storage).
type StoreRepository struct {
	mu            sync.RWMutex
	memCards      map[string]map[string]models.Namecard
	cardCache     map[string]cardCacheEntry
	cacheTTL      time.Duration
	nowFunc       func() time.Time
	remoteLoader  func(ctx context.Context, userID string) (map[string]models.Namecard, bool)
	firestoreCli  *firestore.Client
	rtdbCli       *db.Client
	storageBucket *gcs.BucketHandle
	bucketName    string
	UploadQRFunc  func(ctx context.Context, pngBytes []byte, userID, cardID string) string
}

// NewStoreRepository creates a StoreRepository. If cloud clients are nil, it operates in shared-memory mode.
func NewStoreRepository(fsClient *firestore.Client, rtdbClient *db.Client, bucket *gcs.BucketHandle, bucketName string) *StoreRepository {
	return &StoreRepository{
		memCards:      make(map[string]map[string]models.Namecard),
		cardCache:     make(map[string]cardCacheEntry),
		cacheTTL:      DefaultCacheTTL,
		nowFunc:       time.Now,
		firestoreCli:  fsClient,
		rtdbCli:       rtdbClient,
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

func (r *StoreRepository) invalidateCache(userID string) {
	r.mu.Lock()
	delete(r.cardCache, userID)
	r.mu.Unlock()
}

func (r *StoreRepository) GetAllCards(ctx context.Context, userID string) map[string]models.Namecard {
	// 0. Check per-user short-TTL in-memory cache first
	if cached, ok := r.getCachedCards(userID); ok {
		return cached
	}

	// Optional remote loader hook (used in unit tests to verify cloud-backed cache behavior)
	if r.remoteLoader != nil {
		if res, ok := r.remoteLoader(ctx, userID); ok {
			r.cacheUserCards(userID, res)
			r.setCachedCards(userID, res)
			return cloneCardMap(res)
		}
	}

	// 1. Try Firebase RTDB if configured (preserves backward compatibility with existing Python data)
	if r.rtdbCli != nil {
		ref := r.rtdbCli.NewRef(fmt.Sprintf("%s/%s", config.NamecardPath, userID))
		var raw map[string]map[string]any
		if err := ref.Get(ctx, &raw); err != nil {
			log.Printf("storage.GetAllCards: RTDB get failed (userID=%s): %v", userID, err)
		} else if len(raw) > 0 {
			res := make(map[string]models.Namecard, len(raw))
			for cid, data := range raw {
				card := models.NamecardFromMap(data)
				card.CardID = cid
				res[cid] = card
			}
			r.cacheUserCards(userID, res)
			r.setCachedCards(userID, res)
			return res
		}
	}

	// 2. Try Cloud Firestore
	if r.firestoreCli != nil {
		col := r.firestoreCli.Collection(config.FirestoreNamecardCollection).Doc(userID).Collection("cards")
		snaps, err := col.Documents(ctx).GetAll()
		if err != nil {
			log.Printf("storage.GetAllCards: Firestore list failed (userID=%s): %v", userID, err)
		} else if len(snaps) > 0 {
			res := make(map[string]models.Namecard, len(snaps))
			for _, s := range snaps {
				card := models.NamecardFromMap(s.Data())
				card.CardID = s.Ref.ID
				res[s.Ref.ID] = card
			}
			r.cacheUserCards(userID, res)
			r.setCachedCards(userID, res)
			return res
		}
	}

	// 3. Fallback to shared in-memory cache
	r.mu.RLock()
	copied := cloneCardMap(r.memCards[userID])
	r.mu.RUnlock()
	r.setCachedCards(userID, copied)
	return copied
}

func (r *StoreRepository) cacheUserCards(userID string, cards map[string]models.Namecard) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.memCards[userID] = make(map[string]models.Namecard, len(cards))
	for k, v := range cards {
		r.memCards[userID][k] = v
	}
}

func (r *StoreRepository) GetCardByID(ctx context.Context, userID, cardID string) *models.Namecard {
	if cardID == "" {
		return nil
	}
	all := r.GetAllCards(ctx, userID)
	if c, ok := all[cardID]; ok {
		copied := c
		return &copied
	}
	return nil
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
		card.CreatedAt = time.Now().Format(time.RFC3339)
	}
	cardID := card.CardID
	if cardID == "" {
		cardID = "-" + strings.ReplaceAll(uuid.NewString()[:16], "-", "")
	}
	card.CardID = cardID

	// Save to RTDB if configured
	if r.rtdbCli != nil {
		ref := r.rtdbCli.NewRef(fmt.Sprintf("%s/%s", config.NamecardPath, userID))
		if pushRef, err := ref.Push(ctx, card.ToMap()); err != nil {
			log.Printf("storage.AddNamecard: RTDB push failed (userID=%s cardID=%s): %v", userID, cardID, err)
		} else if pushRef.Key != "" {
			cardID = pushRef.Key
			card.CardID = cardID
		}
	}

	// Save to Firestore if configured
	if r.firestoreCli != nil {
		docRef := r.firestoreCli.Collection(config.FirestoreNamecardCollection).Doc(userID).Collection("cards").Doc(cardID)
		if _, err := docRef.Set(ctx, card.ToMap()); err != nil {
			log.Printf("storage.AddNamecard: Firestore set failed (userID=%s cardID=%s): %v", userID, cardID, err)
		}
	}

	// Save to shared memory and invalidate TTL cache
	r.mu.Lock()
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

	if r.rtdbCli != nil {
		ref := r.rtdbCli.NewRef(fmt.Sprintf("%s/%s/%s", config.NamecardPath, userID, cardID))
		if err := ref.Update(ctx, map[string]any{
			"name":    existing.Name,
			"title":   existing.Title,
			"company": existing.Company,
			"address": existing.Address,
			"phone":   existing.Phone,
			"email":   existing.Email,
		}); err != nil {
			log.Printf("storage.UpdateNamecard: RTDB update failed (userID=%s cardID=%s): %v", userID, cardID, err)
		}
	}
	if r.firestoreCli != nil {
		docRef := r.firestoreCli.Collection(config.FirestoreNamecardCollection).Doc(userID).Collection("cards").Doc(cardID)
		if _, err := docRef.Set(ctx, existing.ToMap()); err != nil {
			log.Printf("storage.UpdateNamecard: Firestore set failed (userID=%s cardID=%s): %v", userID, cardID, err)
		}
	}

	r.mu.Lock()
	if r.memCards[userID] == nil {
		r.memCards[userID] = make(map[string]models.Namecard)
	}
	r.memCards[userID][cardID] = *existing
	delete(r.cardCache, userID)
	r.mu.Unlock()
	return true
}

func (r *StoreRepository) UpdateNamecardMemo(ctx context.Context, cardID, userID, memo string) bool {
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

	if r.rtdbCli != nil {
		ref := r.rtdbCli.NewRef(fmt.Sprintf("%s/%s/%s", config.NamecardPath, userID, cardID))
		if err := ref.Update(ctx, map[string]any{field: value}); err != nil {
			log.Printf("storage.UpdateNamecardField: RTDB update failed (userID=%s cardID=%s field=%s): %v", userID, cardID, field, err)
		}
	}
	if r.firestoreCli != nil {
		docRef := r.firestoreCli.Collection(config.FirestoreNamecardCollection).Doc(userID).Collection("cards").Doc(cardID)
		if _, err := docRef.Set(ctx, card.ToMap()); err != nil {
			log.Printf("storage.UpdateNamecardField: Firestore set failed (userID=%s cardID=%s field=%s): %v", userID, cardID, field, err)
		}
	}

	r.mu.Lock()
	if r.memCards[userID] == nil {
		r.memCards[userID] = make(map[string]models.Namecard)
	}
	r.memCards[userID][cardID] = *card
	delete(r.cardCache, userID)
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

func (r *StoreRepository) RemoveRedundantData(ctx context.Context, userID string) {
	defer r.invalidateCache(userID)

	all := r.GetAllCards(ctx, userID)
	if len(all) <= 1 {
		return
	}

	cids := sortedCardIDs(all)
	kept := make([]models.Namecard, 0, len(cids))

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
			// Delete duplicate
			if r.rtdbCli != nil {
				ref := r.rtdbCli.NewRef(fmt.Sprintf("%s/%s/%s", config.NamecardPath, userID, cid))
				if err := ref.Delete(ctx); err != nil {
					log.Printf("storage.RemoveRedundantData: RTDB delete failed (userID=%s cardID=%s): %v", userID, cid, err)
				}
			}
			if r.firestoreCli != nil {
				docRef := r.firestoreCli.Collection(config.FirestoreNamecardCollection).Doc(userID).Collection("cards").Doc(cid)
				if _, err := docRef.Delete(ctx); err != nil {
					log.Printf("storage.RemoveRedundantData: Firestore delete failed (userID=%s cardID=%s): %v", userID, cid, err)
				}
			}
			r.mu.Lock()
			if r.memCards[userID] != nil {
				delete(r.memCards[userID], cid)
			}
			r.mu.Unlock()
		} else {
			kept = append(kept, card)
		}
	}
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
	if r.UploadQRFunc != nil {
		return r.UploadQRFunc(ctx, pngBytes, userID, cardID)
	}
	if r.storageBucket == nil {
		return ""
	}

	blobName := fmt.Sprintf("qrcodes/%s/%s.png", userID, cardID)
	obj := r.storageBucket.Object(blobName)
	w := obj.NewWriter(ctx)
	w.ContentType = "image/png"
	if _, err := w.Write(pngBytes); err != nil {
		log.Printf("storage.UploadQRCodeToStorage: write failed (userID=%s cardID=%s): %v", userID, cardID, err)
		_ = w.Close()
		return ""
	}
	if err := w.Close(); err != nil {
		log.Printf("storage.UploadQRCodeToStorage: close failed (userID=%s cardID=%s): %v", userID, cardID, err)
		return ""
	}

	// Make publicly readable (matching blob.make_public() in Python)
	if err := obj.ACL().Set(ctx, gcs.AllUsers, gcs.RoleReader); err != nil {
		log.Printf("storage.UploadQRCodeToStorage: ACL set failed (userID=%s cardID=%s): %v", userID, cardID, err)
	}

	return fmt.Sprintf("https://storage.googleapis.com/%s/%s", r.bucketName, blobName)
}
