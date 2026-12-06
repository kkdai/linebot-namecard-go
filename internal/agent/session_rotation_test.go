package agent

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"sync"
	"testing"
	"time"

	"google.golang.org/adk/model"
	"google.golang.org/adk/session"
	"google.golang.org/genai"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

type gatedSessionService struct {
	session.Service
	mu      sync.Mutex
	gateSID string
	hit     chan struct{}
	release chan struct{}
	armed   bool
}

func (g *gatedSessionService) Get(ctx context.Context, req *session.GetRequest) (*session.GetResponse, error) {
	resp, err := g.Service.Get(ctx, req)
	g.mu.Lock()
	block := g.armed && req.SessionID == g.gateSID
	if block {
		g.armed = false
	}
	g.mu.Unlock()
	if block {
		close(g.hit)
		<-g.release
	}
	return resp, err
}

func appendEventsN(t *testing.T, svc session.Service, u, sid string, n int) {
	t.Helper()
	ctx := context.Background()
	r, err := svc.Get(ctx, &session.GetRequest{AppName: AppName, UserID: u, SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		ev := session.NewEventWithContext(ctx, "inv")
		ev.Content = genai.NewContentFromText("x", genai.RoleUser)
		if err := svc.AppendEvent(ctx, r.Session, ev); err != nil {
			t.Fatal(err)
		}
	}
}

func newReplayADKService(t *testing.T) (*ADKService, *gatedSessionService) {
	t.Helper()
	g := &gatedSessionService{
		Service: internalmem.NewFirestoreSessionService(nil),
		hit:     make(chan struct{}),
		release: make(chan struct{}),
	}
	now := time.Unix(1000, 0)
	svc := &ADKService{
		sessionService:     g,
		activeSessions:     map[string]activeSessionState{},
		SessionIdleTimeout: time.Hour,
		SessionMaxEvents:   2,
		NowFunc:            func() time.Time { return now },
	}
	return svc, g
}

// Regression test for issue #21 Finding 1 (NoDeleteInUse):
// When r2 is still using S1 and r3 rotates away from S1, S1 must NOT be deleted
// while r2 is still in-flight; r2's AppendEvent must succeed, and S1 must be
// deleted once r2 releases it.
func TestReplayDeleteInUse(t *testing.T) {
	ctx := context.Background()
	svc, _ := newReplayADKService(t)
	u := "u"
	s1 := u + ":s1"
	if _, err := svc.sessionService.Create(ctx, &session.CreateRequest{AppName: AppName, UserID: u, SessionID: s1}); err != nil {
		t.Fatal(err)
	}
	svc.activeSessions[u] = activeSessionState{sessionID: s1, lastActive: svc.now()}
	appendEventsN(t, svc.sessionService, u, s1, 1)

	got, releaseR2 := svc.resolveSessionID(ctx, u) // r2 acquires S1
	if got != s1 {
		t.Fatalf("r2 should keep S1, got %s", got)
	}
	r2sess, err := svc.sessionService.Get(ctx, &session.GetRequest{AppName: AppName, UserID: u, SessionID: s1})
	if err != nil {
		t.Fatalf("r2 Get(S1) failed: %v", err)
	}
	appendEventsN(t, svc.sessionService, u, s1, 1) // pushes S1 to maxEvents (2)

	got3, releaseR3 := svc.resolveSessionID(ctx, u) // r3 rotates to S2
	defer releaseR3()
	if got3 == s1 {
		t.Fatal("r3 should rotate away from S1")
	}

	// While r2 is still in-flight, S1 must remain alive for AppendEvent.
	ev := session.NewEventWithContext(ctx, "inv")
	ev.Content = genai.NewContentFromText("y", genai.RoleModel)
	if err := svc.sessionService.AppendEvent(ctx, r2sess.Session, ev); err != nil {
		t.Fatalf("r2 AppendEvent after r3 rotated failed (session deleted while in use): %v", err)
	}

	// Once r2 finishes and releases S1, deferred deletion must remove S1.
	releaseR2()
	// Calling releaseR2 a second time must be a safe no-op.
	releaseR2()

	if _, err := svc.sessionService.Get(ctx, &session.GetRequest{AppName: AppName, UserID: u, SessionID: s1}); err == nil {
		t.Fatalf("expected deferred deletion to remove %s after r2 released it", s1)
	}

	releaseR3()
	svc.sessionMu.Lock()
	inflightLen := len(svc.inflightSessions)
	pendingLen := len(svc.pendingDeletes)
	svc.sessionMu.Unlock()
	if inflightLen != 0 || pendingLen != 0 {
		t.Fatalf("expected empty inflight/pending maps at rest, got inflight=%d pending=%d", inflightLen, pendingLen)
	}
}

// Regression test for issue #21 Finding 2 (NoOrphanSession):
// When r2 snapshots S1 before r3 rotates to S2, r2's "keep" path must NOT overwrite
// activeSessions[u] with the stale S1; it must adopt r3's new session S2.
func TestReplayStaleKeepOverwritesRotation(t *testing.T) {
	ctx := context.Background()
	svc, g := newReplayADKService(t)
	u := "u"
	s1 := u + ":s1"
	if _, err := svc.sessionService.Create(ctx, &session.CreateRequest{AppName: AppName, UserID: u, SessionID: s1}); err != nil {
		t.Fatal(err)
	}
	svc.activeSessions[u] = activeSessionState{sessionID: s1, lastActive: svc.now()}
	appendEventsN(t, svc.sessionService, u, s1, 1)

	g.gateSID, g.armed = s1, true
	type resolved struct {
		sid     string
		release func()
	}
	done := make(chan resolved, 1)
	go func() {
		sid, rel := svc.resolveSessionID(ctx, u) // r2 blocks in its event-count Get
		done <- resolved{sid: sid, release: rel}
	}()
	<-g.hit

	appendEventsN(t, svc.sessionService, u, s1, 1) // pushes S1 to maxEvents (2)
	r3, releaseR3 := svc.resolveSessionID(ctx, u)  // rotates to S2
	close(g.release)
	r2 := <-done

	svc.sessionMu.Lock()
	active := svc.activeSessions[u].sessionID
	svc.sessionMu.Unlock()

	if active != r3 {
		t.Fatalf("activeSessions overwritten with stale session: r3=%s, r2=%s, activeSessions=%s", r3, r2.sid, active)
	}
	if r2.sid != r3 {
		t.Fatalf("r2 should adopt newly rotated session %s, got %s", r3, r2.sid)
	}

	r2.release()
	releaseR3()

	// S1 must be deleted (no orphan).
	if _, err := svc.sessionService.Get(ctx, &session.GetRequest{AppName: AppName, UserID: u, SessionID: s1}); err == nil {
		t.Fatalf("expected rotated-out session %s to be deleted", s1)
	}

	svc.sessionMu.Lock()
	inflightLen := len(svc.inflightSessions)
	pendingLen := len(svc.pendingDeletes)
	svc.sessionMu.Unlock()
	if inflightLen != 0 || pendingLen != 0 {
		t.Fatalf("expected empty inflight/pending maps at rest, got inflight=%d pending=%d", inflightLen, pendingLen)
	}
}

type failingModel struct {
	err error
}

func (m *failingModel) Name() string { return "mock-failing-model" }

func (m *failingModel) GenerateContent(_ context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(nil, m.err)
	}
}

type failingCreateSessionService struct {
	session.Service
	err error
}

func (f *failingCreateSessionService) Create(_ context.Context, _ *session.CreateRequest) (*session.CreateResponse, error) {
	return nil, f.err
}

func TestSessionRotation_RefcountReleasedOnRunQueryError(t *testing.T) {
	ctx := context.Background()
	repo := storage.NewStoreRepository(nil, nil, nil, "")

	t.Run("LLM error releases refcount", func(t *testing.T) {
		svc, err := NewADKService(ctx, "test-project", "global", repo,
			internalmem.NewUserStateStore(nil),
			internalmem.NewFirestoreSessionService(nil),
			nil,
			&failingModel{err: errors.New("llm boom")},
		)
		if err != nil {
			t.Fatalf("NewADKService failed: %v", err)
		}
		if _, err := svc.RunQuery(ctx, "err-user", "hi"); err == nil {
			t.Fatal("expected RunQuery to return error")
		}
		svc.sessionMu.Lock()
		inflightLen := len(svc.inflightSessions)
		pendingLen := len(svc.pendingDeletes)
		svc.sessionMu.Unlock()
		if inflightLen != 0 || pendingLen != 0 {
			t.Fatalf("refcount leaked after LLM error: inflight=%d pending=%d", inflightLen, pendingLen)
		}
	})

	t.Run("ensureSessionExists error releases refcount", func(t *testing.T) {
		svc, err := NewADKService(ctx, "test-project", "global", repo,
			internalmem.NewUserStateStore(nil),
			&failingCreateSessionService{
				Service: internalmem.NewFirestoreSessionService(nil),
				err:     errors.New("create boom"),
			},
			nil,
			&staticTextModel{text: "ok"},
		)
		if err != nil {
			t.Fatalf("NewADKService failed: %v", err)
		}
		if _, err := svc.RunQuery(ctx, "err-user-2", "hi"); err == nil {
			t.Fatal("expected RunQuery to return error")
		}
		svc.sessionMu.Lock()
		inflightLen := len(svc.inflightSessions)
		pendingLen := len(svc.pendingDeletes)
		svc.sessionMu.Unlock()
		if inflightLen != 0 || pendingLen != 0 {
			t.Fatalf("refcount leaked after ensureSessionExists error: inflight=%d pending=%d", inflightLen, pendingLen)
		}
	})
}

func TestSessionRotation_ConcurrentRunQueryNearCap(t *testing.T) {
	ctx := context.Background()
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	docStore := newFakeSessionDocStore()
	sessionSvc := internalmem.NewFirestoreSessionService(docStore)

	svc, err := NewADKService(ctx, "test-project", "global", repo,
		internalmem.NewUserStateStore(nil),
		sessionSvc,
		nil,
		&staticTextModel{text: "ok"},
	)
	if err != nil {
		t.Fatalf("NewADKService failed: %v", err)
	}
	svc.SessionIdleTimeout = time.Hour
	svc.SessionMaxEvents = 2 // 1 turn = 2 events, so concurrent turns constantly trigger rotation

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if _, err := svc.RunQuery(ctx, "stress-user", fmt.Sprintf("msg-%d", idx)); err != nil {
				errs <- fmt.Errorf("worker %d: %w", idx, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("concurrent RunQuery failed: %v", err)
	}

	svc.sessionMu.Lock()
	activeID := svc.activeSessions["stress-user"].sessionID
	inflightLen := len(svc.inflightSessions)
	pendingLen := len(svc.pendingDeletes)
	svc.sessionMu.Unlock()

	if inflightLen != 0 || pendingLen != 0 {
		t.Fatalf("expected empty inflight/pending at rest, got inflight=%d pending=%d", inflightLen, pendingLen)
	}
	docs, _ := docStore.ListDocs(ctx, config.FirestoreADKSessionCollection)
	if len(docs) != 1 {
		t.Fatalf("expected exactly 1 active session doc at rest (active=%s), got %d: %v", activeID, len(docs), docs)
	}
}

type ctxCheckingDeleteSessionService struct {
	session.Service
	mu                sync.Mutex
	deleteCalls       int
	deleteHadDeadline bool
}

func (c *ctxCheckingDeleteSessionService) Delete(ctx context.Context, req *session.DeleteRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, hasDeadline := ctx.Deadline()
	c.mu.Lock()
	c.deleteCalls++
	c.deleteHadDeadline = hasDeadline
	c.mu.Unlock()
	return c.Service.Delete(ctx, req)
}

type blockingUntilCancelModel struct {
	mu          sync.Mutex
	blockFirst  bool
	entered     chan struct{}
	enteredOnce sync.Once
}

func (m *blockingUntilCancelModel) Name() string { return "mock-blocking-cancel-model" }

func (m *blockingUntilCancelModel) GenerateContent(ctx context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		m.mu.Lock()
		shouldBlock := m.blockFirst
		if shouldBlock {
			m.blockFirst = false
		}
		m.mu.Unlock()

		if shouldBlock {
			m.enteredOnce.Do(func() { close(m.entered) })
			<-ctx.Done()
			yield(nil, ctx.Err())
			return
		}
		yield(&model.LLMResponse{
			Content: genai.NewContentFromText("ok", genai.RoleModel),
		}, nil)
	}
}

// Regression test for #21 review: when an in-flight RunQuery fails due to ctx cancellation,
// its deferred release must still delete a rotated-out session using a detached, bounded context.
func TestSessionRotation_DeferredDeleteSucceedsWhenCtxCancelled(t *testing.T) {
	ctx := context.Background()
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	docStore := newFakeSessionDocStore()
	sessSvc := &ctxCheckingDeleteSessionService{
		Service: internalmem.NewFirestoreSessionService(docStore),
	}
	mdl := &blockingUntilCancelModel{
		blockFirst: true,
		entered:    make(chan struct{}),
	}

	svc, err := NewADKService(ctx, "test-project", "global", repo,
		internalmem.NewUserStateStore(nil),
		sessSvc,
		nil,
		mdl,
	)
	if err != nil {
		t.Fatalf("NewADKService failed: %v", err)
	}
	svc.SessionIdleTimeout = time.Hour
	svc.SessionMaxEvents = 2

	const u = "cancel-user"
	// Seed S1 with 1 event so r1 keeps S1 without rotating yet.
	s1 := u + ":s1"
	if _, err := sessSvc.Create(ctx, &session.CreateRequest{AppName: AppName, UserID: u, SessionID: s1}); err != nil {
		t.Fatal(err)
	}
	appendEventsN(t, sessSvc, u, s1, 1)
	svc.sessionMu.Lock()
	svc.activeSessions[u] = activeSessionState{sessionID: s1, lastActive: svc.now()}
	svc.sessionMu.Unlock()

	ctx1, cancel1 := context.WithCancel(ctx)
	defer cancel1()
	r1Err := make(chan error, 1)
	go func() {
		_, err := svc.RunQuery(ctx1, u, "req-1")
		r1Err <- err
	}()

	// Wait until r1 has acquired S1 and entered GenerateContent (now S1 has >= 2 events).
	select {
	case <-mdl.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for r1 to enter model")
	}

	// r2 sees S1 at/above SessionMaxEvents, rotates to S2, and defers deletion of S1.
	if _, err := svc.RunQuery(ctx, u, "req-2"); err != nil {
		t.Fatalf("r2 RunQuery failed: %v", err)
	}

	// Cancel r1's ctx; r1 fails and its defer release must still delete S1.
	cancel1()
	if err := <-r1Err; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected r1 to fail with context.Canceled, got %v", err)
	}

	if _, err := sessSvc.Get(ctx, &session.GetRequest{AppName: AppName, UserID: u, SessionID: s1}); err == nil {
		t.Fatalf("expected deferred deletion to remove %s even though r1 ctx was cancelled", s1)
	}

	sessSvc.mu.Lock()
	delCalls, hadDeadline := sessSvc.deleteCalls, sessSvc.deleteHadDeadline
	sessSvc.mu.Unlock()
	if delCalls != 1 {
		t.Fatalf("expected 1 Delete call, got %d", delCalls)
	}
	if !hadDeadline {
		t.Fatal("expected Delete context to carry a timeout deadline")
	}

	svc.sessionMu.Lock()
	inflightLen := len(svc.inflightSessions)
	pendingLen := len(svc.pendingDeletes)
	svc.sessionMu.Unlock()
	if inflightLen != 0 || pendingLen != 0 {
		t.Fatalf("expected empty inflight/pending maps at rest, got inflight=%d pending=%d", inflightLen, pendingLen)
	}
	docs, _ := docStore.ListDocs(ctx, config.FirestoreADKSessionCollection)
	if len(docs) != 1 {
		t.Fatalf("expected only 1 active session doc at rest, got %d: %v", len(docs), docs)
	}
}
