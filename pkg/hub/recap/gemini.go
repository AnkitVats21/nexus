package recap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// DefaultModel is the summariser's model: a cheap text model, not Live.
const DefaultModel = "gemini-3.5-flash-lite"

const geminiBase = "https://generativelanguage.googleapis.com/v1beta/models/"

// The JSON the model must return (Summary).
var summarySchema = map[string]any{
	"type": "OBJECT",
	"properties": map[string]any{
		"recap": map[string]any{"type": "STRING"},
		"remember": map[string]any{"type": "ARRAY", "items": map[string]any{
			"type": "OBJECT",
			"properties": map[string]any{
				"subject": map[string]any{"type": "STRING"},
				"kind":    map[string]any{"type": "STRING", "enum": []string{"person", "place", "thing", "preference", "event"}},
				"fact":    map[string]any{"type": "STRING"},
			},
			"required": []string{"subject", "kind", "fact"},
		}},
		"forget": map[string]any{"type": "ARRAY", "items": map[string]any{
			"type": "OBJECT",
			"properties": map[string]any{
				"subject": map[string]any{"type": "STRING"},
				"fact":    map[string]any{"type": "STRING"},
			},
			"required": []string{"subject"},
		}},
	},
	"required": []string{"recap", "remember", "forget"},
}

// Gemini summarises with Gemini's generateContent. base is the API's
// models URL ("" for Google's); the key goes in a header, never the URL.
func Gemini(client *http.Client, base, key, model string) Summarise {
	if client == nil {
		client = http.DefaultClient
	}
	if base == "" {
		base = geminiBase
	}
	if model == "" {
		model = DefaultModel
	}
	model = strings.TrimPrefix(model, "models/")
	url := base + model + ":generateContent"
	return func(ctx context.Context, prompt string) (string, error) {
		body, _ := json.Marshal(map[string]any{
			"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": prompt}}}},
			"generationConfig": map[string]any{
				"temperature":      0.2,
				"responseMimeType": "application/json",
				"responseSchema":   summarySchema,
			},
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-goog-api-key", key)
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return "", err
		}
		if resp.StatusCode != http.StatusOK {
			msg := strings.TrimSpace(string(data))
			if len(msg) > 300 {
				msg = msg[:300]
			}
			return "", fmt.Errorf("gemini %s: %s", resp.Status, msg)
		}
		var out struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			return "", err
		}
		var b strings.Builder
		for _, c := range out.Candidates {
			for _, p := range c.Content.Parts {
				b.WriteString(p.Text)
			}
			break
		}
		if b.Len() == 0 {
			return "", errors.New("gemini returned no text")
		}
		return b.String(), nil
	}
}
