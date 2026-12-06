package gemini

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"log"
	"math"
	"net"
	"net/http"
	"strings"
	"time"

	"google.golang.org/genai"

	"github.com/kkdai/linebot-namecard-go/internal/config"
)

// VisionClient abstracts Gemini image-to-JSON extraction for production and testing.
type VisionClient interface {
	GenerateJSONFromImage(ctx context.Context, imgBytes []byte, prompt string) (string, error)
	GenerateJSONFromTwoImages(ctx context.Context, frontBytes, backBytes []byte, prompt string) (string, error)
	EnrichJSONWithBackside(ctx context.Context, existingCardJSON string, backBytes []byte, prompt string) (string, error)
}

// NamecardSchema returns the structured output schema matching Python's NAMECARD_SCHEMA.
func NamecardSchema() *genai.Schema {
	return &genai.Schema{
		Type: genai.TypeObject,
		Properties: map[string]*genai.Schema{
			"name": {
				Type:        genai.TypeString,
				Description: "聯絡人姓名，如果看不出來，請填寫 N/A",
			},
			"title": {
				Type:        genai.TypeString,
				Description: "職稱或頭銜，如果看不出來，請填寫 N/A",
			},
			"company": {
				Type:        genai.TypeString,
				Description: "公司名稱，如果看不出來，請填寫 N/A",
			},
			"address": {
				Type:        genai.TypeString,
				Description: "公司或聯絡地址，如果看不出來，請填寫 N/A",
			},
			"phone": {
				Type:        genai.TypeString,
				Description: "電話號碼，格式為 #886-0123-456-789,1234。沒有分機就忽略 ,1234。如果看不出來，請填寫 N/A",
			},
			"email": {
				Type:        genai.TypeString,
				Description: "電子郵件信箱，如果看不出來，請填寫 N/A",
			},
		},
		Required: []string{"name", "title", "company", "address", "phone", "email"},
	}
}

// DoubleSidedNamecardSchema returns an array schema so Gemini always returns a JSON array:
// 1 merged object for front+back of the same card, or 2 objects for two distinct cards.
func DoubleSidedNamecardSchema() *genai.Schema {
	return &genai.Schema{
		Type:  genai.TypeArray,
		Items: NamecardSchema(),
	}
}

// NormalizeToJPEG ensures the image is encoded as JPEG with its longest edge bounded by
// config.MaxImageDimension (1600px). Already-small JPEGs are returned as-is without re-encoding.
func NormalizeToJPEG(raw []byte) ([]byte, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid image bytes: %w", err)
	}
	if format == "jpeg" && cfg.Width > 0 && cfg.Height > 0 &&
		cfg.Width <= config.MaxImageDimension && cfg.Height <= config.MaxImageDimension {
		return raw, nil
	}

	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid image bytes: %w", err)
	}
	img = resizeIfNeeded(img, config.MaxImageDimension)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		return nil, fmt.Errorf("failed to encode JPEG: %w", err)
	}
	return buf.Bytes(), nil
}

// resizeIfNeeded proportionally downscales img using area averaging when its longest edge exceeds maxDim.
func resizeIfNeeded(img image.Image, maxDim int) image.Image {
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if maxDim <= 0 || (srcW <= maxDim && srcH <= maxDim) {
		return img
	}

	var dstW, dstH int
	if srcW >= srcH {
		dstW = maxDim
		dstH = int(math.Round(float64(srcH) * float64(maxDim) / float64(srcW)))
	} else {
		dstH = maxDim
		dstW = int(math.Round(float64(srcW) * float64(maxDim) / float64(srcH)))
	}
	if dstW < 1 {
		dstW = 1
	}
	if dstH < 1 {
		dstH = 1
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for dy := 0; dy < dstH; dy++ {
		sy0 := b.Min.Y + dy*srcH/dstH
		sy1 := b.Min.Y + (dy+1)*srcH/dstH
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}
		if sy1 > b.Max.Y {
			sy1 = b.Max.Y
		}
		for dx := 0; dx < dstW; dx++ {
			sx0 := b.Min.X + dx*srcW/dstW
			sx1 := b.Min.X + (dx+1)*srcW/dstW
			if sx1 <= sx0 {
				sx1 = sx0 + 1
			}
			if sx1 > b.Max.X {
				sx1 = b.Max.X
			}
			var rSum, gSum, bSum, aSum, count uint64
			for sy := sy0; sy < sy1; sy++ {
				for sx := sx0; sx < sx1; sx++ {
					r, g, bl, a := img.At(sx, sy).RGBA()
					rSum += uint64(r)
					gSum += uint64(g)
					bSum += uint64(bl)
					aSum += uint64(a)
					count++
				}
			}
			if count > 0 {
				dst.SetRGBA(dx, dy, color.RGBA{
					R: uint8((rSum / count) >> 8),
					G: uint8((gSum / count) >> 8),
					B: uint8((bSum / count) >> 8),
					A: uint8((aSum / count) >> 8),
				})
			}
		}
	}
	return dst
}

// GenAIClient implements VisionClient using Google's official google.golang.org/genai SDK on Vertex AI.
type GenAIClient struct {
	Client         *genai.Client
	ModelName      string
	CallTimeout    time.Duration
	TotalBudget    time.Duration
	MaxRetries     int
	RetryBaseDelay time.Duration
	// GenerateFunc allows unit tests to intercept the underlying GenerateContent call and inspect parts/config.
	GenerateFunc func(ctx context.Context, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error)
}

// NewGenAIClient creates a Vertex AI backed GenAIClient.
func NewGenAIClient(ctx context.Context, projectID, location string) (*GenAIClient, error) {
	if location == "" {
		location = "global"
	}
	cli, err := genai.NewClient(ctx, &genai.ClientConfig{
		Project:  projectID,
		Location: location,
		Backend:  genai.BackendVertexAI,
	})
	if err != nil {
		return nil, err
	}
	return &GenAIClient{
		Client:         cli,
		ModelName:      config.GeminiModelName,
		CallTimeout:    time.Duration(config.GeminiCallTimeoutSeconds) * time.Second,
		TotalBudget:    time.Duration(config.GeminiTotalBudgetSeconds) * time.Second,
		MaxRetries:     config.GeminiMaxRetries,
		RetryBaseDelay: 500 * time.Millisecond,
	}, nil
}

func (g *GenAIClient) callTimeout() time.Duration {
	if g.CallTimeout > 0 {
		return g.CallTimeout
	}
	return time.Duration(config.GeminiCallTimeoutSeconds) * time.Second
}

func (g *GenAIClient) totalBudget() time.Duration {
	if g.TotalBudget > 0 {
		return g.TotalBudget
	}
	return time.Duration(config.GeminiTotalBudgetSeconds) * time.Second
}

func (g *GenAIClient) maxRetries() int {
	if g.MaxRetries > 0 {
		return g.MaxRetries
	}
	return config.GeminiMaxRetries
}

func (g *GenAIClient) retryBaseDelay() time.Duration {
	if g.RetryBaseDelay > 0 {
		return g.RetryBaseDelay
	}
	return 500 * time.Millisecond
}

func isRetryableGeminiError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code == http.StatusTooManyRequests || apiErr.Code == http.StatusServiceUnavailable
	}
	var apiErrPtr *genai.APIError
	if errors.As(err, &apiErrPtr) && apiErrPtr != nil {
		return apiErrPtr.Code == http.StatusTooManyRequests || apiErrPtr.Code == http.StatusServiceUnavailable
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "429") || strings.Contains(lower, "503") ||
		strings.Contains(lower, "resource_exhausted")
}

func (g *GenAIClient) generate(ctx context.Context, parts []*genai.Part, schema *genai.Schema) (string, error) {
	modelName := g.ModelName
	if modelName == "" {
		modelName = config.GeminiModelName
	}
	if schema == nil {
		schema = NamecardSchema()
	}

	genCfg := &genai.GenerateContentConfig{
		ResponseMIMEType: "application/json",
		ResponseSchema:   schema,
		Labels:           map[string]string{"client_id": "namecard"},
	}

	contents := []*genai.Content{
		{
			Role:  genai.RoleUser,
			Parts: parts,
		},
	}

	timeout := g.callTimeout()
	maxRetries := g.maxRetries()
	baseDelay := g.retryBaseDelay()

	// Overall budget is min(parent ctx deadline, now + totalBudget).
	overallCtx, overallCancel := context.WithTimeout(ctx, g.totalBudget())
	defer overallCancel()
	overallDeadline, _ := overallCtx.Deadline()

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if overallCtx.Err() != nil {
			if lastErr != nil {
				return "", lastErr
			}
			return "", overallCtx.Err()
		}

		remaining := time.Until(overallDeadline)
		if remaining <= 0 {
			if lastErr != nil {
				return "", lastErr
			}
			return "", context.DeadlineExceeded
		}
		perCallTimeout := timeout
		if remaining < perCallTimeout {
			perCallTimeout = remaining
		}

		callCtx, cancel := context.WithTimeout(overallCtx, perCallTimeout)
		var resp *genai.GenerateContentResponse
		var err error
		if g.GenerateFunc != nil {
			resp, err = g.GenerateFunc(callCtx, modelName, contents, genCfg)
		} else {
			resp, err = g.Client.Models.GenerateContent(callCtx, modelName, contents, genCfg)
		}
		cancel()

		if err == nil {
			if resp == nil {
				log.Printf("gemini.generate: empty response from Gemini (model=%s)", modelName)
				return "", fmt.Errorf("empty response from Gemini")
			}
			return resp.Text(), nil
		}

		lastErr = err
		log.Printf("gemini.generate: GenerateContent failed (model=%s attempt=%d/%d): %v", modelName, attempt+1, maxRetries+1, err)

		// Do not retry if the overall/parent context is done, error is non-retryable,
		// or remaining budget is less than half of a single call timeout.
		if overallCtx.Err() != nil || attempt >= maxRetries || !isRetryableGeminiError(err) {
			break
		}
		if time.Until(overallDeadline) < timeout/2 {
			break
		}

		backoff := baseDelay * time.Duration(1<<attempt)
		timer := time.NewTimer(backoff)
		select {
		case <-overallCtx.Done():
			timer.Stop()
			return "", lastErr
		case <-timer.C:
		}
		if time.Until(overallDeadline) < timeout/2 {
			break
		}
	}

	return "", lastErr
}

// GenerateJSONFromImage extracts structured namecard JSON from a single card image.
func (g *GenAIClient) GenerateJSONFromImage(ctx context.Context, imgBytes []byte, prompt string) (string, error) {
	jpegBytes, err := NormalizeToJPEG(imgBytes)
	if err != nil {
		log.Printf("gemini.GenerateJSONFromImage: normalize image failed: %v", err)
		return "", err
	}
	parts := []*genai.Part{
		genai.NewPartFromText(prompt),
		genai.NewPartFromBytes(jpegBytes, "image/jpeg"),
	}
	return g.generate(ctx, parts, NamecardSchema())
}

// GenerateJSONFromTwoImages extracts and merges structured namecard JSON from front and back card images.
func (g *GenAIClient) GenerateJSONFromTwoImages(ctx context.Context, frontBytes, backBytes []byte, prompt string) (string, error) {
	frontJPEG, err := NormalizeToJPEG(frontBytes)
	if err != nil {
		log.Printf("gemini.GenerateJSONFromTwoImages: normalize front image failed: %v", err)
		return "", fmt.Errorf("front image error: %w", err)
	}
	backJPEG, err := NormalizeToJPEG(backBytes)
	if err != nil {
		log.Printf("gemini.GenerateJSONFromTwoImages: normalize back image failed: %v", err)
		return "", fmt.Errorf("back image error: %w", err)
	}
	parts := []*genai.Part{
		genai.NewPartFromText(prompt),
		genai.NewPartFromBytes(frontJPEG, "image/jpeg"),
		genai.NewPartFromBytes(backJPEG, "image/jpeg"),
	}
	return g.generate(ctx, parts, DoubleSidedNamecardSchema())
}

// EnrichJSONWithBackside merges an existing namecard's JSON fields with its backside image.
func (g *GenAIClient) EnrichJSONWithBackside(ctx context.Context, existingCardJSON string, backBytes []byte, prompt string) (string, error) {
	backJPEG, err := NormalizeToJPEG(backBytes)
	if err != nil {
		log.Printf("gemini.EnrichJSONWithBackside: normalize back image failed: %v", err)
		return "", fmt.Errorf("back image error: %w", err)
	}
	parts := []*genai.Part{
		genai.NewPartFromText(prompt),
		genai.NewPartFromText("既有名片資料（JSON）：\n" + existingCardJSON),
		genai.NewPartFromBytes(backJPEG, "image/jpeg"),
	}
	return g.generate(ctx, parts, NamecardSchema())
}
