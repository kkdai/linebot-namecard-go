// Command fakes stands in for every external system the namecard bot talks to,
// so the real server binary can be driven end to end with no real credentials:
//
//   - LINE Messaging API  (/v2/bot/message/reply, /v2/bot/chat/loading/start)
//   - LINE blob API       (/v2/bot/message/{id}/content, serves a generated PNG)
//   - Gemini on Vertex AI (…:generateContent; vision OCR JSON and a scripted ADK agent)
//   - OAuth token endpoint (/token, for the throwaway service account)
//
// Everything the bot sends is appended as one JSON line to -out (the evidence file)
// and is also readable from GET /__captured. Unknown paths answer 404 and are
// captured too, so a request that escapes the expected surface is visible.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type capture struct {
	Seq    int             `json:"seq"`
	Time   string          `json:"time"`
	Kind   string          `json:"kind"` // line.reply, line.loading, line.content, gemini.vision, gemini.agent, oauth.token, unknown
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Body   json.RawMessage `json:"body,omitempty"`
	Note   string          `json:"note,omitempty"`
}

type server struct {
	mu   sync.Mutex
	seq  int
	list []capture
	out  *os.File
}

func (s *server) record(kind string, r *http.Request, body []byte, note string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	c := capture{Seq: s.seq, Time: time.Now().UTC().Format(time.RFC3339Nano), Kind: kind, Method: r.Method, Path: r.URL.Path, Note: note}
	if json.Valid(body) {
		c.Body = body
	} else if len(body) > 0 {
		c.Note = strings.TrimSpace(c.Note + fmt.Sprintf(" (non-JSON body, %d bytes)", len(body)))
	}
	s.list = append(s.list, c)
	if s.out != nil {
		line, _ := json.Marshal(c)
		_, _ = s.out.Write(append(line, '\n'))
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func cardPNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 64, 40))
	for x := 0; x < 64; x++ {
		for y := 0; y < 40; y++ {
			img.Set(x, y, color.RGBA{R: 240, G: 240, B: 250, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// geminiRequest is the subset of a Vertex generateContent request the fake inspects.
type geminiRequest struct {
	Contents []struct {
		Role  string `json:"role"`
		Parts []struct {
			Text             string          `json:"text"`
			InlineData       json.RawMessage `json:"inlineData"`
			FunctionResponse *struct {
				Name     string         `json:"name"`
				Response map[string]any `json:"response"`
			} `json:"functionResponse"`
		} `json:"parts"`
	} `json:"contents"`
	Tools            []json.RawMessage `json:"tools"`
	GenerationConfig struct {
		ResponseSchema struct {
			Type string `json:"type"`
		} `json:"responseSchema"`
	} `json:"generationConfig"`
}

func textResponse(text string) map[string]any {
	return map[string]any{"candidates": []any{map[string]any{
		"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}},
		"finishReason": "STOP",
	}}}
}

func callResponse(name string, args map[string]any) map[string]any {
	return map[string]any{"candidates": []any{map[string]any{
		"content": map[string]any{"role": "model", "parts": []any{
			map[string]any{"functionCall": map[string]any{"name": name, "args": args}},
		}},
		"finishReason": "STOP",
	}}}
}

const (
	fakeName    = "王大明"
	fakeCompany = "測試股份有限公司"
	fakeEmail   = "daming.wang@example.test"
)

// visionProfile selects which canned card the fake OCR returns (set via POST /__profile?name=b).
var (
	profileMu      sync.Mutex
	visionProfile  = "a"
	visionProfiles = map[string]map[string]string{
		"a": {
			"name": fakeName, "title": "資深工程師", "company": fakeCompany,
			"address": "台北市信義區測試路 1 號", "phone": "#886-0912-345-678", "email": fakeEmail,
		},
		"b": {
			"name": "李小華", "title": "產品經理", "company": "範例科技有限公司",
			"address": "新北市板橋區範例街 2 號", "phone": "#886-0922-111-222", "email": "xiaohua.li@example.test",
		},
	}
)

func visionCard() map[string]string {
	profileMu.Lock()
	defer profileMu.Unlock()
	return visionProfiles[visionProfile]
}

// agentTurn scripts the ADK agent: search -> display the first hit -> final text.
func agentTurn(req geminiRequest) (kind string, resp map[string]any, note string) {
	var lastUser string
	var lastFn *struct {
		Name     string         `json:"name"`
		Response map[string]any `json:"response"`
	}
	for i, c := range req.Contents {
		for _, p := range c.Parts {
			if c.Role == "user" && p.Text != "" && p.FunctionResponse == nil {
				lastUser = p.Text
			}
			if p.FunctionResponse != nil && i == len(req.Contents)-1 {
				lastFn = p.FunctionResponse
			}
		}
	}
	switch {
	case lastFn == nil:
		q := lastUser
		for _, w := range []string{"幫我查一下", "查一下", "查詢"} {
			q = strings.TrimSpace(strings.ReplaceAll(q, w, ""))
		}
		return "gemini.agent", callResponse("search_namecards", map[string]any{"query": q}), "scripted: search_namecards(" + q + ")"
	case lastFn.Name == "search_namecards":
		if cards, ok := lastFn.Response["cards"].([]any); ok && len(cards) > 0 {
			if first, ok := cards[0].(map[string]any); ok {
				for _, key := range []string{"card_id", "CardID", "cardId"} {
					if id, ok := first[key].(string); ok && id != "" {
						return "gemini.agent", callResponse("display_namecard", map[string]any{"card_id": id}), "scripted: display_namecard(" + id + ")"
					}
				}
			}
		}
		return "gemini.agent", textResponse("找不到符合的名片。"), "scripted: no hits"
	default:
		return "gemini.agent", textResponse("已為您找到名片（fake Gemini 腳本回覆）。"), "scripted: final text"
	}
}

func (s *server) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	p := r.URL.Path
	switch {
	case r.Method == http.MethodGet && p == "/__captured":
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, 200, s.list)
	case r.Method == http.MethodPost && p == "/__profile":
		name := r.URL.Query().Get("name")
		profileMu.Lock()
		_, known := visionProfiles[name]
		if known {
			visionProfile = name
		}
		profileMu.Unlock()
		if !known {
			writeJSON(w, 400, map[string]string{"error": "unknown profile " + name})
			return
		}
		writeJSON(w, 200, map[string]string{"profile": name})
	case r.Method == http.MethodGet && p == "/__health":
		writeJSON(w, 200, map[string]string{"status": "ok", "role": "namecard-verify-fakes"})
	case r.Method == http.MethodPost && p == "/v2/bot/message/reply":
		s.record("line.reply", r, body, "")
		writeJSON(w, 200, map[string]any{"sentMessages": []any{}})
	case r.Method == http.MethodPost && p == "/v2/bot/chat/loading/start":
		s.record("line.loading", r, body, "")
		writeJSON(w, 202, map[string]any{})
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/v2/bot/message/") && strings.HasSuffix(p, "/content"):
		s.record("line.content", r, nil, "served generated 64x40 PNG")
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(cardPNG())
	case r.Method == http.MethodPost && strings.Contains(p, "/token"):
		s.record("oauth.token", r, nil, "")
		writeJSON(w, 200, map[string]any{"access_token": "fake-access-token", "token_type": "Bearer", "expires_in": 3600})
	case r.Method == http.MethodPost && (strings.HasSuffix(p, ":generateContent") || strings.HasSuffix(p, ":streamGenerateContent")):
		var req geminiRequest
		_ = json.Unmarshal(body, &req)
		var resp map[string]any
		kind, note := "gemini.vision", "canned card JSON"
		if len(req.Tools) > 0 {
			kind, resp, note = agentTurn(req)
		} else if req.GenerationConfig.ResponseSchema.Type == "ARRAY" {
			b, _ := json.Marshal([]map[string]string{visionCard()})
			resp = textResponse(string(b))
		} else {
			b, _ := json.Marshal(visionCard())
			resp = textResponse(string(b))
		}
		// Do not store the (possibly large) request body; record only what the fake decided.
		s.record(kind, r, nil, note)
		if strings.HasSuffix(p, ":streamGenerateContent") {
			b, _ := json.Marshal(resp)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			return
		}
		writeJSON(w, 200, resp)
	default:
		s.record("unknown", r, body, "UNEXPECTED request: the bot reached a surface this fake does not model")
		writeJSON(w, 404, map[string]string{"error": "unmodelled by verify fakes"})
	}
}

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "listen address")
	out := flag.String("out", "", "append captured requests as JSON lines to this file")
	portFile := flag.String("port-file", "", "write the chosen port to this file once listening")
	flag.Parse()

	s := &server{list: []capture{}}
	if *out != "" {
		f, err := os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			log.Fatal(err)
		}
		s.out = f
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if *portFile != "" {
		if err := os.WriteFile(*portFile, []byte(fmt.Sprint(port)), 0o644); err != nil {
			log.Fatal(err)
		}
	}
	log.Printf("verify fakes listening on 127.0.0.1:%d", port)
	log.Fatal((&http.Server{Handler: http.HandlerFunc(s.handle), ReadHeaderTimeout: 10 * time.Second}).Serve(ln))
}
