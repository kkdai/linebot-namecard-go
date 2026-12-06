package bot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/line/line-bot-sdk-go/v8/linebot/messaging_api"

	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestReadLimitedBody_AndSDKLineMessengerLimit(t *testing.T) {
	t.Run("readLimitedBody enforces byte limit", func(t *testing.T) {
		exact := bytes.Repeat([]byte("a"), 16)
		got, err := readLimitedBody(bytes.NewReader(exact), 16)
		if err != nil || len(got) != 16 {
			t.Fatalf("expected 16 bytes without error, got len=%d err=%v", len(got), err)
		}

		over := bytes.Repeat([]byte("a"), 17)
		if _, err := readLimitedBody(bytes.NewReader(over), 16); !errors.Is(err, ErrImageTooLarge) {
			t.Fatalf("expected ErrImageTooLarge for 17 bytes with limit 16, got %v", err)
		}
	})

	t.Run("SDKLineMessenger enforces MaxImageBytes and respects ctx", func(t *testing.T) {
		var sawCtx atomic.Bool
		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if err := req.Context().Err(); err != nil {
					return nil, err
				}
				sawCtx.Store(true)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"image/jpeg"}},
					Body:       io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("x"), 64))),
				}, nil
			}),
		}

		blobAPI, err := messaging_api.NewMessagingApiBlobAPI(
			"test-token",
			messaging_api.WithBlobHTTPClient(client),
		)
		if err != nil {
			t.Fatalf("NewMessagingApiBlobAPI failed: %v", err)
		}
		m := &SDKLineMessenger{
			BlobApi:       blobAPI,
			MaxImageBytes: 32,
		}

		if _, err := m.GetMessageContent(context.Background(), "msg-big"); !errors.Is(err, ErrImageTooLarge) {
			t.Fatalf("expected ErrImageTooLarge, got %v", err)
		}
		if !sawCtx.Load() {
			t.Fatalf("expected custom HTTP transport to be called")
		}

		// Cancelled ctx should fail without hanging
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		m.MaxImageBytes = 1024
		if _, err := m.GetMessageContent(cancelledCtx, "msg-cancel"); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on cancelled context, got %v", err)
		}
	})

	t.Run("HandleImageEvent replies friendly message when image exceeds limit", func(t *testing.T) {
		ctx := context.Background()
		line := &fakeLineMessenger{
			contentErr: fmt.Errorf("%w (limit 20MB)", ErrImageTooLarge),
		}
		repo := storage.NewStoreRepository(nil, nil, nil, "")
		stateStore := internalmem.NewUserStateStore(nil)
		vision := &fakeVisionClient{singleJSON: testCardJSON}
		h := NewBotHandler(line, repo, stateStore, vision, nil)

		if err := h.HandleImageEvent(ctx, "tok-big", "user-1", "msg-big"); err != nil {
			t.Fatalf("expected friendly reply without returning error, got %v", err)
		}
		if vision.singleCall != 0 {
			t.Errorf("expected vision not to be called when image is too large, got %d calls", vision.singleCall)
		}
		if len(line.lastMsgs) != 1 || !strings.Contains(line.lastMsgs[0].Text, "圖片檔案過大") {
			t.Errorf("expected friendly size limit reply, got %+v", line.lastMsgs)
		}
	})
}
