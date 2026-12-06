package gemini

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/kkdai/linebot-namecard-go/internal/config"
)

func makeJPEGBytes(c color.Color) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 10, 10))
	for y := 0; y < 10; y++ {
		for x := 0; x < 10; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, nil)
	return buf.Bytes()
}

func TestGenerateJSONFromTwoImages_SendsPromptAndBothImagesWithSchema(t *testing.T) {
	front := makeJPEGBytes(color.White)
	back := makeJPEGBytes(color.Black)

	var capturedModel string
	var capturedContents []*genai.Content
	var capturedCfg *genai.GenerateContentConfig

	client := &GenAIClient{
		ModelName: config.GeminiModelName,
		GenerateFunc: func(_ context.Context, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			capturedModel = model
			capturedContents = contents
			capturedCfg = cfg
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{
					{
						Content: genai.NewContentFromText(`{"name":"王大明 David Wang"}`, genai.RoleModel),
					},
				},
			}, nil
		},
	}

	out, err := client.GenerateJSONFromTwoImages(context.Background(), front, back, config.DoubleSidedImagePrompt)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out != `{"name":"王大明 David Wang"}` {
		t.Errorf("unexpected output: %q", out)
	}
	if capturedModel != "gemini-3-flash-preview" {
		t.Errorf("expected model gemini-3-flash-preview, got %q", capturedModel)
	}
	if len(capturedContents) != 1 || len(capturedContents[0].Parts) != 3 {
		t.Fatalf("expected 1 content with 3 parts (prompt + front + back), got %v", capturedContents)
	}
	if capturedCfg.ResponseMIMEType != "application/json" || capturedCfg.ResponseSchema == nil {
		t.Errorf("expected application/json and non-nil ResponseSchema")
	}
	if capturedCfg.ResponseSchema.Type != genai.TypeArray || capturedCfg.ResponseSchema.Items == nil {
		t.Errorf("expected array ResponseSchema with non-nil Items for two-image call, got %+v", capturedCfg.ResponseSchema)
	}
	if capturedCfg.Labels["client_id"] != "namecard" {
		t.Errorf("expected label client_id=namecard, got %v", capturedCfg.Labels)
	}
}

func TestEnrichJSONWithBackside_SendsPromptExistingJSONAndBackImage(t *testing.T) {
	back := makeJPEGBytes(color.Black)
	existingJSON := `{"name":"王大明","title":"N/A","company":"測試公司","address":"N/A","phone":"#886-02-1234-5678","email":"david@example.com"}`

	var capturedContents []*genai.Content
	var capturedCfg *genai.GenerateContentConfig

	client := &GenAIClient{
		ModelName: config.GeminiModelName,
		GenerateFunc: func(_ context.Context, _ string, contents []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			capturedContents = contents
			capturedCfg = cfg
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{
					{
						Content: genai.NewContentFromText(`{"name":"王大明 David Wang","title":"Senior Engineer"}`, genai.RoleModel),
					},
				},
			}, nil
		},
	}

	out, err := client.EnrichJSONWithBackside(context.Background(), existingJSON, back, config.EnrichBacksidePrompt)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out != `{"name":"王大明 David Wang","title":"Senior Engineer"}` {
		t.Errorf("unexpected output: %q", out)
	}
	if len(capturedContents) != 1 || len(capturedContents[0].Parts) != 3 {
		t.Fatalf("expected 1 content with 3 parts (prompt + existing JSON + back image), got %v", capturedContents)
	}
	if capturedCfg.ResponseMIMEType != "application/json" || capturedCfg.ResponseSchema == nil {
		t.Errorf("expected application/json and non-nil ResponseSchema")
	}
	if capturedCfg.ResponseSchema.Type != genai.TypeObject {
		t.Errorf("expected object ResponseSchema for enrich call, got %+v", capturedCfg.ResponseSchema)
	}
}

func makeSizedJPEG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80})
	return buf.Bytes()
}

func makeSizedPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func TestNormalizeToJPEG_ResizeAndSkipSmallJPEG(t *testing.T) {
	t.Run("small JPEG is returned as-is without re-encoding", func(t *testing.T) {
		raw := makeSizedJPEG(800, 600)
		out, err := NormalizeToJPEG(raw)
		if err != nil {
			t.Fatalf("NormalizeToJPEG failed: %v", err)
		}
		if !bytes.Equal(out, raw) {
			t.Errorf("expected small JPEG to be returned unchanged without re-encoding")
		}
	})

	t.Run("oversized landscape JPEG is downscaled proportionally to 1600px long edge", func(t *testing.T) {
		raw := makeSizedJPEG(3200, 1600)
		out, err := NormalizeToJPEG(raw)
		if err != nil {
			t.Fatalf("NormalizeToJPEG failed: %v", err)
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("DecodeConfig failed: %v", err)
		}
		if format != "jpeg" {
			t.Errorf("expected jpeg format, got %q", format)
		}
		if cfg.Width != 1600 || cfg.Height != 800 {
			t.Errorf("expected resized dimensions 1600x800, got %dx%d", cfg.Width, cfg.Height)
		}
	})

	t.Run("oversized portrait PNG is downscaled proportionally to 1600px long edge and encoded as JPEG", func(t *testing.T) {
		raw := makeSizedPNG(1200, 2400)
		out, err := NormalizeToJPEG(raw)
		if err != nil {
			t.Fatalf("NormalizeToJPEG failed: %v", err)
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("DecodeConfig failed: %v", err)
		}
		if format != "jpeg" {
			t.Errorf("expected jpeg format, got %q", format)
		}
		if cfg.Width != 800 || cfg.Height != 1600 {
			t.Errorf("expected resized dimensions 800x1600, got %dx%d", cfg.Width, cfg.Height)
		}
	})
}

func TestGenAIClient_RetryAndTimeout(t *testing.T) {
	img := makeJPEGBytes(color.White)

	okResp := func() *genai.GenerateContentResponse {
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{Content: genai.NewContentFromText(`{"name":"王大明"}`, genai.RoleModel)},
			},
		}
	}

	t.Run("retries on 429 up to 2 times and succeeds on 3rd attempt", func(t *testing.T) {
		var calls atomic.Int32
		client := &GenAIClient{
			ModelName:      config.GeminiModelName,
			CallTimeout:    time.Second,
			MaxRetries:     2,
			RetryBaseDelay: 5 * time.Millisecond,
			GenerateFunc: func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				if calls.Add(1) <= 2 {
					return nil, genai.APIError{Code: http.StatusTooManyRequests, Message: "rate limited"}
				}
				return okResp(), nil
			},
		}
		out, err := client.GenerateJSONFromImage(context.Background(), img, "prompt")
		if err != nil {
			t.Fatalf("expected success on 3rd attempt, got %v", err)
		}
		if out != `{"name":"王大明"}` {
			t.Errorf("unexpected output: %q", out)
		}
		if got := calls.Load(); got != 3 {
			t.Errorf("expected 3 attempts (1 + 2 retries), got %d", got)
		}
	})

	t.Run("stops after 2 retries on persistent 503", func(t *testing.T) {
		var calls atomic.Int32
		client := &GenAIClient{
			ModelName:      config.GeminiModelName,
			CallTimeout:    time.Second,
			MaxRetries:     2,
			RetryBaseDelay: 5 * time.Millisecond,
			GenerateFunc: func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				calls.Add(1)
				return nil, genai.APIError{Code: http.StatusServiceUnavailable, Message: "service unavailable"}
			},
		}
		if _, err := client.GenerateJSONFromImage(context.Background(), img, "prompt"); err == nil {
			t.Fatalf("expected error after exhausting retries")
		}
		if got := calls.Load(); got != 3 {
			t.Errorf("expected 3 attempts (1 + 2 retries), got %d", got)
		}
	})

	t.Run("enforces per-call timeout and retries on timeout", func(t *testing.T) {
		var calls atomic.Int32
		client := &GenAIClient{
			ModelName:      config.GeminiModelName,
			CallTimeout:    30 * time.Millisecond,
			MaxRetries:     2,
			RetryBaseDelay: 5 * time.Millisecond,
			GenerateFunc: func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				if calls.Add(1) == 1 {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return okResp(), nil
			},
		}
		out, err := client.GenerateJSONFromImage(context.Background(), img, "prompt")
		if err != nil {
			t.Fatalf("expected retry after timeout to succeed, got %v", err)
		}
		if out != `{"name":"王大明"}` {
			t.Errorf("unexpected output: %q", out)
		}
		if got := calls.Load(); got != 2 {
			t.Errorf("expected 2 attempts, got %d", got)
		}
	})

	t.Run("does not retry non-retryable 400 error", func(t *testing.T) {
		var calls atomic.Int32
		client := &GenAIClient{
			ModelName:      config.GeminiModelName,
			CallTimeout:    time.Second,
			MaxRetries:     2,
			RetryBaseDelay: 5 * time.Millisecond,
			GenerateFunc: func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				calls.Add(1)
				return nil, genai.APIError{Code: http.StatusBadRequest, Message: "bad request"}
			},
		}
		if _, err := client.GenerateJSONFromImage(context.Background(), img, "prompt"); err == nil {
			t.Fatalf("expected 400 error")
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("expected 1 attempt without retry for 400, got %d", got)
		}
	})

	t.Run("does not retry when parent context is cancelled", func(t *testing.T) {
		var calls atomic.Int32
		parentCtx, cancel := context.WithCancel(context.Background())
		client := &GenAIClient{
			ModelName:      config.GeminiModelName,
			CallTimeout:    time.Second,
			MaxRetries:     2,
			RetryBaseDelay: 5 * time.Millisecond,
			GenerateFunc: func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				calls.Add(1)
				cancel()
				return nil, errors.New("503 unavailable")
			},
		}
		if _, err := client.GenerateJSONFromImage(parentCtx, img, "prompt"); err == nil {
			t.Fatalf("expected error on cancelled parent ctx")
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("expected 1 attempt when parent ctx cancelled, got %d", got)
		}
	})

	t.Run("does not retry permanent error containing unavailable substring", func(t *testing.T) {
		var calls atomic.Int32
		client := &GenAIClient{
			ModelName:      config.GeminiModelName,
			CallTimeout:    time.Second,
			TotalBudget:    5 * time.Second,
			MaxRetries:     2,
			RetryBaseDelay: 5 * time.Millisecond,
			GenerateFunc: func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				calls.Add(1)
				return nil, errors.New("model unavailable for region")
			},
		}
		if _, err := client.GenerateJSONFromImage(context.Background(), img, "prompt"); err == nil {
			t.Fatalf("expected error")
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("expected 1 attempt without retry for permanent 'unavailable' error, got %d", got)
		}
	})

	t.Run("consecutive timeouts stay within total budget", func(t *testing.T) {
		var calls atomic.Int32
		budget := 110 * time.Millisecond
		client := &GenAIClient{
			ModelName:      config.GeminiModelName,
			CallTimeout:    60 * time.Millisecond,
			TotalBudget:    budget,
			MaxRetries:     2,
			RetryBaseDelay: 5 * time.Millisecond,
			GenerateFunc: func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				calls.Add(1)
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		start := time.Now()
		_, err := client.GenerateJSONFromImage(context.Background(), img, "prompt")
		elapsed := time.Since(start)

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		// Total elapsed time must stay bounded by TotalBudget (+ small scheduling slack),
		// well below 3 * CallTimeout = 180ms.
		if elapsed > budget+50*time.Millisecond {
			t.Errorf("expected total elapsed <= %v, got %v", budget+50*time.Millisecond, elapsed)
		}
		if got := calls.Load(); got > 2 {
			t.Errorf("expected budget to cap retries to at most 2 attempts, got %d", got)
		}
	})

	t.Run("does not retry when remaining budget is less than half of CallTimeout", func(t *testing.T) {
		var calls atomic.Int32
		// CallTimeout=80ms, TotalBudget=100ms: after attempt 1 times out at 80ms,
		// remaining budget is ~20ms < 40ms (CallTimeout/2), so no retry should occur.
		client := &GenAIClient{
			ModelName:      config.GeminiModelName,
			CallTimeout:    80 * time.Millisecond,
			TotalBudget:    100 * time.Millisecond,
			MaxRetries:     2,
			RetryBaseDelay: 5 * time.Millisecond,
			GenerateFunc: func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				calls.Add(1)
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		start := time.Now()
		_, err := client.GenerateJSONFromImage(context.Background(), img, "prompt")
		elapsed := time.Since(start)

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("expected 1 attempt when remaining budget < CallTimeout/2, got %d", got)
		}
		if elapsed > 120*time.Millisecond {
			t.Errorf("expected early exit after 1st timeout (~80ms), got %v", elapsed)
		}
	})
}
