package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kkdai/linebot-namecard-go/internal/bot"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

type stubLineMessenger struct {
	mu           sync.Mutex
	imgBytes     []byte
	replyCount   int
	lastMsgs     []bot.ReplyMessage
	loadingCalls int
}

func (s *stubLineMessenger) ReplyMessages(_ context.Context, _ string, msgs []bot.ReplyMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replyCount++
	s.lastMsgs = msgs
	return nil
}

func (s *stubLineMessenger) GetMessageContent(_ context.Context, _ string) ([]byte, error) {
	return s.imgBytes, nil
}

func (s *stubLineMessenger) ShowLoadingAnimation(_ context.Context, _ string, _ int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadingCalls++
	return nil
}

type stubVisionClient struct {
	mu          sync.Mutex
	singleCall  int
	mergeCall   int
	mergeJSON   string
	singleHook  func(ctx context.Context)
}

func (v *stubVisionClient) GenerateJSONFromImage(ctx context.Context, _ []byte, _ string) (string, error) {
	if v.singleHook != nil {
		v.singleHook(ctx)
	}
	v.mu.Lock()
	v.singleCall++
	v.mu.Unlock()
	return `{"name":"單張","title":"工程師","company":"測試","address":"台北","phone":"N/A","email":"single@example.com"}`, nil
}

func (v *stubVisionClient) GenerateJSONFromTwoImages(_ context.Context, _, _ []byte, _ string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.mergeCall++
	return v.mergeJSON, nil
}

func (v *stubVisionClient) EnrichJSONWithBackside(_ context.Context, _ string, _ []byte, _ string) (string, error) {
	return `{"name":"補背面","title":"工程師","company":"測試","address":"台北","phone":"N/A","email":"enrich@example.com"}`, nil
}

func signWebhookBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func makeTestJPEG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.White)
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, nil)
	return buf.Bytes()
}

func TestServerMux_WebhookRoutes(t *testing.T) {
	const secret = "test-channel-secret"

	line := &stubLineMessenger{imgBytes: makeTestJPEG()}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	vision := &stubVisionClient{
		mergeJSON: `[{"name":"王大明 David Wang","title":"工程師","company":"測試公司","address":"台北市","phone":"#886-02-1234-5678","email":"david@example.com"}]`,
	}
	handler := bot.NewBotHandler(line, repo, stateStore, vision, nil)
	handler.ImageSetPairTimeout = 2 * time.Second
	mux := newServerMux(secret, handler)

	// 1. GET / health check
	t.Run("GET health check", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ok"`) {
			t.Fatalf("expected 200 status ok, got %d %q", rec.Code, rec.Body.String())
		}
	})

	// 2. Method not allowed
	t.Run("PUT method not allowed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("expected 405, got %d", rec.Code)
		}
	})

	// 3. Invalid signature
	t.Run("POST invalid signature", func(t *testing.T) {
		body := []byte(`{"events":[]}`)
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		req.Header.Set("X-Line-Signature", "invalid-signature")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Invalid signature") {
			t.Fatalf("expected 400 Invalid signature, got %d %q", rec.Code, rec.Body.String())
		}
	})

	// 4. Valid signature with empty events
	t.Run("POST valid signature empty events", func(t *testing.T) {
		body := []byte(`{"events":[]}`)
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		req.Header.Set("X-Line-Signature", signWebhookBody(secret, body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "OK" {
			t.Fatalf("expected 200 OK, got %d %q", rec.Code, rec.Body.String())
		}
	})

	// 5. Valid signature with postback + 2-image imageSet in same callback
	t.Run("POST valid signature dispatches events and pairs imageSet concurrently", func(t *testing.T) {
		body := []byte(`{
			"events": [
				{
					"type": "postback",
					"replyToken": "tok-list",
					"source": {"type": "user", "userId": "user-1"},
					"postback": {"data": "action=show_list"}
				},
				{
					"type": "message",
					"replyToken": "tok-img-1",
					"source": {"type": "user", "userId": "user-1"},
					"message": {"type": "image", "id": "m1", "imageSet": {"id": "s1", "index": 1, "total": 2}}
				},
				{
					"type": "message",
					"replyToken": "tok-img-2",
					"source": {"type": "user", "userId": "user-1"},
					"message": {"type": "image", "id": "m2", "imageSet": {"id": "s1", "index": 2, "total": 2}}
				}
			]
		}`)
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		req.Header.Set("X-Line-Signature", signWebhookBody(secret, body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "OK" {
			t.Fatalf("expected 200 OK, got %d %q", rec.Code, rec.Body.String())
		}
		if vision.mergeCall != 1 {
			t.Fatalf("expected 1 merged two-image Vision call, got %d", vision.mergeCall)
		}
		if len(repo.GetAllCards(context.Background(), "user-1")) != 1 {
			t.Fatalf("expected 1 saved card from imageSet, got %d", len(repo.GetAllCards(context.Background(), "user-1")))
		}
		if line.replyCount != 2 {
			t.Fatalf("expected 2 replies (1 postback + 1 paired imageSet), got %d", line.replyCount)
		}
	})
}

func TestWebhookServer_SyncAndAsyncModes(t *testing.T) {
	const secret = "test-channel-secret"

	t.Run("sync mode (WEBHOOK_ASYNC=false) blocks until event completes", func(t *testing.T) {
		line := &stubLineMessenger{imgBytes: makeTestJPEG()}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		stateStore := internalmem.NewUserStateStore(nil)
		vision := &stubVisionClient{
			singleHook: func(_ context.Context) {
				time.Sleep(30 * time.Millisecond)
			},
		}
		handler := bot.NewBotHandler(line, repo, stateStore, vision, nil)
		ws := newWebhookServer(secret, handler, webhookOptions{Async: false})

		body := []byte(`{
			"events": [{
				"type": "message",
				"replyToken": "tok-sync",
				"source": {"type": "user", "userId": "user-sync"},
				"message": {"type": "image", "id": "m-sync"}
			}]
		}`)
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		req.Header.Set("X-Line-Signature", signWebhookBody(secret, body))
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		if len(repo.GetAllCards(context.Background(), "user-sync")) != 1 {
			t.Fatalf("expected card already saved when sync handler returns")
		}
		if line.loadingCalls != 1 {
			t.Fatalf("expected 1 loading animation call, got %d", line.loadingCalls)
		}
	})

	t.Run("async mode (WEBHOOK_ASYNC=true) returns 200 immediately and completes in background with detached context", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var bgCtxErr error

		line := &stubLineMessenger{imgBytes: makeTestJPEG()}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		stateStore := internalmem.NewUserStateStore(nil)
		vision := &stubVisionClient{
			singleHook: func(ctx context.Context) {
				close(started)
				<-release
				bgCtxErr = ctx.Err()
			},
		}
		handler := bot.NewBotHandler(line, repo, stateStore, vision, nil)
		ws := newWebhookServer(secret, handler, webhookOptions{
			Async:        true,
			AsyncTimeout: 5 * time.Second,
		})

		reqCtx, reqCancel := context.WithCancel(context.Background())
		body := []byte(`{
			"events": [{
				"type": "message",
				"replyToken": "tok-async",
				"source": {"type": "user", "userId": "user-async"},
				"message": {"type": "image", "id": "m-async"}
			}]
		}`)
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)).WithContext(reqCtx)
		req.Header.Set("X-Line-Signature", signWebhookBody(secret, body))
		rec := httptest.NewRecorder()

		ws.Handler().ServeHTTP(rec, req)
		// Immediately cancel the HTTP request context as net/http does after writing the response.
		reqCancel()

		if rec.Code != http.StatusOK || rec.Body.String() != "OK" {
			t.Fatalf("expected 200 OK immediately, got %d %q", rec.Code, rec.Body.String())
		}

		// Wait for background worker to start, then release it.
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("background worker did not start")
		}
		close(release)

		waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer waitCancel()
		if err := ws.WaitBackground(waitCtx); err != nil {
			t.Fatalf("WaitBackground failed: %v", err)
		}
		if bgCtxErr != nil {
			t.Fatalf("expected background context to stay active after request cancel, got %v", bgCtxErr)
		}
		if len(repo.GetAllCards(context.Background(), "user-async")) != 1 {
			t.Fatalf("expected 1 saved card after async completion")
		}
		line.mu.Lock()
		gotReplies := line.replyCount
		gotLoading := line.loadingCalls
		line.mu.Unlock()
		if gotReplies != 1 || gotLoading != 1 {
			t.Fatalf("expected 1 reply and 1 loading call, got replies=%d loading=%d", gotReplies, gotLoading)
		}
	})

	t.Run("async mode pairs imageSet in same callback and separate callbacks", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			separate bool
		}{
			{name: "same callback", separate: false},
			{name: "separate callbacks", separate: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				line := &stubLineMessenger{imgBytes: makeTestJPEG()}
				repo := storage.NewStoreRepository(nil, nil, nil, "")
				stateStore := internalmem.NewUserStateStore(nil)
				vision := &stubVisionClient{
					mergeJSON: `[{"name":"王大明 David Wang","title":"工程師","company":"測試公司","address":"台北市","phone":"#886-02-1234-5678","email":"david@example.com"}]`,
				}
				handler := bot.NewBotHandler(line, repo, stateStore, vision, nil)
				handler.ImageSetPairTimeout = 2 * time.Second
				ws := newWebhookServer(secret, handler, webhookOptions{
					Async:        true,
					AsyncTimeout: 5 * time.Second,
				})

				send := func(body []byte) {
					req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
					req.Header.Set("X-Line-Signature", signWebhookBody(secret, body))
					rec := httptest.NewRecorder()
					ws.Handler().ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						t.Fatalf("expected 200, got %d", rec.Code)
					}
				}

				if !tc.separate {
					send([]byte(`{
						"events": [
							{
								"type": "message",
								"replyToken": "tok-1",
								"source": {"type": "user", "userId": "user-set"},
								"message": {"type": "image", "id": "m1", "imageSet": {"id": "set-1", "index": 1, "total": 2}}
							},
							{
								"type": "message",
								"replyToken": "tok-2",
								"source": {"type": "user", "userId": "user-set"},
								"message": {"type": "image", "id": "m2", "imageSet": {"id": "set-1", "index": 2, "total": 2}}
							}
						]
					}`))
				} else {
					send([]byte(`{
						"events": [{
							"type": "message",
							"replyToken": "tok-1",
							"source": {"type": "user", "userId": "user-set"},
							"message": {"type": "image", "id": "m1", "imageSet": {"id": "set-2", "index": 1, "total": 2}}
						}]
					}`))
					send([]byte(`{
						"events": [{
							"type": "message",
							"replyToken": "tok-2",
							"source": {"type": "user", "userId": "user-set"},
							"message": {"type": "image", "id": "m2", "imageSet": {"id": "set-2", "index": 2, "total": 2}}
						}]
					}`))
				}

				waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer waitCancel()
				if err := ws.WaitBackground(waitCtx); err != nil {
					t.Fatalf("WaitBackground failed: %v", err)
				}

				vision.mu.Lock()
				mergeCalls := vision.mergeCall
				vision.mu.Unlock()
				if mergeCalls != 1 {
					t.Fatalf("expected 1 merged two-image Vision call, got %d", mergeCalls)
				}
				if len(repo.GetAllCards(context.Background(), "user-set")) != 1 {
					t.Fatalf("expected 1 saved card, got %d", len(repo.GetAllCards(context.Background(), "user-set")))
				}
			})
		}
	})
}

func TestWebhookServer_SweeperOffHotPathAndStopsOnShutdown(t *testing.T) {
	const secret = "test-channel-secret"

	var sweepCount atomic.Int32
	line := &stubLineMessenger{imgBytes: makeTestJPEG()}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	handler := bot.NewBotHandler(line, repo, stateStore, &stubVisionClient{}, nil)

	ws := newWebhookServer(secret, handler, webhookOptions{
		SweepInterval: 25 * time.Millisecond,
		SweepFunc: func(_ context.Context) {
			sweepCount.Add(1)
		},
	})

	// Sending multiple webhook requests should NOT trigger sweep on the hot path.
	body := []byte(`{"events":[]}`)
	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		req.Header.Set("X-Line-Signature", signWebhookBody(secret, body))
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
	}
	if got := sweepCount.Load(); got != 0 {
		t.Fatalf("expected 0 sweeps on webhook hot path, got %d", got)
	}

	// Start background sweeper and verify it ticks periodically, then stops cleanly.
	ws.StartSweeper(context.Background())
	deadline := time.Now().Add(500 * time.Millisecond)
	for sweepCount.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := sweepCount.Load(); got < 2 {
		t.Fatalf("expected background sweeper to tick at least twice, got %d", got)
	}

	ws.StopSweeper()
	afterStop := sweepCount.Load()
	time.Sleep(60 * time.Millisecond)
	if got := sweepCount.Load(); got != afterStop {
		t.Fatalf("expected sweeper to stop after StopSweeper, count grew from %d to %d", afterStop, got)
	}
}

func TestWebhookServer_WaitBackgroundTimeout(t *testing.T) {
	const secret = "test-channel-secret"

	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	line := &stubLineMessenger{imgBytes: makeTestJPEG()}
	repo := storage.NewStoreRepository(nil, nil, nil, "")
	stateStore := internalmem.NewUserStateStore(nil)
	vision := &stubVisionClient{
		singleHook: func(_ context.Context) {
			close(started)
			<-release
		},
	}
	handler := bot.NewBotHandler(line, repo, stateStore, vision, nil)
	ws := newWebhookServer(secret, handler, webhookOptions{
		Async:        true,
		AsyncTimeout: 5 * time.Second,
	})

	body := []byte(`{
		"events": [{
			"type": "message",
			"replyToken": "tok-timeout",
			"source": {"type": "user", "userId": "user-timeout"},
			"message": {"type": "image", "id": "m-timeout"}
		}]
	}`)
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	req.Header.Set("X-Line-Signature", signWebhookBody(secret, body))
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	<-started

	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := ws.WaitBackground(shortCtx); err == nil {
		t.Fatal("expected WaitBackground to time out while worker is still blocked")
	}
}

type stubShutdowner struct {
	delay time.Duration
}

func (s *stubShutdowner) Shutdown(ctx context.Context) error {
	if s.delay <= 0 {
		return nil
	}
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestGracefulShutdown_BudgetAndCancelsAsyncWorkers(t *testing.T) {
	const secret = "test-channel-secret"

	t.Run("cancels stuck async worker and finishes within total shutdown budget", func(t *testing.T) {
		started := make(chan struct{})
		workerCancelled := make(chan struct{})

		line := &stubLineMessenger{imgBytes: makeTestJPEG()}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		stateStore := internalmem.NewUserStateStore(nil)
		vision := &stubVisionClient{
			singleHook: func(ctx context.Context) {
				close(started)
				<-ctx.Done()
				close(workerCancelled)
			},
		}
		handler := bot.NewBotHandler(line, repo, stateStore, vision, nil)
		ws := newWebhookServer(secret, handler, webhookOptions{
			Async:        true,
			AsyncTimeout: 30 * time.Second,
		})

		body := []byte(`{
			"events": [{
				"type": "message",
				"replyToken": "tok-shutdown",
				"source": {"type": "user", "userId": "user-shutdown"},
				"message": {"type": "image", "id": "m-shutdown"}
			}]
		}`)
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		req.Header.Set("X-Line-Signature", signWebhookBody(secret, body))
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)

		<-started

		budget := 180 * time.Millisecond
		start := time.Now()
		gracefulShutdown(&stubShutdowner{delay: 10 * time.Millisecond}, ws, budget)
		elapsed := time.Since(start)

		select {
		case <-workerCancelled:
		default:
			t.Fatal("expected stuck async worker context to be cancelled during gracefulShutdown")
		}
		if elapsed > budget+150*time.Millisecond {
			t.Errorf("expected gracefulShutdown to complete near budget %v, took %v", budget, elapsed)
		}
	})

	t.Run("allows fast async worker to complete within grace window", func(t *testing.T) {
		var finished atomic.Bool
		line := &stubLineMessenger{imgBytes: makeTestJPEG()}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		stateStore := internalmem.NewUserStateStore(nil)
		vision := &stubVisionClient{
			singleHook: func(ctx context.Context) {
				time.Sleep(20 * time.Millisecond)
				if ctx.Err() == nil {
					finished.Store(true)
				}
			},
		}
		handler := bot.NewBotHandler(line, repo, stateStore, vision, nil)
		ws := newWebhookServer(secret, handler, webhookOptions{
			Async:        true,
			AsyncTimeout: 5 * time.Second,
		})

		body := []byte(`{
			"events": [{
				"type": "message",
				"replyToken": "tok-fast",
				"source": {"type": "user", "userId": "user-fast"},
				"message": {"type": "image", "id": "m-fast"}
			}]
		}`)
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		req.Header.Set("X-Line-Signature", signWebhookBody(secret, body))
		rec := httptest.NewRecorder()
		ws.Handler().ServeHTTP(rec, req)

		gracefulShutdown(&stubShutdowner{}, ws, 500*time.Millisecond)

		if !finished.Load() {
			t.Fatal("expected fast async worker to finish cleanly before cancellation")
		}
	})
}
