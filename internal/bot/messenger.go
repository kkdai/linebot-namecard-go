package bot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/line/line-bot-sdk-go/v8/linebot/messaging_api"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/flex"
)

// ReplyMessage represents a unified outbound message (Text, Image, or Flex) for LINE Messaging API and unit testing.
type ReplyMessage struct {
	Type       string                    `json:"type"` // "text", "image", "flex"
	Text       string                    `json:"text,omitempty"`
	ImageURL   string                    `json:"imageUrl,omitempty"`
	Flex       *flex.FlexPayload         `json:"flex,omitempty"`
	QuickReply *messaging_api.QuickReply `json:"quickReply,omitempty"`
}

// LineMessenger abstracts LINE Messaging API calls for production and unit tests.
type LineMessenger interface {
	ReplyMessages(ctx context.Context, replyToken string, msgs []ReplyMessage) error
	GetMessageContent(ctx context.Context, messageID string) ([]byte, error)
	ShowLoadingAnimation(ctx context.Context, chatID string, loadingSeconds int) error
}

// ErrImageTooLarge is returned when downloaded LINE image content exceeds MaxImageContentBytes.
var ErrImageTooLarge = errors.New("image content exceeds maximum allowed size")

// SDKLineMessenger implements LineMessenger using the official LINE Bot SDK v8.
type SDKLineMessenger struct {
	MessagingApi  *messaging_api.MessagingApiAPI
	BlobApi       *messaging_api.MessagingApiBlobAPI
	MaxImageBytes int64
}

// NewSDKLineMessenger initializes the official LINE Messaging API and Blob API clients
// with a bounded HTTP client timeout. Empty apiEndpoint / dataEndpoint keep the SDK defaults
// (api.line.me / api-data.line.me); non-empty values redirect to a local fake for verification.
func NewSDKLineMessenger(channelAccessToken, apiEndpoint, dataEndpoint string) (*SDKLineMessenger, error) {
	httpClient := &http.Client{
		Timeout: time.Duration(config.LineHTTPTimeoutSeconds) * time.Second,
	}
	msgOpts := []messaging_api.MessagingApiAPIOption{messaging_api.WithHTTPClient(httpClient)}
	if apiEndpoint != "" {
		msgOpts = append(msgOpts, messaging_api.WithEndpoint(apiEndpoint))
	}
	msgAPI, err := messaging_api.NewMessagingApiAPI(channelAccessToken, msgOpts...)
	if err != nil {
		return nil, err
	}
	blobOpts := []messaging_api.MessagingApiBlobAPIOption{messaging_api.WithBlobHTTPClient(httpClient)}
	if dataEndpoint != "" {
		blobOpts = append(blobOpts, messaging_api.WithBlobEndpoint(dataEndpoint))
	}
	blobAPI, err := messaging_api.NewMessagingApiBlobAPI(channelAccessToken, blobOpts...)
	if err != nil {
		return nil, err
	}
	return &SDKLineMessenger{
		MessagingApi:  msgAPI,
		BlobApi:       blobAPI,
		MaxImageBytes: config.MaxImageContentBytes,
	}, nil
}

// messagingClient returns a shallow copy of MessagingApi with ctx attached so concurrent
// requests do not race on the SDK struct's internal ctx field.
func (m *SDKLineMessenger) messagingClient(ctx context.Context) *messaging_api.MessagingApiAPI {
	api := *m.MessagingApi
	if ctx != nil {
		api.WithContext(ctx)
	}
	return &api
}

// blobClient returns a shallow copy of BlobApi with ctx attached so concurrent
// requests do not race on the SDK struct's internal ctx field.
func (m *SDKLineMessenger) blobClient(ctx context.Context) *messaging_api.MessagingApiBlobAPI {
	api := *m.BlobApi
	if ctx != nil {
		api.WithContext(ctx)
	}
	return &api
}

func readLimitedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = config.MaxImageContentBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w (limit %d bytes)", ErrImageTooLarge, maxBytes)
	}
	return data, nil
}

func (m *SDKLineMessenger) ReplyMessages(ctx context.Context, replyToken string, msgs []ReplyMessage) error {
	var sdkMsgs []messaging_api.MessageInterface
	for _, rm := range msgs {
		switch rm.Type {
		case "text":
			sdkMsgs = append(sdkMsgs, &messaging_api.TextMessage{
				Text:       rm.Text,
				QuickReply: rm.QuickReply,
			})
		case "image":
			sdkMsgs = append(sdkMsgs, &messaging_api.ImageMessage{
				OriginalContentUrl: rm.ImageURL,
				PreviewImageUrl:    rm.ImageURL,
				QuickReply:         rm.QuickReply,
			})
		case "flex":
			if rm.Flex != nil {
				fm, err := rm.Flex.ToLineFlexMessage(rm.QuickReply)
				if err != nil {
					return err
				}
				sdkMsgs = append(sdkMsgs, fm)
			}
		}
	}
	if len(sdkMsgs) == 0 {
		return nil
	}
	_, err := m.messagingClient(ctx).ReplyMessage(&messaging_api.ReplyMessageRequest{
		ReplyToken: replyToken,
		Messages:   sdkMsgs,
	})
	return err
}

func (m *SDKLineMessenger) GetMessageContent(ctx context.Context, messageID string) ([]byte, error) {
	resp, err := m.blobClient(ctx).GetMessageContent(messageID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("Warning: failed to close message content response body: %v", closeErr)
		}
	}()
	return readLimitedBody(resp.Body, m.MaxImageBytes)
}

func (m *SDKLineMessenger) ShowLoadingAnimation(ctx context.Context, chatID string, loadingSeconds int) error {
	if chatID == "" {
		return nil
	}
	if loadingSeconds <= 0 {
		loadingSeconds = config.LoadingAnimationSeconds
	}
	_, err := m.messagingClient(ctx).ShowLoadingAnimation(&messaging_api.ShowLoadingAnimationRequest{
		ChatId:         chatID,
		LoadingSeconds: int32(loadingSeconds),
	})
	return err
}
