package bot

import (
	"context"
	"sync"
	"time"

	"github.com/kkdai/linebot-namecard-go/internal/agent"
	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/gemini"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

// BotHandler coordinates LINE events, shared StateStore, Firestore-backed ADK Runner, Gemini Vision, and Storage.
type BotHandler struct {
	Line                LineMessenger
	Repo                storage.CardRepository
	StateStore          internalmem.StateStore
	Vision              gemini.VisionClient
	QueryAgent          agent.SmartQueryEngine
	NowFunc             func() float64
	ImageSetPairTimeout time.Duration

	imageSetMu      sync.Mutex
	pendingImageSet map[string]*pendingImageSetEntry
}

// NewBotHandler constructs a BotHandler with all dependencies.
func NewBotHandler(
	line LineMessenger,
	repo storage.CardRepository,
	stateStore internalmem.StateStore,
	vision gemini.VisionClient,
	queryAgent agent.SmartQueryEngine,
) *BotHandler {
	return &BotHandler{
		Line:                line,
		Repo:                repo,
		StateStore:          stateStore,
		Vision:              vision,
		QueryAgent:          queryAgent,
		ImageSetPairTimeout: time.Duration(config.ImageSetPairTimeoutSeconds) * time.Second,
		pendingImageSet:     make(map[string]*pendingImageSetEntry),
	}
}

func (h *BotHandler) now() float64 {
	if h.NowFunc != nil {
		return h.NowFunc()
	}
	if h.StateStore != nil {
		return h.StateStore.Now()
	}
	return float64(time.Now().UnixNano()) / 1e9
}

// SweepExpiredStates cleans up expired user states in shared memory and Firestore.
func (h *BotHandler) SweepExpiredStates(ctx context.Context) {
	h.StateStore.SweepExpiredStates(ctx, h.now())
}
