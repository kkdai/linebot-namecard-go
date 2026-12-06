package bot

import (
	"context"
	"time"

	"github.com/kkdai/linebot-namecard-go/internal/config"
)

// ImageSet mirrors LINE webhook ImageSet metadata for multi-image messages.
type ImageSet struct {
	ID    string
	Index int
	Total int
}

type imageSetPairResult int

const (
	imageSetPairedByPeer imageSetPairResult = iota
	imageSetPairedHere
	imageSetTimedOut
)

type pendingImageSetEntry struct {
	index   int
	bytes   []byte
	claimed chan struct{}
}

func (h *BotHandler) imageSetPairTimeout() time.Duration {
	if h.ImageSetPairTimeout > 0 {
		return h.ImageSetPairTimeout
	}
	return time.Duration(config.ImageSetPairTimeoutSeconds) * time.Second
}

// pairImageSet coordinates pairing of two LINE imageSet images.
// The first arrival registers a pending entry and blocks up to ImageSetPairTimeout.
// If the second arrival comes in time, it claims the first entry under mutex and wakes
// the first goroutine (which returns imageSetPairedByPeer), while the second returns
// imageSetPairedHere with ordered front/back bytes. If the wait times out before being
// claimed, the first goroutine removes its own entry under mutex and returns imageSetTimedOut
// so it falls back to saving as a single card without losing data.
func (h *BotHandler) pairImageSet(ctx context.Context, userID string, imageSet *ImageSet, imgBytes []byte) (frontBytes, backBytes []byte, outcome imageSetPairResult) {
	key := userID + ":" + imageSet.ID

	h.imageSetMu.Lock()
	if h.pendingImageSet == nil {
		h.pendingImageSet = make(map[string]*pendingImageSetEntry)
	}
	if first, exists := h.pendingImageSet[key]; exists {
		delete(h.pendingImageSet, key)
		close(first.claimed)
		h.imageSetMu.Unlock()

		frontBytes, backBytes = first.bytes, imgBytes
		if imageSet.Index > 0 && first.index > 0 && imageSet.Index < first.index {
			frontBytes, backBytes = imgBytes, first.bytes
		}
		return frontBytes, backBytes, imageSetPairedHere
	}

	entry := &pendingImageSetEntry{
		index:   imageSet.Index,
		bytes:   imgBytes,
		claimed: make(chan struct{}),
	}
	h.pendingImageSet[key] = entry
	h.imageSetMu.Unlock()

	timer := time.NewTimer(h.imageSetPairTimeout())
	defer timer.Stop()

	select {
	case <-entry.claimed:
		return nil, nil, imageSetPairedByPeer
	case <-timer.C:
	case <-ctx.Done():
	}

	// Race-free resolution: only one side can remove this entry from pendingImageSet.
	h.imageSetMu.Lock()
	if h.pendingImageSet[key] == entry {
		delete(h.pendingImageSet, key)
		h.imageSetMu.Unlock()
		return nil, nil, imageSetTimedOut
	}
	h.imageSetMu.Unlock()
	return nil, nil, imageSetPairedByPeer
}
