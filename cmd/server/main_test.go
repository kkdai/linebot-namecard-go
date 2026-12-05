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
	"testing"
	"time"

	"github.com/kkdai/linebot-namecard-go/internal/bot"
	internalmem "github.com/kkdai/linebot-namecard-go/internal/memory"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

type stubLineMessenger struct {
	mu         sync.Mutex
	imgBytes   []byte
	replyCount int
	lastMsgs   []bot.ReplyMessage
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

type stubVisionClient struct {
	mu        sync.Mutex
	mergeCall int
	mergeJSON string
}

func (v *stubVisionClient) GenerateJSONFromImage(_ context.Context, _ []byte, _ string) (string, error) {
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
