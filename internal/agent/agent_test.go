package agent

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/adk/memory"
	"google.golang.org/adk/model"
	"google.golang.org/adk/session"
	"google.golang.org/genai"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

// mockADKModel implements google.golang.org/adk/model.LLM to test the full ADK Runner + FunctionTools loop deterministically.
type mockADKModel struct {
	turn int
}

func (m *mockADKModel) Name() string {
	return "mock-gemini-3-flash"
}

func (m *mockADKModel) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		m.turn++
		switch m.turn {
		case 1:
			// Step 1: Model calls get_all_namecards
			yield(&model.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						genai.NewPartFromFunctionCall("get_all_namecards", map[string]any{}),
					},
				},
			}, nil)
		case 2:
			// Step 2: Model calls display_namecard for card_123
			yield(&model.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						genai.NewPartFromFunctionCall("display_namecard", map[string]any{
							"card_id": "card_123",
						}),
					},
				},
			}, nil)
		default:
			// Step 3: Model returns final text response
			yield(&model.LLMResponse{
				Content: genai.NewContentFromText("為您找到王大明的名片！", genai.RoleModel),
			}, nil)
		}
	}
}

func TestADKService_RunQueryWithFunctionToolsAndFirestoreSession(t *testing.T) {
	ctx := context.Background()
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	repo.AddNamecard(ctx, models.Namecard{
		CardID:  "card_123",
		Name:    "王大明",
		Company: "谷歌",
		Phone:   "0912-345-678",
		Email:   "daming@google.com",
	}, "user_abc")

	stateStore := internalmem.NewUserStateStore(nil)
	sessionSvc := internalmem.NewFirestoreSessionService(nil)
	memorySvc := internalmem.NewFirestoreMemoryService(nil)

	adkSvc, err := NewADKService(
		ctx,
		"test-project",
		"global",
		repo,
		stateStore,
		sessionSvc,
		memorySvc,
		&mockADKModel{},
	)
	if err != nil {
		t.Fatalf("NewADKService failed: %v", err)
	}

	res, err := adkSvc.RunQuery(ctx, "user_abc", "找王大明的名片")
	if err != nil {
		t.Fatalf("RunQuery failed: %v", err)
	}

	if res.ReplyText != "為您找到王大明的名片！" {
		t.Errorf("unexpected reply text: %q", res.ReplyText)
	}
	if len(res.FoundCardIDs) != 1 || res.FoundCardIDs[0] != "card_123" {
		t.Errorf("expected FoundCardIDs=[card_123], got %v", res.FoundCardIDs)
	}
}

func TestSearchNamecards(t *testing.T) {
	ctx := context.Background()
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	const userID = "user-search"

	repo.AddNamecard(ctx, models.Namecard{
		CardID:  "c1",
		Name:    "王 大 明",
		Title:   "資深工程師",
		Company: "Ｇｏｏｇｌｅ　Ｔａｉｗａｎ",
		Phone:   "#886-02-1234-5678,101",
		Email:   "David.Wang@Google.com",
		Memo:    "在 GDG Taipei 活動認識",
	}, userID)
	repo.AddNamecard(ctx, models.Namecard{
		CardID:  "c2",
		Name:    "陳小美",
		Title:   "產品經理",
		Company: "Meta Taiwan",
		Phone:   "+886-0912-345-678",
		Email:   "amy@meta.com",
		Memo:    "合作提案窗口",
	}, userID)

	tests := []struct {
		name      string
		query     string
		wantIDs   []string
		wantTotal int
	}{
		{"match normalized name", "王大明", []string{"c1"}, 1},
		{"match fullwidth company lowercase", "google", []string{"c1"}, 1},
		{"match title", "產品經理", []string{"c2"}, 1},
		{"match email case-insensitive", "david.wang@google.com", []string{"c1"}, 1},
		{"match phone digits across formatting", "0912-345-678", []string{"c2"}, 1},
		{"match phone substring", "021234", []string{"c1"}, 1},
		{"match memo", "gdg taipei", []string{"c1"}, 1},
		{"match multiple cards", "taiwan", []string{"c1", "c2"}, 2},
		{"no match", "不存在的關鍵字", nil, 0},
		{"empty query", "   ", nil, 0},
		{"NA query", "N/A", nil, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cards, total := SearchNamecards(ctx, repo, userID, tt.query, 0)
			if total != tt.wantTotal {
				t.Fatalf("SearchNamecards(%q) total = %d, want %d", tt.query, total, tt.wantTotal)
			}
			if len(cards) != len(tt.wantIDs) {
				t.Fatalf("SearchNamecards(%q) len(cards) = %d, want %d", tt.query, len(cards), len(tt.wantIDs))
			}
			gotSet := make(map[string]bool, len(cards))
			for _, c := range cards {
				gotSet[c.CardID] = true
			}
			for _, id := range tt.wantIDs {
				if !gotSet[id] {
					t.Errorf("SearchNamecards(%q) missing expected card %q", tt.query, id)
				}
			}
		})
	}
}

func TestSearchNamecards_LimitTruncation(t *testing.T) {
	ctx := context.Background()
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	const userID = "user-limit"

	for i := 0; i < 60; i++ {
		repo.AddNamecard(ctx, models.Namecard{
			CardID:  fmt.Sprintf("card-%02d", i),
			Name:    fmt.Sprintf("工程師%02d", i),
			Company: "Tech Corp",
		}, userID)
	}

	// Default limit (0 -> 10)
	cards, total := SearchNamecards(ctx, repo, userID, "Tech", 0)
	if total != 60 || len(cards) != DefaultSearchLimit {
		t.Errorf("default limit: got len=%d total=%d, want len=%d total=60", len(cards), total, DefaultSearchLimit)
	}

	// Custom limit (3)
	cards, total = SearchNamecards(ctx, repo, userID, "Tech", 3)
	if total != 60 || len(cards) != 3 {
		t.Errorf("custom limit 3: got len=%d total=%d, want len=3 total=60", len(cards), total)
	}

	// Limit above MaxSearchLimit capped at 50
	cards, total = SearchNamecards(ctx, repo, userID, "Tech", 100)
	if total != 60 || len(cards) != MaxSearchLimit {
		t.Errorf("capped limit: got len=%d total=%d, want len=%d total=60", len(cards), total, MaxSearchLimit)
	}
}

// inspectToolResponseModel calls a configured tool on turn 1, captures the FunctionResponse on turn 2,
// and optionally calls display_namecard before returning a final text reply.
type inspectToolResponseModel struct {
	toolName     string
	toolArgs     map[string]any
	displayID    string
	turn         int
	toolResponse map[string]any
}

func (m *inspectToolResponseModel) Name() string { return "mock-inspect-model" }

func (m *inspectToolResponseModel) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		m.turn++
		switch m.turn {
		case 1:
			yield(&model.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						genai.NewPartFromFunctionCall(m.toolName, m.toolArgs),
					},
				},
			}, nil)
		case 2:
			for _, c := range req.Contents {
				for _, p := range c.Parts {
					if p != nil && p.FunctionResponse != nil && p.FunctionResponse.Name == m.toolName {
						m.toolResponse = p.FunctionResponse.Response
					}
				}
			}
			if m.displayID != "" {
				yield(&model.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							genai.NewPartFromFunctionCall("display_namecard", map[string]any{
								"card_id": m.displayID,
							}),
						},
					},
				}, nil)
				return
			}
			yield(&model.LLMResponse{
				Content: genai.NewContentFromText("完成查詢", genai.RoleModel),
			}, nil)
		default:
			yield(&model.LLMResponse{
				Content: genai.NewContentFromText("已為您找到名片！", genai.RoleModel),
			}, nil)
		}
	}
}

func TestADKService_SearchNamecardsAndGetAllCap(t *testing.T) {
	ctx := context.Background()
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	const userID = "user-cap"

	for i := 0; i < 60; i++ {
		repo.AddNamecard(ctx, models.Namecard{
			CardID:  fmt.Sprintf("c-%02d", i),
			Name:    fmt.Sprintf("聯絡人%02d", i),
			Company: "Common Corp",
		}, userID)
	}
	repo.AddNamecard(ctx, models.Namecard{
		CardID:  "c-special",
		Name:    "林特別",
		Company: "Unique Labs",
	}, userID)

	// 1. Verify search_namecards returns only matching candidate, not all 61 cards
	searchModel := &inspectToolResponseModel{
		toolName:  "search_namecards",
		toolArgs:  map[string]any{"query": "Unique", "limit": 5},
		displayID: "c-special",
	}
	adkSearch, err := NewADKService(ctx, "test-project", "global", repo,
		internalmem.NewUserStateStore(nil),
		internalmem.NewFirestoreSessionService(nil),
		internalmem.NewFirestoreMemoryService(nil),
		searchModel,
	)
	if err != nil {
		t.Fatalf("NewADKService failed: %v", err)
	}
	res, err := adkSearch.RunQuery(ctx, userID, "找 Unique Labs 的名片")
	if err != nil {
		t.Fatalf("RunQuery(search) failed: %v", err)
	}
	if len(res.FoundCardIDs) != 1 || res.FoundCardIDs[0] != "c-special" {
		t.Errorf("expected FoundCardIDs=[c-special], got %v", res.FoundCardIDs)
	}
	if cards, ok := searchModel.toolResponse["cards"].([]any); !ok || len(cards) != 1 {
		t.Errorf("expected search_namecards to return 1 card, got %#v", searchModel.toolResponse)
	}

	// 2. Verify get_all_namecards caps at MaxGetAllLimit (50) and reports total=61 & truncated=true
	getAllModel := &inspectToolResponseModel{
		toolName: "get_all_namecards",
		toolArgs: map[string]any{},
	}
	adkGetAll, err := NewADKService(ctx, "test-project", "global", repo,
		internalmem.NewUserStateStore(nil),
		internalmem.NewFirestoreSessionService(nil),
		internalmem.NewFirestoreMemoryService(nil),
		getAllModel,
	)
	if err != nil {
		t.Fatalf("NewADKService failed: %v", err)
	}
	if _, err := adkGetAll.RunQuery(ctx, userID, "列出全部名片"); err != nil {
		t.Fatalf("RunQuery(get_all) failed: %v", err)
	}
	cards, ok := getAllModel.toolResponse["cards"].([]any)
	if !ok || len(cards) != MaxGetAllLimit {
		t.Errorf("expected get_all_namecards to cap at %d cards, got %#v", MaxGetAllLimit, getAllModel.toolResponse["cards"])
	}
	if total, ok := getAllModel.toolResponse["total"].(float64); !ok || int(total) != 61 {
		t.Errorf("expected total=61, got %#v", getAllModel.toolResponse["total"])
	}
	if truncated, ok := getAllModel.toolResponse["truncated"].(bool); !ok || !truncated {
		t.Errorf("expected truncated=true, got %#v", getAllModel.toolResponse["truncated"])
	}
}

func TestADKService_UpdateToolsSetExpiresAt(t *testing.T) {
	ctx := context.Background()
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	const userID = "user-update-ttl"
	repo.AddNamecard(ctx, models.Namecard{
		CardID: "c-1",
		Name:   "王大明",
		Phone:  "0912-345-678",
	}, userID)

	tests := []struct {
		name           string
		toolName       string
		toolArgs       map[string]any
		wantUpdateType string
	}{
		{
			name:           "update_namecard_memo sets ExpiresAt",
			toolName:       "update_namecard_memo",
			toolArgs:       map[string]any{"card_id": "c-1", "memo": "重要客戶"},
			wantUpdateType: "memo",
		},
		{
			name:           "update_namecard_field sets ExpiresAt",
			toolName:       "update_namecard_field",
			toolArgs:       map[string]any{"card_id": "c-1", "field": "phone", "value": "0988-000-111"},
			wantUpdateType: "field",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := 5000.0
			stateStore := internalmem.NewUserStateStore(nil)
			stateStore.NowFunc = func() float64 { return now }

			m := &inspectToolResponseModel{
				toolName: tt.toolName,
				toolArgs: tt.toolArgs,
			}
			svc, err := NewADKService(ctx, "test-project", "global", repo,
				stateStore,
				internalmem.NewFirestoreSessionService(nil),
				internalmem.NewFirestoreMemoryService(nil),
				m,
			)
			if err != nil {
				t.Fatalf("NewADKService failed: %v", err)
			}
			if _, err := svc.RunQuery(ctx, userID, "更新名片"); err != nil {
				t.Fatalf("RunQuery failed: %v", err)
			}

			st, ok := stateStore.Get(ctx, userID)
			if !ok {
				t.Fatalf("expected pending_update state to be stored")
			}
			if st.Action != models.ActionPendingUpdate || st.UpdateType != tt.wantUpdateType {
				t.Errorf("unexpected state: %+v", st)
			}
			wantExpiry := now + config.InteractiveStateTimeoutSeconds
			if st.ExpiresAt != wantExpiry {
				t.Errorf("expected ExpiresAt=%v, got %v", wantExpiry, st.ExpiresAt)
			}

			// Verify state expires once clock reaches ExpiresAt
			now = wantExpiry
			if _, ok := stateStore.Get(ctx, userID); ok {
				t.Errorf("expected pending_update state to be expired at %v", now)
			}
		})
	}
}

func TestADKService_UpdateToolsValidationAndFailure(t *testing.T) {
	ctx := context.Background()
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	const userID = "user-update-tool"

	repo.AddNamecard(ctx, models.Namecard{
		CardID:  "card-1",
		Name:    "王大明",
		Company: "Google",
	}, userID)

	tests := []struct {
		name           string
		toolName       string
		toolArgs       map[string]any
		wantSuccess    bool
		wantPendingSet bool
	}{
		{
			name:           "update_namecard_memo fails when card does not exist",
			toolName:       "update_namecard_memo",
			toolArgs:       map[string]any{"card_id": "missing-card", "memo": "新備忘錄"},
			wantSuccess:    false,
			wantPendingSet: false,
		},
		{
			name:           "update_namecard_field fails when card does not exist",
			toolName:       "update_namecard_field",
			toolArgs:       map[string]any{"card_id": "missing-card", "field": "title", "value": "CTO"},
			wantSuccess:    false,
			wantPendingSet: false,
		},
		{
			name:           "update_namecard_field fails on unsupported field",
			toolName:       "update_namecard_field",
			toolArgs:       map[string]any{"card_id": "card-1", "field": "unknown_field", "value": "x"},
			wantSuccess:    false,
			wantPendingSet: false,
		},
		{
			name:           "update_namecard_field succeeds for existing card and valid field",
			toolName:       "update_namecard_field",
			toolArgs:       map[string]any{"card_id": "card-1", "field": "title", "value": "CTO"},
			wantSuccess:    true,
			wantPendingSet: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateStore := internalmem.NewUserStateStore(nil)
			mockModel := &inspectToolResponseModel{
				toolName: tt.toolName,
				toolArgs: tt.toolArgs,
			}
			svc, err := NewADKService(ctx, "test-project", "global", repo,
				stateStore,
				internalmem.NewFirestoreSessionService(nil),
				internalmem.NewFirestoreMemoryService(nil),
				mockModel,
			)
			if err != nil {
				t.Fatalf("NewADKService failed: %v", err)
			}
			if _, err := svc.RunQuery(ctx, userID, "更新名片"); err != nil {
				t.Fatalf("RunQuery failed: %v", err)
			}
			gotSuccess, ok := mockModel.toolResponse["success"].(bool)
			if !ok || gotSuccess != tt.wantSuccess {
				t.Errorf("tool %s response success=%#v, want %v (full response: %#v)", tt.toolName, mockModel.toolResponse["success"], tt.wantSuccess, mockModel.toolResponse)
			}
			_, hasPending := stateStore.Get(ctx, userID)
			if hasPending != tt.wantPendingSet {
				t.Errorf("stateStore pending state = %v, want %v", hasPending, tt.wantPendingSet)
			}
		})
	}
}

type spyMemoryService struct {
	mu       sync.Mutex
	addCalls int
}

func (s *spyMemoryService) AddSessionToMemory(_ context.Context, _ session.Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addCalls++
	return nil
}

func (s *spyMemoryService) SearchMemory(_ context.Context, _ *memory.SearchRequest) (*memory.SearchResponse, error) {
	return &memory.SearchResponse{}, nil
}

type historyRecordingModel struct {
	mu          sync.Mutex
	contentLens []int
}

func (m *historyRecordingModel) Name() string { return "mock-history-model" }

func (m *historyRecordingModel) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		m.mu.Lock()
		m.contentLens = append(m.contentLens, len(req.Contents))
		m.mu.Unlock()

		yield(&model.LLMResponse{
			Content: genai.NewContentFromText("收到", genai.RoleModel),
		}, nil)
	}
}

type fakeSessionDocStore struct {
	mu   sync.Mutex
	docs map[string]map[string]map[string]any
}

func newFakeSessionDocStore() *fakeSessionDocStore {
	return &fakeSessionDocStore{
		docs: make(map[string]map[string]map[string]any),
	}
}

func (f *fakeSessionDocStore) SaveDoc(_ context.Context, collection, docID string, data map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.docs[collection] == nil {
		f.docs[collection] = make(map[string]map[string]any)
	}
	f.docs[collection][docID] = data
	return nil
}

func (f *fakeSessionDocStore) LoadDoc(_ context.Context, collection, docID string) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.docs[collection] == nil {
		return nil, nil
	}
	return f.docs[collection][docID], nil
}

func (f *fakeSessionDocStore) DeleteDoc(_ context.Context, collection, docID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.docs[collection] != nil {
		delete(f.docs[collection], docID)
	}
	return nil
}

func (f *fakeSessionDocStore) ListDocs(_ context.Context, collection string) (map[string]map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]map[string]any, len(f.docs[collection]))
	for k, v := range f.docs[collection] {
		out[k] = v
	}
	return out, nil
}

func TestADKService_SessionRotationAndNoMemoryWrite(t *testing.T) {
	ctx := context.Background()
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	memSpy := &spyMemoryService{}
	recModel := &historyRecordingModel{}
	docStore := newFakeSessionDocStore()
	sessionSvc := internalmem.NewFirestoreSessionService(docStore)

	svc, err := NewADKService(ctx, "test-project", "global", repo,
		internalmem.NewUserStateStore(nil),
		sessionSvc,
		memSpy,
		recModel,
	)
	if err != nil {
		t.Fatalf("NewADKService failed: %v", err)
	}

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	svc.NowFunc = func() time.Time { return now }
	svc.SessionIdleTimeout = 30 * time.Minute
	svc.SessionMaxEvents = 4 // 2 turns = 4 events (user + model each)

	// Turn 1: fresh session -> 1 content
	if _, err := svc.RunQuery(ctx, "user-rot", "第一句"); err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	sess1ID := svc.activeSessions["user-rot"].sessionID
	if sess1ID == "" {
		t.Fatalf("expected active session ID after turn 1")
	}

	// Turn 2 (1 min later): reuses session -> 3 contents (turn1 user, turn1 model, turn2 user)
	now = now.Add(1 * time.Minute)
	if _, err := svc.RunQuery(ctx, "user-rot", "第二句"); err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if got := svc.activeSessions["user-rot"].sessionID; got != sess1ID {
		t.Fatalf("expected turn 2 to reuse session %q, got %q", sess1ID, got)
	}

	// Turn 3 (1 min later): previous session now has 4 events (>= SessionMaxEvents) -> rotates -> 1 content
	now = now.Add(1 * time.Minute)
	if _, err := svc.RunQuery(ctx, "user-rot", "第三句"); err != nil {
		t.Fatalf("turn 3 failed: %v", err)
	}
	sess2ID := svc.activeSessions["user-rot"].sessionID
	if sess2ID == sess1ID {
		t.Fatalf("expected turn 3 to rotate away from %q", sess1ID)
	}
	// Verify old session sess1ID was deleted from both inMemory and DocumentStore
	if _, err := sessionSvc.Get(ctx, &session.GetRequest{
		AppName:   AppName,
		UserID:    "user-rot",
		SessionID: sess1ID,
	}); err == nil {
		t.Errorf("expected rotated-out session %q to be deleted from inMemory", sess1ID)
	}
	if docs, _ := docStore.ListDocs(ctx, config.FirestoreADKSessionCollection); len(docs) != 1 {
		t.Errorf("expected only 1 active session doc in DocumentStore after max-events rotation, got %d (%v)", len(docs), docs)
	}

	// Turn 4 (31 min later, >= SessionIdleTimeout): rotates -> 1 content
	now = now.Add(31 * time.Minute)
	if _, err := svc.RunQuery(ctx, "user-rot", "第四句"); err != nil {
		t.Fatalf("turn 4 failed: %v", err)
	}
	sess3ID := svc.activeSessions["user-rot"].sessionID
	if sess3ID == sess2ID {
		t.Fatalf("expected turn 4 to rotate away from %q", sess2ID)
	}
	// Verify old session sess2ID was deleted from both inMemory and DocumentStore
	if _, err := sessionSvc.Get(ctx, &session.GetRequest{
		AppName:   AppName,
		UserID:    "user-rot",
		SessionID: sess2ID,
	}); err == nil {
		t.Errorf("expected idle-rotated session %q to be deleted from inMemory", sess2ID)
	}
	if docs, _ := docStore.ListDocs(ctx, config.FirestoreADKSessionCollection); len(docs) != 1 {
		t.Errorf("expected only 1 active session doc in DocumentStore after idle rotation, got %d (%v)", len(docs), docs)
	}

	wantLens := []int{1, 3, 1, 1}
	if len(recModel.contentLens) != len(wantLens) {
		t.Fatalf("expected %d model calls, got %v", len(wantLens), recModel.contentLens)
	}
	for i, want := range wantLens {
		if recModel.contentLens[i] != want {
			t.Errorf("turn %d: model saw %d contents, want %d (all: %v)", i+1, recModel.contentLens[i], want, recModel.contentLens)
		}
	}

	if memSpy.addCalls != 0 {
		t.Errorf("expected AddSessionToMemory to be disabled (0 calls), got %d", memSpy.addCalls)
	}
}

// concurrentDisplayModel handles two concurrent RunQuery calls for the same user,
// synchronizing both calls after display_namecard so any shared per-user state would race/contaminate.
type concurrentDisplayModel struct {
	barrier chan struct{}
	arrived sync.WaitGroup
}

func (m *concurrentDisplayModel) Name() string { return "mock-concurrent-display" }

func (m *concurrentDisplayModel) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		var queryText string
		for _, c := range req.Contents {
			for _, p := range c.Parts {
				if p == nil {
					continue
				}
				if c.Role == genai.RoleUser && p.Text != "" {
					queryText = p.Text
				}
			}
		}

		cardID := "card-A"
		if strings.Contains(queryText, "find-B") {
			cardID = "card-B"
		}

		hasDisplayResponse := false
		for _, c := range req.Contents {
			for _, p := range c.Parts {
				if p == nil || p.FunctionResponse == nil || p.FunctionResponse.Name != "display_namecard" {
					continue
				}
				if msg, ok := p.FunctionResponse.Response["message"].(string); ok && strings.Contains(msg, cardID) {
					hasDisplayResponse = true
				}
			}
		}

		if !hasDisplayResponse {
			yield(&model.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						genai.NewPartFromFunctionCall("display_namecard", map[string]any{
							"card_id": cardID,
						}),
					},
				},
			}, nil)
			return
		}

		// Both goroutines wait here AFTER display_namecard has recorded their cardID
		m.arrived.Done()
		<-m.barrier

		yield(&model.LLMResponse{
			Content: genai.NewContentFromText("done:"+cardID, genai.RoleModel),
		}, nil)
	}
}

func TestADKService_ConcurrentSameUserRunQueryIsolatedFoundCards(t *testing.T) {
	ctx := context.Background()
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	m := &concurrentDisplayModel{barrier: make(chan struct{})}
	m.arrived.Add(2)

	svc, err := NewADKService(ctx, "test-project", "global", repo,
		internalmem.NewUserStateStore(nil),
		internalmem.NewFirestoreSessionService(nil),
		nil,
		m,
	)
	if err != nil {
		t.Fatalf("NewADKService failed: %v", err)
	}

	type queryOut struct {
		res *SmartQueryResult
		err error
	}
	outA := make(chan queryOut, 1)
	outB := make(chan queryOut, 1)

	go func() {
		res, err := svc.RunQuery(ctx, "same-user", "find-A")
		outA <- queryOut{res, err}
	}()
	go func() {
		res, err := svc.RunQuery(ctx, "same-user", "find-B")
		outB <- queryOut{res, err}
	}()

	// Wait until both concurrent calls have executed display_namecard
	waitDone := make(chan struct{})
	go func() {
		m.arrived.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
		close(m.barrier)
	case <-time.After(3 * time.Second):
		close(m.barrier)
		t.Fatal("timed out waiting for both concurrent RunQuery calls to reach barrier")
	}

	a := <-outA
	b := <-outB
	if a.err != nil {
		t.Fatalf("RunQuery A failed: %v", a.err)
	}
	if b.err != nil {
		t.Fatalf("RunQuery B failed: %v", b.err)
	}
	if len(a.res.FoundCardIDs) != 1 || a.res.FoundCardIDs[0] != "card-A" {
		t.Errorf("RunQuery A FoundCardIDs = %v, want [card-A]", a.res.FoundCardIDs)
	}
	if len(b.res.FoundCardIDs) != 1 || b.res.FoundCardIDs[0] != "card-B" {
		t.Errorf("RunQuery B FoundCardIDs = %v, want [card-B]", b.res.FoundCardIDs)
	}
}

type syncBeforeCreateSessionService struct {
	session.Service
	expected    int
	arrived     sync.WaitGroup
	barrier     chan struct{}
	mu          sync.Mutex
	createCalls int
	createErrs  int
}

func newSyncBeforeCreateSessionService(inner session.Service, expected int) *syncBeforeCreateSessionService {
	s := &syncBeforeCreateSessionService{
		Service:  inner,
		expected: expected,
		barrier:  make(chan struct{}),
	}
	s.arrived.Add(expected)
	return s
}

func (s *syncBeforeCreateSessionService) Create(ctx context.Context, req *session.CreateRequest) (*session.CreateResponse, error) {
	s.mu.Lock()
	s.createCalls++
	callNum := s.createCalls
	s.mu.Unlock()

	if callNum <= s.expected {
		s.arrived.Done()
		select {
		case <-s.barrier:
		case <-time.After(3 * time.Second):
		}
	}

	resp, err := s.Service.Create(ctx, req)
	if err != nil {
		s.mu.Lock()
		s.createErrs++
		s.mu.Unlock()
	}
	return resp, err
}

type staticTextModel struct {
	text string
}

func (m *staticTextModel) Name() string {
	return "mock-static-text"
}

func (m *staticTextModel) GenerateContent(_ context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{
			Content: genai.NewContentFromText(m.text, genai.RoleModel),
		}, nil)
	}
}

func TestADKService_ConcurrentSameUserNewSessionRace(t *testing.T) {
	ctx := context.Background()
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	wrappedSess := newSyncBeforeCreateSessionService(internalmem.NewFirestoreSessionService(nil), 2)

	svc, err := NewADKService(ctx, "test-project", "global", repo,
		internalmem.NewUserStateStore(nil),
		wrappedSess,
		nil,
		&staticTextModel{text: "ok"},
	)
	if err != nil {
		t.Fatalf("NewADKService failed: %v", err)
	}

	type queryOut struct {
		res *SmartQueryResult
		err error
	}
	outA := make(chan queryOut, 1)
	outB := make(chan queryOut, 1)

	go func() {
		res, err := svc.RunQuery(ctx, "race-user", "hello-A")
		outA <- queryOut{res, err}
	}()
	go func() {
		res, err := svc.RunQuery(ctx, "race-user", "hello-B")
		outB <- queryOut{res, err}
	}()

	waitDone := make(chan struct{})
	go func() {
		wrappedSess.arrived.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
		close(wrappedSess.barrier)
	case <-time.After(3 * time.Second):
		close(wrappedSess.barrier)
		t.Fatal("timed out waiting for both concurrent RunQuery calls to reach Create barrier")
	}

	a := <-outA
	b := <-outB
	if a.err != nil {
		t.Fatalf("RunQuery A failed: %v", a.err)
	}
	if b.err != nil {
		t.Fatalf("RunQuery B failed: %v", b.err)
	}

	wrappedSess.mu.Lock()
	calls, errs := wrappedSess.createCalls, wrappedSess.createErrs
	wrappedSess.mu.Unlock()
	if calls != 2 {
		t.Errorf("expected 2 concurrent Create calls to exercise race, got %d", calls)
	}
	if errs != 1 {
		t.Errorf("expected exactly 1 underlying Create already-exists error, got %d", errs)
	}
}
