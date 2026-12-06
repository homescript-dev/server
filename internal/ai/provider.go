// Package ai generates automations and explains traces with an LLM:
// the Claude API or a local OpenAI-compatible server (Ollama, llama.cpp,
// LM Studio, vLLM).
package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Message is one conversation turn ("user" or "assistant").
type Message struct {
	Role    string
	Content string
}

// Request is a completion request. With Schema set the reply must be a JSON
// object matching it.
type Request struct {
	System   string
	Messages []Message
	Schema   map[string]any
	Effort   string // Claude only: low, medium, high
}

// Provider completes a conversation and returns the reply text.
type Provider interface {
	Name() string
	Complete(ctx context.Context, req Request) (string, error)
}

// ---- Claude ----

// Claude calls the Claude API. Credentials come from the environment
// (ANTHROPIC_API_KEY, or a profile from `ant auth login`).
type Claude struct {
	client anthropic.Client
	model  string
}

// NewClaude creates a Claude provider; an empty model means claude-opus-5-5.
func NewClaude(model, apiKey string) *Claude {
	if model == "" {
		model = "claude-opus-5-5"
	}
	var opts []option.RequestOption
	if apiKey != "" {
		opts = append(opts, option.WithAPIKey(apiKey))
	}
	return &Claude{client: anthropic.NewClient(opts...), model: model}
}

func (c *Claude) Name() string { return "claude:" + c.model }

func (c *Claude) Complete(ctx context.Context, req Request) (string, error) {
	msgs := make([]anthropic.BetaMessageParam, 0, len(req.Messages))
	for _, m := range req.Messages {
		block := anthropic.NewBetaTextBlock(m.Content)
		if m.Role == "assistant" {
			msgs = append(msgs, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: []anthropic.BetaContentBlockParamUnion{block}}})
		} else {
			msgs = append(msgs, anthropic.NewBetaUserMessage(block))
		}
	}

	params := anthropic.BetaMessageNewParams{
		Model:     c.model,
		MaxTokens: 64000,
		// The system prompt (reference + device list) is the same across a
		// generate/retry sequence, so cache it.
		System: []anthropic.BetaTextBlockParam{{
			Text:         req.System,
			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		}},
		Messages: msgs,
		Thinking: anthropic.BetaThinkingConfigParamUnion{OfAdaptive: &anthropic.BetaThinkingConfigAdaptiveParam{}},
		// Re-serve a safety-classifier decline on the recommended fallback model.
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
		Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
	}
	if req.Effort != "" {
		params.OutputConfig.Effort = anthropic.BetaOutputConfigEffort(req.Effort)
	}
	if req.Schema != nil {
		params.OutputConfig.Format = anthropic.BetaJSONOutputFormatParam{Schema: req.Schema}
	}

	stream := c.client.Beta.Messages.NewStreaming(ctx, params)
	msg := anthropic.BetaMessage{}
	for stream.Next() {
		if err := msg.Accumulate(stream.Current()); err != nil {
			return "", err
		}
	}
	if err := stream.Err(); err != nil {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			switch apiErr.StatusCode {
			case http.StatusUnauthorized:
				return "", fmt.Errorf("Claude API: not authenticated (run `ant auth login` or set ANTHROPIC_API_KEY): %w", err)
			case http.StatusTooManyRequests:
				return "", fmt.Errorf("Claude API: rate limited, try again later: %w", err)
			}
		}
		return "", fmt.Errorf("Claude API: %w", err)
	}

	switch msg.StopReason {
	case anthropic.BetaStopReasonRefusal:
		return "", errors.New("Claude declined this request")
	case anthropic.BetaStopReasonMaxTokens:
		return "", errors.New("reply was cut off (max tokens)")
	}
	var out strings.Builder
	for _, block := range msg.Content {
		if t, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			out.WriteString(t.Text)
		}
	}
	return out.String(), nil
}

// ---- local, OpenAI-compatible ----

// Local calls an OpenAI-compatible chat completions endpoint, e.g.
// http://localhost:11434/v1 (Ollama) or http://localhost:8080/v1 (llama.cpp).
type Local struct {
	baseURL string
	model   string
	apiKey  string
	http    *http.Client
}

// NewLocal creates a provider for an OpenAI-compatible server.
func NewLocal(baseURL, model, apiKey string) *Local {
	return &Local{
		baseURL: strings.TrimRight(baseURL, "/"),
		model:   model,
		apiKey:  apiKey,
		http:    &http.Client{Timeout: 10 * time.Minute},
	}
}

func (l *Local) Name() string { return "local:" + l.model }

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (l *Local) Complete(ctx context.Context, req Request) (string, error) {
	msgs := []chatMessage{{Role: "system", Content: req.System}}
	for _, m := range req.Messages {
		msgs = append(msgs, chatMessage{Role: m.Role, Content: m.Content})
	}
	body := map[string]any{
		"model":       l.model,
		"messages":    msgs,
		"stream":      false,
		"temperature": 0.2,
	}
	if req.Schema != nil {
		body["response_format"] = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   "response",
				"strict": true,
				"schema": req.Schema,
			},
		}
	}
	data, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, l.baseURL+"/chat/completions", bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if l.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+l.apiKey)
	}

	resp, err := l.http.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("local model at %s: %w", l.baseURL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("local model: %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}

	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("local model: bad response: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", errors.New("local model returned no choices")
	}
	if out.Choices[0].FinishReason == "length" {
		return "", errors.New("reply was cut off (max tokens)")
	}
	return out.Choices[0].Message.Content, nil
}

// extractJSON returns the JSON object in text, tolerating code fences and
// surrounding prose (local models do not always follow response_format).
func extractJSON(text string) string {
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end < start {
		return text
	}
	return text[start : end+1]
}
