package agent

import (
	"context"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	adkagent "google.golang.org/adk/agent"
	"google.golang.org/adk/agent/llmagent"
	"google.golang.org/adk/memory"
	"google.golang.org/adk/model"
	"google.golang.org/adk/model/gemini"
	"google.golang.org/adk/runner"
	"google.golang.org/adk/session"
	"google.golang.org/adk/tool"
	"google.golang.org/adk/tool/functiontool"
	"google.golang.org/genai"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/models"
	"github.com/kkdai/linebot-namecard-go/internal/redact"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

const (
	AppName            = "namecard_bot_app"
	DefaultSearchLimit = 10
	MaxSearchLimit     = 50
	MaxGetAllLimit     = 50
)

// EmptyArgs represents an empty input struct for parameterless function tools.
type EmptyArgs struct{}

// SearchNamecardsArgs represents arguments for search_namecards.
type SearchNamecardsArgs struct {
	Query string `json:"query" jsonschema:"搜尋關鍵字（可為姓名、公司、職稱、Email、電話或備註）"`
	Limit int    `json:"limit,omitempty" jsonschema:"最多回傳筆數，預設 10，上限 50"`
}

// SearchNamecardsResult wraps the filtered candidates and total match count returned by search_namecards.
type SearchNamecardsResult struct {
	Cards []models.Namecard `json:"cards"`
	Total int               `json:"total"`
}

// GetAllNamecardsResult wraps the list of namecards returned by get_all_namecards.
type GetAllNamecardsResult struct {
	Cards     []models.Namecard `json:"cards"`
	Total     int               `json:"total"`
	Truncated bool              `json:"truncated,omitempty"`
}

// CardIDArgs represents arguments requiring a card_id.
type CardIDArgs struct {
	CardID string `json:"card_id" jsonschema:"名片的唯一識別碼 card_id"`
}

// GetNamecardByIDResult wraps a single namecard returned by get_namecard_by_id.
type GetNamecardByIDResult struct {
	Card *models.Namecard `json:"card,omitempty"`
}

// DisplayNamecardResult wraps the status message returned by display_namecard.
type DisplayNamecardResult struct {
	Message string `json:"message"`
}

// UpdateMemoArgs represents arguments for update_namecard_memo.
type UpdateMemoArgs struct {
	CardID string `json:"card_id" jsonschema:"名片的唯一識別碼 card_id"`
	Memo   string `json:"memo" jsonschema:"要更新的備忘錄／記事內容"`
}

// UpdateFieldArgs represents arguments for update_namecard_field.
type UpdateFieldArgs struct {
	CardID string `json:"card_id" jsonschema:"名片的唯一識別碼 card_id"`
	Field  string `json:"field" jsonschema:"要修改的指定欄位（可選欄位有：name、title、company、address、phone、email）"`
	Value  string `json:"value" jsonschema:"新的欄位內容"`
}

// UpdateResult wraps the boolean status returned by update tools.
type UpdateResult struct {
	Success bool `json:"success"`
}

// SmartQueryResult holds the output of an ADK smart query turn.
type SmartQueryResult struct {
	ReplyText    string
	FoundCardIDs []string
}

// SmartQueryEngine defines the interface for running natural language namecard queries.
type SmartQueryEngine interface {
	RunQuery(ctx context.Context, userID, msg string) (*SmartQueryResult, error)
}

type foundCardsCollectorKey struct{}

type foundCardsCollector struct {
	mu  sync.Mutex
	ids []string
}

func (c *foundCardsCollector) add(cardID string) {
	if c == nil || cardID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.Contains(c.ids, cardID) {
		c.ids = append(c.ids, cardID)
	}
}

func (c *foundCardsCollector) snapshot() []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.ids)
}

type activeSessionState struct {
	sessionID  string
	lastActive time.Time
}

// ADKService manages the shared ADK Runner, shared Firestore SessionService, shared Firestore MemoryService,
// and the 6 namecard FunctionTools.
type ADKService struct {
	repo           storage.CardRepository
	stateStore     internalmem.StateStore
	sessionService session.Service
	memoryService  memory.Service
	llmModel       model.LLM
	runner         *runner.Runner

	sessionMu          sync.Mutex
	activeSessions     map[string]activeSessionState
	inflightSessions   map[string]int
	pendingDeletes     map[string]bool
	sessionSeq         uint64
	SessionIdleTimeout time.Duration
	SessionMaxEvents   int
	NowFunc            func() time.Time
}

// NewADKService initializes the shared ADK Agent and Runner backed by the shared Firestore SessionService and MemoryService.
// If llmModel is nil, it initializes a Vertex AI Gemini model (`gemini-3-flash-preview`).
func NewADKService(
	ctx context.Context,
	projectID, location string,
	repo storage.CardRepository,
	stateStore internalmem.StateStore,
	sessionSvc session.Service,
	memorySvc memory.Service,
	customLLM model.LLM,
) (*ADKService, error) {
	if sessionSvc == nil {
		sessionSvc = session.InMemoryService()
	}
	if memorySvc == nil {
		memorySvc = memory.InMemoryService()
	}

	llm := customLLM
	if llm == nil {
		if location == "" {
			location = "global"
		}
		var err error
		llm, err = gemini.NewModel(ctx, config.GeminiModelName, &genai.ClientConfig{
			Project:  projectID,
			Location: location,
			Backend:  genai.BackendVertexAI,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create ADK Gemini model: %w", err)
		}
	}

	svc := &ADKService{
		repo:               repo,
		stateStore:         stateStore,
		sessionService:     sessionSvc,
		memoryService:      memorySvc,
		llmModel:           llm,
		activeSessions:     make(map[string]activeSessionState),
		inflightSessions:   make(map[string]int),
		pendingDeletes:     make(map[string]bool),
		SessionIdleTimeout: time.Duration(config.ADKSessionIdleTimeoutSeconds) * time.Second,
		SessionMaxEvents:   config.ADKSessionMaxEvents,
	}

	tools, err := svc.buildSharedTools()
	if err != nil {
		return nil, err
	}

	ag, err := llmagent.New(llmagent.Config{
		Name:        "namecard_agent",
		Description: "LINE 名片管理與智慧查詢助理",
		Model:       llm,
		Instruction: config.AgentSystemInstruction,
		Tools:       tools,
		GenerateContentConfig: &genai.GenerateContentConfig{
			Labels: map[string]string{"client_id": "namecard"},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create ADK llmagent: %w", err)
	}

	r, err := runner.New(runner.Config{
		AppName:           AppName,
		Agent:             ag,
		SessionService:    sessionSvc,
		MemoryService:     memorySvc,
		AutoCreateSession: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create ADK runner: %w", err)
	}
	svc.runner = r
	return svc, nil
}

func (s *ADKService) now() time.Time {
	if s.NowFunc != nil {
		return s.NowFunc()
	}
	return time.Now()
}

func (s *ADKService) resolveSessionID(ctx context.Context, userID string) (string, func()) {
	now := s.now()
	idleTimeout := s.SessionIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = time.Duration(config.ADKSessionIdleTimeoutSeconds) * time.Second
	}
	maxEvents := s.SessionMaxEvents
	if maxEvents <= 0 {
		maxEvents = config.ADKSessionMaxEvents
	}

	s.sessionMu.Lock()
	state, exists := s.activeSessions[userID]
	s.sessionMu.Unlock()

	needRotate := !exists || state.sessionID == "" || now.Sub(state.lastActive) >= idleTimeout
	if !needRotate && s.sessionService != nil {
		if resp, err := s.sessionService.Get(ctx, &session.GetRequest{
			AppName:   AppName,
			UserID:    userID,
			SessionID: state.sessionID,
		}); err == nil && resp != nil && resp.Session != nil {
			if resp.Session.Events() != nil && resp.Session.Events().Len() >= maxEvents {
				needRotate = true
			}
		}
	}

	var oldSessionID string
	var resolvedID string
	var deleteNow string

	s.sessionMu.Lock()
	if s.activeSessions == nil {
		s.activeSessions = make(map[string]activeSessionState)
	}
	if s.inflightSessions == nil {
		s.inflightSessions = make(map[string]int)
	}
	if s.pendingDeletes == nil {
		s.pendingDeletes = make(map[string]bool)
	}

	current := s.activeSessions[userID]
	lastActive := now
	if current.lastActive.After(lastActive) {
		lastActive = current.lastActive
	}

	switch {
	case current.sessionID == "" || now.Sub(current.lastActive) >= idleTimeout:
		// No active session or idle timeout exceeded: rotate under the lock.
		oldSessionID = current.sessionID
		s.sessionSeq++
		newID := fmt.Sprintf("%s:%d-%d", userID, now.Unix(), s.sessionSeq)
		s.activeSessions[userID] = activeSessionState{
			sessionID:  newID,
			lastActive: now,
		}
		resolvedID = newID
	case current.sessionID != state.sessionID:
		// Another request rotated while we were unlocked: adopt the newly active
		// session instead of writing back our stale snapshot.
		s.activeSessions[userID] = activeSessionState{
			sessionID:  current.sessionID,
			lastActive: lastActive,
		}
		resolvedID = current.sessionID
	case needRotate:
		// Active session is unchanged and reached the event cap: rotate now.
		oldSessionID = current.sessionID
		s.sessionSeq++
		newID := fmt.Sprintf("%s:%d-%d", userID, now.Unix(), s.sessionSeq)
		s.activeSessions[userID] = activeSessionState{
			sessionID:  newID,
			lastActive: now,
		}
		resolvedID = newID
	default:
		// Active session is unchanged and still within idle/event limits: keep it.
		s.activeSessions[userID] = activeSessionState{
			sessionID:  current.sessionID,
			lastActive: lastActive,
		}
		resolvedID = current.sessionID
	}

	s.inflightSessions[resolvedID]++
	if oldSessionID != "" {
		if s.inflightSessions[oldSessionID] > 0 {
			s.pendingDeletes[oldSessionID] = true
		} else {
			delete(s.pendingDeletes, oldSessionID)
			deleteNow = oldSessionID
		}
	}
	s.sessionMu.Unlock()

	if deleteNow != "" {
		s.deleteRotatedSession(ctx, "resolveSessionID", userID, deleteNow)
	}

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			s.releaseSession(ctx, userID, resolvedID)
		})
	}
	return resolvedID, release
}

func (s *ADKService) releaseSession(ctx context.Context, userID, sessionID string) {
	if sessionID == "" {
		return
	}
	var shouldDelete bool

	s.sessionMu.Lock()
	if n := s.inflightSessions[sessionID] - 1; n > 0 {
		s.inflightSessions[sessionID] = n
	} else {
		delete(s.inflightSessions, sessionID)
		if s.pendingDeletes[sessionID] && s.activeSessions[userID].sessionID != sessionID {
			delete(s.pendingDeletes, sessionID)
			shouldDelete = true
		}
	}
	s.sessionMu.Unlock()

	if shouldDelete {
		s.deleteRotatedSession(ctx, "releaseSession", userID, sessionID)
	}
}

func (s *ADKService) deleteRotatedSession(ctx context.Context, caller, userID, sessionID string) {
	if sessionID == "" || s.sessionService == nil {
		return
	}
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(config.ADKSessionDeleteTimeoutSeconds)*time.Second)
	defer cancel()
	if err := s.sessionService.Delete(delCtx, &session.DeleteRequest{
		AppName:   AppName,
		UserID:    userID,
		SessionID: sessionID,
	}); err != nil {
		log.Printf("agent.%s: delete rotated session failed (userID=%s sessionID=%s): %v", caller, redact.UserID(userID), redact.SessionID(sessionID), err)
	}
}

func (s *ADKService) buildSharedTools() ([]tool.Tool, error) {
	tSearch, err := functiontool.New(
		functiontool.Config{
			Name:        "search_namecards",
			Description: "以關鍵字在伺服器端搜尋使用者的名片（比對姓名、公司、職稱、Email、電話、備註），回傳最多 limit（預設 10）筆候選名片與符合總筆數。一般查詢請優先使用此工具。",
		},
		func(tctx adkagent.ToolContext, args SearchNamecardsArgs) (SearchNamecardsResult, error) {
			cards, total := SearchNamecards(tctx, s.repo, tctx.UserID(), args.Query, args.Limit)
			return SearchNamecardsResult{
				Cards: cards,
				Total: total,
			}, nil
		},
	)
	if err != nil {
		return nil, err
	}

	tGetAll, err := functiontool.New(
		functiontool.Config{
			Name:        "get_all_namecards",
			Description: "取得當前使用者在資料庫中的名片資料列表（最多回傳 50 筆與總筆數）。僅在使用者明確要求查看全部名片、列出清單或統計時使用；一般查詢請改用 search_namecards。",
		},
		func(tctx adkagent.ToolContext, _ EmptyArgs) (GetAllNamecardsResult, error) {
			uid := tctx.UserID()
			cardsMap := s.repo.GetAllCards(tctx, uid)
			list := make([]models.Namecard, 0, len(cardsMap))
			for cid, card := range cardsMap {
				c := card
				c.CardID = cid
				list = append(list, c)
			}
			sortCardsNewestFirst(list)
			total := len(list)
			truncated := false
			if len(list) > MaxGetAllLimit {
				list = list[:MaxGetAllLimit]
				truncated = true
			}
			return GetAllNamecardsResult{
				Cards:     list,
				Total:     total,
				Truncated: truncated,
			}, nil
		},
	)
	if err != nil {
		return nil, err
	}

	tGetByID, err := functiontool.New(
		functiontool.Config{
			Name:        "get_namecard_by_id",
			Description: "透過特定的 card_id 取得單張名片的詳細欄位與資料。",
		},
		func(tctx adkagent.ToolContext, args CardIDArgs) (GetNamecardByIDResult, error) {
			card := s.repo.GetCardByID(tctx, tctx.UserID(), args.CardID)
			return GetNamecardByIDResult{Card: card}, nil
		},
	)
	if err != nil {
		return nil, err
	}

	tDisplay, err := functiontool.New(
		functiontool.Config{
			Name:        "display_namecard",
			Description: "顯示特定名片給使用者看。當找到與搜尋相匹配的名片時，務必調用此工具。",
		},
		func(tctx adkagent.ToolContext, args CardIDArgs) (DisplayNamecardResult, error) {
			if args.CardID != "" {
				if collector, ok := tctx.Value(foundCardsCollectorKey{}).(*foundCardsCollector); ok {
					collector.add(args.CardID)
				}
			}
			return DisplayNamecardResult{
				Message: fmt.Sprintf("已將名片 ID 標記為顯示：%s", args.CardID),
			}, nil
		},
	)
	if err != nil {
		return nil, err
	}

	tUpdateMemo, err := functiontool.New(
		functiontool.Config{
			Name:        "update_namecard_memo",
			Description: "更新特定名片的備忘錄／記事資訊。",
		},
		func(tctx adkagent.ToolContext, args UpdateMemoArgs) (UpdateResult, error) {
			if s.repo.GetCardByID(tctx, tctx.UserID(), args.CardID) == nil {
				return UpdateResult{Success: false}, nil
			}
			s.stateStore.Set(tctx, tctx.UserID(), models.UserState{
				Action:     models.ActionPendingUpdate,
				UpdateType: "memo",
				CardID:     args.CardID,
				Memo:       args.Memo,
				ExpiresAt:  s.stateStore.Now() + config.InteractiveStateTimeoutSeconds,
			})
			return UpdateResult{Success: true}, nil
		},
	)
	if err != nil {
		return nil, err
	}

	tUpdateField, err := functiontool.New(
		functiontool.Config{
			Name:        "update_namecard_field",
			Description: "更新特定名片的指定欄位（可選欄位有：name、title、company、address、phone、email）。",
		},
		func(tctx adkagent.ToolContext, args UpdateFieldArgs) (UpdateResult, error) {
			if s.repo.GetCardByID(tctx, tctx.UserID(), args.CardID) == nil {
				return UpdateResult{Success: false}, nil
			}
			switch strings.ToLower(args.Field) {
			case "name", "title", "company", "address", "phone", "email", "memo":
			default:
				return UpdateResult{Success: false}, nil
			}
			s.stateStore.Set(tctx, tctx.UserID(), models.UserState{
				Action:     models.ActionPendingUpdate,
				UpdateType: "field",
				CardID:     args.CardID,
				Field:      args.Field,
				Value:      args.Value,
				ExpiresAt:  s.stateStore.Now() + config.InteractiveStateTimeoutSeconds,
			})
			return UpdateResult{Success: true}, nil
		},
	)
	if err != nil {
		return nil, err
	}

	return []tool.Tool{tSearch, tGetAll, tGetByID, tDisplay, tUpdateMemo, tUpdateField}, nil
}

// isSessionAlreadyExistsError reports whether err indicates that the session was already
// created concurrently by another request.
//
// google.golang.org/adk/session (e.g. session/inmemory.go in adk@v1.9.0) does not export a
// sentinel error for duplicate session IDs and instead returns a formatted string error
// ("session <id> already exists"). Keep this check centralized in one helper so any future
// ADK sentinel error or format change only needs to be updated here.
func isSessionAlreadyExistsError(err error) bool {
	if err == nil {
		return false
	}
	//archtest:allow errstring reason="adk@v1.9.0 inmemory Create 只回傳普通 fmt.Errorf，沒有 sentinel 或型別" expires=2027-06-30 approved-by=kkdai
	return strings.Contains(strings.ToLower(err.Error()), "already exists")
}

// ensureSessionExists guarantees that the resolved session exists before runner.Run is invoked.
// When two concurrent RunQuery calls for the same user resolve to the same newly rotated sessionID
// and both observe Get missing, both call Create; the loser receives "already exists" and treats
// it as success because the winner has just created the session.
func (s *ADKService) ensureSessionExists(ctx context.Context, userID, sessionID string) error {
	if s.sessionService == nil {
		return nil
	}
	if resp, err := s.sessionService.Get(ctx, &session.GetRequest{
		AppName:   AppName,
		UserID:    userID,
		SessionID: sessionID,
	}); err == nil && resp != nil && resp.Session != nil {
		return nil
	}
	_, err := s.sessionService.Create(ctx, &session.CreateRequest{
		AppName:   AppName,
		UserID:    userID,
		SessionID: sessionID,
	})
	if err != nil && !isSessionAlreadyExistsError(err) {
		return err
	}
	return nil
}

// RunQuery executes a conversational turn with the shared ADK Runner and persists the session to Firestore.
func (s *ADKService) RunQuery(ctx context.Context, userID, msg string) (*SmartQueryResult, error) {
	sessionID, release := s.resolveSessionID(ctx, userID)
	defer release()
	if err := s.ensureSessionExists(ctx, userID, sessionID); err != nil {
		return nil, err
	}
	collector := &foundCardsCollector{}
	runCtx := context.WithValue(ctx, foundCardsCollectorKey{}, collector)

	userContent := genai.NewContentFromText(msg, genai.RoleUser)
	var finalText strings.Builder

	for ev, err := range s.runner.Run(runCtx, userID, sessionID, userContent, adkagent.RunConfig{}) {
		if err != nil {
			return nil, err
		}
		if ev != nil && ev.Content != nil {
			for _, part := range ev.Content.Parts {
				if part != nil && part.Text != "" {
					finalText.WriteString(part.Text)
				}
			}
		}
	}

	// Note: AddSessionToMemory is intentionally not called here while no memory retrieval tool
	// is enabled, avoiding unbounded redundant writes to adk_memories.

	reply := strings.TrimSpace(finalText.String())
	if reply == "" {
		reply = "為您完成處理。"
	}

	return &SmartQueryResult{
		ReplyText:    reply,
		FoundCardIDs: collector.snapshot(),
	}, nil
}

// SearchNamecards filters a user's namecards on the server side by normalized substring matching
// across name, company, title, email, phone, and memo. It returns at most limit cards (default 10,
// capped at MaxSearchLimit) along with the total number of matching cards.
func SearchNamecards(ctx context.Context, repo storage.CardRepository, userID, query string, limit int) ([]models.Namecard, int) {
	if limit <= 0 {
		limit = DefaultSearchLimit
	} else if limit > MaxSearchLimit {
		limit = MaxSearchLimit
	}

	qText := models.NormalizeText(query)
	if qText == "" {
		return []models.Namecard{}, 0
	}

	var qPhoneDigits string
	if isPhoneLikeQuery(query) {
		qNum, qExt := models.NormalizePhone(query)
		qPhoneDigits = qNum + qExt
	}

	allCards := repo.GetAllCards(ctx, userID)
	if len(allCards) == 0 {
		return []models.Namecard{}, 0
	}

	matches := make([]models.Namecard, 0)
	for cid, card := range allCards {
		if cardMatchesQuery(card, qText, qPhoneDigits) {
			c := card
			c.CardID = cid
			matches = append(matches, c)
		}
	}

	sortCardsNewestFirst(matches)
	total := len(matches)
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, total
}

func isPhoneLikeQuery(q string) bool {
	hasDigit := false
	for _, r := range q {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r >= '０' && r <= '９':
			hasDigit = true
		case unicode.IsSpace(r) || r == '+' || r == '#' || r == '-' || r == '(' || r == ')' || r == ',' || r == '，' || r == '－' || r == '（' || r == '）' || r == '＋' || r == '＃':
			continue
		default:
			return false
		}
	}
	return hasDigit
}

func cardMatchesQuery(card models.Namecard, qText, qPhoneDigits string) bool {
	fields := []string{
		models.NormalizeText(card.Name),
		models.NormalizeText(card.Company),
		models.NormalizeText(card.Title),
		models.NormalizeEmail(card.Email),
		models.NormalizeText(card.Phone),
		models.NormalizeText(card.Memo),
	}
	for _, f := range fields {
		if f != "" && strings.Contains(f, qText) {
			return true
		}
	}
	if qPhoneDigits != "" {
		pNum, pExt := models.NormalizePhone(card.Phone)
		if fullPhone := pNum + pExt; fullPhone != "" && strings.Contains(fullPhone, qPhoneDigits) {
			return true
		}
	}
	return false
}

func sortCardsNewestFirst(cards []models.Namecard) {
	sort.Slice(cards, func(i, j int) bool {
		if cards[i].CreatedAt != cards[j].CreatedAt {
			return cards[i].CreatedAt > cards[j].CreatedAt
		}
		return cards[i].CardID < cards[j].CardID
	})
}

// FallbackKeywordSearch performs local substring matching over name and company when ADK / Vertex AI is unavailable.
func FallbackKeywordSearch(ctx context.Context, repo storage.CardRepository, userID, query string) []models.Namecard {
	allCards := repo.GetAllCards(ctx, userID)
	if len(allCards) == 0 {
		return nil
	}
	qLower := strings.ToLower(strings.TrimSpace(query))
	var matches []models.Namecard
	for cid, card := range allCards {
		nameLower := strings.ToLower(card.Name)
		compLower := strings.ToLower(card.Company)
		if strings.Contains(nameLower, qLower) || strings.Contains(compLower, qLower) {
			c := card
			c.CardID = cid
			matches = append(matches, c)
		}
	}
	return matches
}
