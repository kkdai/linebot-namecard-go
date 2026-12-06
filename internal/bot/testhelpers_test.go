package bot

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"sync"
	"time"

	"github.com/kkdai/linebot-namecard-go/internal/agent"
	"github.com/kkdai/linebot-namecard-go/internal/models"
)

type fakeLineMessenger struct {
	mu                 sync.Mutex
	imageBytes         []byte
	imageByMsgID       map[string][]byte
	lastToken          string
	lastMsgs           []ReplyMessage
	replyCount         int
	loadingCalls       int
	lastLoadingChatID  string
	lastLoadingSeconds int
	loadingErr         error
	contentErr         error
}

func (f *fakeLineMessenger) ReplyMessages(_ context.Context, replyToken string, msgs []ReplyMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastToken = replyToken
	f.lastMsgs = msgs
	f.replyCount++
	return nil
}

func (f *fakeLineMessenger) GetMessageContent(_ context.Context, messageID string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.contentErr != nil {
		return nil, f.contentErr
	}
	if f.imageByMsgID != nil {
		if b, ok := f.imageByMsgID[messageID]; ok {
			return b, nil
		}
	}
	return f.imageBytes, nil
}

func (f *fakeLineMessenger) ShowLoadingAnimation(_ context.Context, chatID string, loadingSeconds int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadingCalls++
	f.lastLoadingChatID = chatID
	f.lastLoadingSeconds = loadingSeconds
	return f.loadingErr
}

type fakeVisionClient struct {
	mu               sync.Mutex
	singleJSON       string
	singleJSONQueue  []string
	singleErr        error
	mergeJSON        string
	mergeErr         error
	enrichJSON       string
	enrichErr        error
	singleCall       int
	mergeCall        int
	enrichCall       int
	lastFrontBytes   []byte
	lastBackBytes    []byte
	lastExistingJSON string
}

func (v *fakeVisionClient) GenerateJSONFromImage(_ context.Context, _ []byte, _ string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.singleCall++
	if v.singleErr != nil {
		return "", v.singleErr
	}
	if len(v.singleJSONQueue) > 0 {
		out := v.singleJSONQueue[0]
		v.singleJSONQueue = v.singleJSONQueue[1:]
		return out, nil
	}
	return v.singleJSON, nil
}

func (v *fakeVisionClient) GenerateJSONFromTwoImages(_ context.Context, frontBytes, backBytes []byte, _ string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.mergeCall++
	v.lastFrontBytes = frontBytes
	v.lastBackBytes = backBytes
	if v.mergeErr != nil {
		return "", v.mergeErr
	}
	return v.mergeJSON, nil
}

func (v *fakeVisionClient) EnrichJSONWithBackside(_ context.Context, existingCardJSON string, backBytes []byte, _ string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.enrichCall++
	v.lastExistingJSON = existingCardJSON
	v.lastBackBytes = backBytes
	if v.enrichErr != nil {
		return "", v.enrichErr
	}
	return v.enrichJSON, nil
}

type fakeQueryEngine struct {
	called  int
	lastUID string
	lastMsg string
	result  *agent.SmartQueryResult
	err     error
}

func (q *fakeQueryEngine) RunQuery(_ context.Context, userID, msg string) (*agent.SmartQueryResult, error) {
	q.called++
	q.lastUID = userID
	q.lastMsg = msg
	return q.result, q.err
}

func makeJPEG(c color.Color) []byte {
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

const (
	testCardJSON   = `{"name":"王大明","title":"工程師","company":"測試公司","address":"台北市","phone":"#886-02-1234-5678","email":"david@example.com"}`
	mergedCardJSON = `{"name":"王大明 David Wang","title":"工程師","company":"測試公司","address":"台北市","phone":"#886-02-1234-5678","email":"david@example.com"}`
)

type failingCardStore struct {
	mu               sync.Mutex
	cards            map[string]map[string]models.Namecard
	idSeq            int
	setErr           error
	failAfterN       int // if > 0, fail SetCard after this many successful calls
	setSuccessN      int
	deleteErr        error
	deleteFailAfterN int // if > 0, fail DeleteCard after this many successful calls
	deleteSuccessN   int
}

func newFailingCardStore() *failingCardStore {
	return &failingCardStore{
		cards: make(map[string]map[string]models.Namecard),
	}
}

func (f *failingCardStore) GetUserCards(_ context.Context, userID string) (map[string]models.Namecard, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]models.Namecard, len(f.cards[userID]))
	for k, v := range f.cards[userID] {
		out[k] = v
	}
	return out, nil
}

func (f *failingCardStore) GetCard(_ context.Context, userID, cardID string) (*models.Namecard, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.cards[userID][cardID]
	if !ok {
		return nil, nil
	}
	copied := c
	return &copied, nil
}

func (f *failingCardStore) NewCardID(_ string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.idSeq++
	return fmt.Sprintf("fs-card-%d", f.idSeq)
}

func (f *failingCardStore) SetCard(_ context.Context, userID, cardID string, card models.Namecard) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setErr != nil {
		if f.failAfterN <= 0 || f.setSuccessN >= f.failAfterN {
			return f.setErr
		}
	}
	if f.cards[userID] == nil {
		f.cards[userID] = make(map[string]models.Namecard)
	}
	f.cards[userID][cardID] = card
	f.setSuccessN++
	return nil
}

func (f *failingCardStore) DeleteCard(_ context.Context, userID, cardID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		if f.deleteFailAfterN <= 0 || f.deleteSuccessN >= f.deleteFailAfterN {
			return f.deleteErr
		}
	}
	delete(f.cards[userID], cardID)
	f.deleteSuccessN++
	return nil
}

func (f *failingCardStore) IsMigratedFromRTDB(_ context.Context, _ string) (bool, error) {
	return true, nil
}

func (f *failingCardStore) MarkMigratedFromRTDB(_ context.Context, _ string, _ time.Time) error {
	return nil
}
