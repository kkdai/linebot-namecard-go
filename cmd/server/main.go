package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"cloud.google.com/go/firestore"
	gcs "cloud.google.com/go/storage"
	"firebase.google.com/go/v4/db"
	"github.com/line/line-bot-sdk-go/v8/linebot/webhook"

	"github.com/kkdai/linebot-namecard-go/internal/agent"
	"github.com/kkdai/linebot-namecard-go/internal/bot"
	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/gemini"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

func extractUserID(src webhook.SourceInterface) string {
	switch s := src.(type) {
	case webhook.UserSource:
		return s.UserId
	case *webhook.UserSource:
		return s.UserId
	case webhook.GroupSource:
		return s.UserId
	case *webhook.GroupSource:
		return s.UserId
	case webhook.RoomSource:
		return s.UserId
	case *webhook.RoomSource:
		return s.UserId
	default:
		return ""
	}
}

type webhookOptions struct {
	Async         bool
	AsyncTimeout  time.Duration
	SweepInterval time.Duration
	SweepFunc     func(context.Context)
	BaseCtx       context.Context
}

type webhookServer struct {
	channelSecret string
	handler       *bot.BotHandler
	async         bool
	asyncTimeout  time.Duration
	sweepInterval time.Duration
	sweepFunc     func(context.Context)

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	sweepMu     sync.Mutex
	sweepCancel context.CancelFunc
	sweepDone   chan struct{}
}

func newWebhookServer(channelSecret string, handler *bot.BotHandler, opts webhookOptions) *webhookServer {
	asyncTimeout := opts.AsyncTimeout
	if asyncTimeout <= 0 {
		asyncTimeout = time.Duration(config.WebhookAsyncTimeoutSeconds) * time.Second
	}
	sweepInterval := opts.SweepInterval
	if sweepInterval <= 0 {
		sweepInterval = time.Duration(config.StateSweepIntervalSeconds) * time.Second
	}
	sweepFn := opts.SweepFunc
	if sweepFn == nil && handler != nil {
		sweepFn = handler.SweepExpiredStates
	}
	baseCtx := opts.BaseCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	bgCtx, bgCancel := context.WithCancel(baseCtx)
	return &webhookServer{
		channelSecret: channelSecret,
		handler:       handler,
		async:         opts.Async,
		asyncTimeout:  asyncTimeout,
		sweepInterval: sweepInterval,
		sweepFunc:     sweepFn,
		bgCtx:         bgCtx,
		bgCancel:      bgCancel,
	}
}

// CancelBackground cancels the root context shared by all async webhook workers.
func (ws *webhookServer) CancelBackground() {
	if ws.bgCancel != nil {
		ws.bgCancel()
	}
}

// StartSweeper launches a background ticker that periodically sweeps expired user states
// off the webhook hot path. Call StopSweeper (or cancel ctx) during shutdown.
func (ws *webhookServer) StartSweeper(ctx context.Context) {
	if ws.sweepFunc == nil || ws.sweepInterval <= 0 {
		return
	}
	ws.sweepMu.Lock()
	if ws.sweepCancel != nil {
		ws.sweepMu.Unlock()
		return
	}
	sweepCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	ws.sweepCancel = cancel
	ws.sweepDone = done
	ws.sweepMu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(ws.sweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sweepCtx.Done():
				return
			case <-ticker.C:
				ws.sweepFunc(sweepCtx)
			}
		}
	}()
}

// StopSweeper stops the background state sweeper ticker and waits for it to exit.
func (ws *webhookServer) StopSweeper() {
	ws.sweepMu.Lock()
	cancel := ws.sweepCancel
	done := ws.sweepDone
	ws.sweepCancel = nil
	ws.sweepDone = nil
	ws.sweepMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// WaitBackground waits for all in-flight async webhook workers to finish, bounded by ctx.
func (ws *webhookServer) WaitBackground(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ws.bgWG.Wait()
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func dispatchEvents(ctx context.Context, handler *bot.BotHandler, events []webhook.EventInterface) {
	var wg sync.WaitGroup
	for _, ev := range events {
		switch e := ev.(type) {
		case webhook.MessageEvent:
			userID := extractUserID(e.Source)
			switch m := e.Message.(type) {
			case webhook.TextMessageContent:
				if err := handler.HandleTextEvent(ctx, e.ReplyToken, userID, m.Text); err != nil {
					log.Printf("Error handling text event: %v", err)
				}
			case webhook.ImageMessageContent:
				if m.ImageSet != nil {
					replyToken := e.ReplyToken
					msgID := m.Id
					imgSet := &bot.ImageSet{
						ID:    m.ImageSet.Id,
						Index: int(m.ImageSet.Index),
						Total: int(m.ImageSet.Total),
					}
					wg.Add(1)
					go func() {
						defer wg.Done()
						if err := handler.HandleImageEventWithSet(ctx, replyToken, userID, msgID, imgSet); err != nil {
							log.Printf("Error handling image event: %v", err)
						}
					}()
				} else {
					if err := handler.HandleImageEvent(ctx, e.ReplyToken, userID, m.Id); err != nil {
						log.Printf("Error handling image event: %v", err)
					}
				}
			}
		case webhook.PostbackEvent:
			userID := extractUserID(e.Source)
			if e.Postback != nil {
				if err := handler.HandlePostbackEvent(ctx, e.ReplyToken, userID, e.Postback.Data); err != nil {
					log.Printf("Error handling postback event: %v", err)
				}
			}
		}
	}
	wg.Wait()
}

func (ws *webhookServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})

		case http.MethodPost:
			cb, err := webhook.ParseRequest(ws.channelSecret, r)
			if err != nil {
				if errors.Is(err, webhook.ErrInvalidSignature) {
					http.Error(w, "Invalid signature", http.StatusBadRequest)
					return
				}
				http.Error(w, "Bad request", http.StatusBadRequest)
				return
			}

			if ws.async {
				events := cb.Events
				ws.bgWG.Add(1)
				go func() {
					defer ws.bgWG.Done()
					bgCtx, cancel := context.WithTimeout(ws.bgCtx, ws.asyncTimeout)
					defer cancel()
					dispatchEvents(bgCtx, ws.handler, events)
				}()
			} else {
				dispatchEvents(r.Context(), ws.handler, cb.Events)
			}

			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))

		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})
	return mux
}

type httpShutdowner interface {
	Shutdown(ctx context.Context) error
}

// gracefulShutdown stops accepting new HTTP requests, stops the state sweeper, and waits for
// then cancels in-flight async workers — all within totalBudget (Cloud Run SIGTERM grace < 10s).
func gracefulShutdown(srv httpShutdowner, ws *webhookServer, totalBudget time.Duration) {
	if totalBudget <= 0 {
		totalBudget = time.Duration(config.ShutdownBudgetSeconds) * time.Second
	}
	deadline := time.Now().Add(totalBudget)
	defer ws.CancelBackground()

	// 1. Stop accepting new HTTP requests and drain active handlers (at most half the budget).
	if srv != nil {
		httpCtx, httpCancel := context.WithTimeout(context.Background(), totalBudget/2)
		if err := srv.Shutdown(httpCtx); err != nil {
			log.Printf("Warning: HTTP server shutdown error: %v", err)
		}
		httpCancel()
	}

	// 2. Stop periodic state sweeper.
	ws.StopSweeper()

	// 3. Give async workers a grace window to finish cleanly, then cancel and drain within remaining budget.
	remaining := time.Until(deadline)
	if remaining <= 0 {
		ws.CancelBackground()
		return
	}

	grace := remaining * 2 / 3
	graceCtx, graceCancel := context.WithTimeout(context.Background(), grace)
	err := ws.WaitBackground(graceCtx)
	graceCancel()
	if err == nil {
		return
	}

	ws.CancelBackground()
	drainCtx, drainCancel := context.WithDeadline(context.Background(), deadline)
	defer drainCancel()
	if err := ws.WaitBackground(drainCtx); err != nil {
		log.Printf("Warning: background webhook workers did not finish before shutdown budget: %v", err)
	}
}

func newServerMux(channelSecret string, handler *bot.BotHandler) http.Handler {
	return newWebhookServer(channelSecret, handler, webhookOptions{}).Handler()
}

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("Configuration error: %v", err)
	}

	// 1. Initialize Cloud Firestore, Firebase RTDB (optional), and Cloud Storage
	var (
		fsClient     *firestore.Client
		rtdbClient   *db.Client
		bucketHandle *gcs.BucketHandle
	)
	switch {
	case cfg.MemoryOnly:
		log.Println("NAMECARD_MEMORY_ONLY set: skipping Firestore/Firebase, using in-process memory.")
	default:
		fsClient, rtdbClient, bucketHandle, err = storage.InitCloudClients(ctx, cfg)
		if err != nil {
			log.Printf("Warning: Cloud client initialization encountered error (running with shared memory fallback): %v", err)
		} else {
			log.Println("Cloud Firestore & Firebase Admin SDK initialized successfully.")
		}
	}
	if fsClient != nil {
		defer func() {
			if err := fsClient.Close(); err != nil {
				log.Printf("Warning: failed to close Firestore client: %v", err)
			}
		}()
	}

	// 2. Initialize Shared Memory + Firestore Persistence Services
	docStore := internalmem.NewFirestoreDocStore(fsClient)
	stateStore := internalmem.NewUserStateStore(docStore)
	sessionSvc := internalmem.NewFirestoreSessionService(docStore)
	memorySvc := internalmem.NewFirestoreMemoryService(docStore)

	// 3. Initialize Card Repository (Firestore + Firebase RTDB + Shared Memory Cache)
	repo := storage.NewStoreRepository(fsClient, rtdbClient, bucketHandle, cfg.FirebaseStorageBucket)

	// 4. Initialize Gemini Vision Client (Single & Double-Sided OCR)
	visionCli, err := gemini.NewGenAIClient(ctx, cfg.ProjectID, cfg.Location)
	if err != nil {
		log.Fatalf("Failed to initialize Gemini Vision client: %v", err)
	}

	// 5. Initialize Shared ADK Agent & Runner (backed by Firestore SessionService & MemoryService)
	adkSvc, err := agent.NewADKService(
		ctx,
		cfg.ProjectID,
		cfg.Location,
		repo,
		stateStore,
		sessionSvc,
		memorySvc,
		nil,
	)
	if err != nil {
		log.Fatalf("Failed to initialize ADK Agent service: %v", err)
	}

	// 6. Initialize LINE Messaging API client & BotHandler
	lineMessenger, err := bot.NewSDKLineMessenger(cfg.ChannelAccessToken, cfg.LineAPIEndpoint, cfg.LineDataAPIEndpoint)
	if err != nil {
		log.Fatalf("Failed to initialize LINE Messaging API client: %v", err)
	}
	handler := bot.NewBotHandler(lineMessenger, repo, stateStore, visionCli, adkSvc)

	// 7. Setup HTTP Routes (matching FastAPI GET / and POST /) & background state sweeper
	ws := newWebhookServer(cfg.ChannelSecret, handler, webhookOptions{
		Async:         cfg.WebhookAsync,
		AsyncTimeout:  time.Duration(config.WebhookAsyncTimeoutSeconds) * time.Second,
		SweepInterval: time.Duration(config.StateSweepIntervalSeconds) * time.Second,
		BaseCtx:       ctx,
	})
	ws.StartSweeper(ctx)

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           ws.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("Starting LINE Bot Namecard Go + ADK server on port %s (WEBHOOK_ASYNC=%t)...", cfg.Port, cfg.WebhookAsync)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Server error: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	gracefulShutdown(srv, ws, time.Duration(config.ShutdownBudgetSeconds)*time.Second)
	log.Println("Server gracefully stopped.")
}
