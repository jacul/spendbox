package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"spendbox/internal/config"
	"spendbox/internal/pdf"
)

// Client is a zero-dependency OpenAI-compatible HTTP client (Ollama, llama-server, mlx-lm).
type Client struct {
	cfg        config.LLMConfig
	httpClient *http.Client
	endpoint   string
}

// NewClient constructs a local LLM client from config.
func NewClient(cfg config.LLMConfig) *Client {
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	endpoint := base
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		if strings.HasSuffix(endpoint, "/v1") {
			endpoint += "/chat/completions"
		} else {
			endpoint += "/v1/chat/completions"
		}
	}
	return &Client{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: timeout,
		},
		endpoint: endpoint,
	}
}

// Config returns the client's LLMConfig.
func (c *Client) Config() config.LLMConfig {
	return c.cfg
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model           string         `json:"model"`
	Messages        []chatMessage  `json:"messages"`
	Temperature     float64        `json:"temperature"`
	MaxTokens       int            `json:"max_tokens,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
	ResponseFormat  map[string]any `json:"response_format,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// ChatJSON calls the OpenAI-compatible /v1/chat/completions endpoint with structured JSON output
// and decodes the response into dst. Transient transport/5xx outages wrap pdf.ErrParserUnavailable.
func (c *Client) ChatJSON(ctx context.Context, systemPrompt, userPrompt, schemaName string, schema map[string]any, think bool, dst any) error {
	if !c.cfg.Enabled() {
		return fmt.Errorf("%w: llm base_url or model not configured", pdf.ErrParserUnavailable)
	}

	reasoning := "none"
	if think {
		reasoning = "medium"
	}

	var respFmt map[string]any
	if schema != nil {
		respFmt = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   schemaName,
				"strict": true,
				"schema": schema,
			},
		}
	} else {
		respFmt = map[string]any{"type": "json_object"}
	}

	maxTok := 4096
	switch schemaName {
	case "statement_metadata":
		maxTok = 512
	case "merchant_classification":
		maxTok = 1536
	case "parser_profile_synthesis":
		maxTok = 2048
	}
	if think {
		maxTok += 2048
	}

	reqBody := chatRequest{
		Model: c.cfg.Model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Temperature:     0,
		MaxTokens:       maxTok,
		ReasoningEffort: reasoning,
		ResponseFormat:  respFmt,
	}

	content, statusCode, err := c.doChat(ctx, reqBody)
	// Fallback for servers that reject json_schema or reasoning_effort with HTTP 400.
	if err != nil && statusCode == http.StatusBadRequest && schema != nil {
		reqBody.ResponseFormat = map[string]any{"type": "json_object"}
		reqBody.ReasoningEffort = ""
		content, _, err = c.doChat(ctx, reqBody)
	}
	if err != nil {
		return err
	}

	cleaned := extractJSONPayload(content)
	if err := json.Unmarshal([]byte(cleaned), dst); err != nil {
		// Never echo response content: it contains extracted transactions (merchants, amounts),
		// and this error ends up in journald and NeedsReview reasons.
		return fmt.Errorf("decode llm JSON (%d bytes): %w", len(cleaned), err)
	}
	return nil
}

func (c *Client) doChat(ctx context.Context, body chatRequest) (string, int, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return "", 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(raw))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := c.apiKey(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if isUnavailableErr(err) {
			return "", 0, fmt.Errorf("%w: %v", pdf.ErrParserUnavailable, err)
		}
		return "", 0, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		return "", resp.StatusCode, fmt.Errorf("%w: read response: %v", pdf.ErrParserUnavailable, err)
	}

	if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout {
		return "", resp.StatusCode, fmt.Errorf("%w: HTTP %d: %s", pdf.ErrParserUnavailable, resp.StatusCode, truncate(string(respBytes), 200))
	}
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, fmt.Errorf("llm HTTP %d: %s", resp.StatusCode, truncate(string(respBytes), 240))
	}

	var cr chatResponse
	if err := json.Unmarshal(respBytes, &cr); err != nil {
		return "", resp.StatusCode, fmt.Errorf("parse chat response: %w", err)
	}
	if cr.Error != nil && cr.Error.Message != "" {
		return "", resp.StatusCode, fmt.Errorf("llm error: %s", cr.Error.Message)
	}
	if len(cr.Choices) == 0 {
		return "", resp.StatusCode, fmt.Errorf("llm returned zero choices")
	}
	return cr.Choices[0].Message.Content, resp.StatusCode, nil
}

func (c *Client) apiKey() string {
	if c.cfg.APIKeyEnv == "" {
		return ""
	}
	return strings.TrimSpace(os.Getenv(c.cfg.APIKeyEnv))
}

func isUnavailableErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{"connection refused", "no such host", "network is unreachable", "host is down", "i/o timeout", "eof"} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

var thinkTagRe = regexp.MustCompile(`(?is)<think>.*?</think>`)

func extractJSONPayload(s string) string {
	s = thinkTagRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if idx := strings.Index(s, "\n"); idx != -1 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end != -1 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	startObj := strings.IndexByte(s, '{')
	endObj := strings.LastIndexByte(s, '}')
	if startObj != -1 && endObj > startObj {
		return strings.TrimSpace(s[startObj : endObj+1])
	}
	return s
}

func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
