// Package model is a minimal non-streaming Messages API client with retries.
package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"time"
)

const (
	MaxRetries       = 5
	defaultMaxTokens = 4096
)

// Block is one content block; which fields are set depends on Type
// (text, tool_use, tool_result).
type Block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

type Message struct {
	Role    string  `json:"role"`
	Content []Block `json:"content"`
}

func UserText(text string) Message {
	return Message{Role: "user", Content: []Block{{Type: "text", Text: text}}}
}

type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type Request struct {
	Model     string    `json:"model"`
	System    string    `json:"system,omitempty"`
	MaxTokens int       `json:"max_tokens"`
	Messages  []Message `json:"messages"`
	Tools     []ToolDef `json:"tools,omitempty"`
}

type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type Response struct {
	ID         string  `json:"id"`
	Content    []Block `json:"content"`
	StopReason string  `json:"stop_reason"`
	Usage      Usage   `json:"usage"`
}

func (r Response) ToolUses() []Block {
	var out []Block
	for _, b := range r.Content {
		if b.Type == "tool_use" {
			out = append(out, b)
		}
	}
	return out
}

// Client calls POST {BaseURL}/v1/messages. Zero backoffs mean 200 ms / 5 s.
type Client struct {
	BaseURL     string
	APIKey      string
	Model       string
	HTTP        *http.Client
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
}

type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("messages api: HTTP %d: %s", e.Status, e.Message)
}

func retryable(err error) bool {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Status == 429 || se.Status >= 500
	}
	return true // network error
}

// Create sends the request, retrying 429/5xx/network errors MaxRetries times
// with full-jitter exponential backoff.
func (c *Client) Create(ctx context.Context, req Request) (Response, error) {
	if req.Model == "" {
		req.Model = c.Model
	}
	if req.MaxTokens == 0 {
		req.MaxTokens = defaultMaxTokens
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}
	base, maxB := c.BaseBackoff, c.MaxBackoff
	if base == 0 {
		base = 200 * time.Millisecond
	}
	if maxB == 0 {
		maxB = 5 * time.Second
	}
	for attempt := 0; ; attempt++ {
		resp, err := c.once(ctx, body)
		if err == nil || !retryable(err) || attempt == MaxRetries || ctx.Err() != nil {
			return resp, err
		}
		ceil := min(maxB, base<<attempt)
		select {
		case <-time.After(rand.N(ceil) + time.Nanosecond):
		case <-ctx.Done():
			return Response{}, ctx.Err()
		}
	}
}

func (c *Client) once(ctx context.Context, body []byte) (Response, error) {
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return Response{}, err
	}
	hr.Header.Set("content-type", "application/json")
	hr.Header.Set("x-api-key", c.APIKey)
	hr.Header.Set("anthropic-version", "2023-06-01")
	httpc := c.HTTP
	if httpc == nil {
		httpc = http.DefaultClient
	}
	res, err := httpc.Do(hr)
	if err != nil {
		return Response{}, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return Response{}, err
	}
	if res.StatusCode != http.StatusOK {
		var env struct {
			Error struct{ Message string } `json:"error"`
		}
		_ = json.Unmarshal(data, &env)
		msg := env.Error.Message
		if msg == "" {
			msg = http.StatusText(res.StatusCode)
		}
		return Response{}, &StatusError{Status: res.StatusCode, Message: msg}
	}
	var out Response
	if err := json.Unmarshal(data, &out); err != nil {
		return Response{}, fmt.Errorf("messages api: decode response: %w", err)
	}
	return out, nil
}
