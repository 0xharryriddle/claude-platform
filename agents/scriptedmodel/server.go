package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
)

// Step is one scripted assistant response.
type Step struct {
	Content    []json.RawMessage `json:"content"`
	StopReason string            `json:"stop_reason"`
}

// LoadScript reads a JSON array of steps.
func LoadScript(path string) ([]Step, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var steps []Step
	return steps, json.Unmarshal(b, &steps)
}

type request struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role string `json:"role"`
	} `json:"messages"`
}

// NewServer answers POST /v1/messages in the Messages API format. The
// response is step N where N is the number of assistant messages already in
// the conversation, so a retried or replayed call gets the same answer.
func NewServer(steps []Step) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		var req request
		if err == nil {
			err = json.Unmarshal(raw, &req)
		}
		if err != nil || req.Stream {
			msg := "streaming is not supported by the scripted model"
			if err != nil {
				msg = "invalid request body"
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"type": "error",
				"error": map[string]string{"type": "invalid_request_error", "message": msg}})
			return
		}
		n := 0
		for _, m := range req.Messages {
			if m.Role == "assistant" {
				n++
			}
		}
		step := Step{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"script exhausted"}`)}, StopReason: "end_turn"}
		if n < len(steps) {
			step = steps[n]
		}
		out, _ := json.Marshal(step.Content)
		writeJSON(w, http.StatusOK, map[string]any{
			"id": fmt.Sprintf("msg_scripted_%d", n), "type": "message", "role": "assistant", "model": req.Model,
			"content": step.Content, "stop_reason": step.StopReason, "stop_sequence": nil,
			"usage": map[string]int{"input_tokens": len(raw) / 4, "output_tokens": len(out) / 4},
		})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
