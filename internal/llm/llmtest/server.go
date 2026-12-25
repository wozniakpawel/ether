// Package llmtest is a language model server for tests and for the lab. It
// speaks the OpenAI chat format, streams, counts tokens as four bytes each
// and behaves badly in the ways real models and services do.
package llmtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Model describes the behaviour. The zero value answers at once.
type Model struct {
	Name string
	// Think is how many tokens it thinks before the first word of a reply.
	Think int
	// Steps is how often it calls Tool before it answers. Input is the
	// tool's input for one step, from 0; nil sends {}.
	Steps int
	Tool  string
	Input func(step int) string
	// Before is what it says before each call.
	Before string
	// Answer is its whole answer.
	Answer string
	// LargestReply refuses a larger or missing reply budget with Refusal.
	LargestReply int
	Refusal      string
	// Context is how much it can hold. A question that does not fit is
	// refused, a reply ends where the context does.
	Context int
	// Secret keeps the context out of the model list.
	Secret bool
	// Silence is how long it says nothing before each reply.
	Silence time.Duration
}

// Request is what the server was asked.
type Request struct {
	Budget  int
	Tools   []string
	Tokens  int // of the question
	Results []string
}

// Server is an http.Handler for one model.
type Server struct {
	Model Model

	mu       sync.Mutex
	requests []Request
}

// Requests returns the chat requests so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

type message struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	ToolCalls []any  `json:"tool_calls"`
}

func refuse(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": text}})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m := s.Model
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		entry := map[string]any{"id": m.Name}
		if !m.Secret {
			entry["max_model_len"] = m.Context
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{entry}})
		return
	}
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
		http.NotFound(w, r)
		return
	}
	var body struct {
		MaxTokens           int       `json:"max_tokens"`
		MaxCompletionTokens int       `json:"max_completion_tokens"`
		Messages            []message `json:"messages"`
		Tools               []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	raw, err := io.ReadAll(r.Body)
	if err == nil {
		err = json.Unmarshal(raw, &body)
	}
	if err != nil {
		refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	asked := Request{Budget: body.MaxTokens + body.MaxCompletionTokens, Tokens: len(raw) / 4}
	offered := false
	for _, tool := range body.Tools {
		asked.Tools = append(asked.Tools, tool.Function.Name)
		offered = offered || tool.Function.Name == m.Tool
	}
	// Count this question's steps and find what it has written already.
	steps, written := 0, ""
	for _, msg := range body.Messages {
		switch msg.Role {
		case "tool":
			steps++
			asked.Results = append(asked.Results, msg.Content)
		case "assistant":
			// Between two parts there can be a second space.
			text := strings.ReplaceAll(msg.Content, "  ", " ")
			if len(msg.ToolCalls) == 0 && strings.HasPrefix(m.Answer, text) {
				written = text
			}
		}
	}
	s.mu.Lock()
	s.requests = append(s.requests, asked)
	s.mu.Unlock()

	budget := asked.Budget
	if m.LargestReply > 0 && (budget == 0 || budget > m.LargestReply) {
		refuse(w, http.StatusNotFound, m.Refusal)
		return
	}
	if m.Context > 0 {
		if asked.Tokens >= m.Context {
			refuse(w, http.StatusBadRequest, fmt.Sprintf("This model's maximum context length is %d tokens. However, your messages resulted in %d tokens.", m.Context, asked.Tokens))
			return
		}
		budget = min(budget, m.Context-asked.Tokens)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	flush()
	if m.Silence > 0 {
		select {
		case <-time.After(m.Silence):
		case <-r.Context().Done():
			return
		}
	}
	send := func(delta map[string]any, finish string) {
		choice := map[string]any{"index": 0, "delta": delta}
		if finish != "" {
			choice["finish_reason"] = finish
		}
		data, _ := json.Marshal(map[string]any{"choices": []any{choice}})
		fmt.Fprintf(w, "data: %s\n\n", data)
		flush()
	}
	end := func(used int) {
		data, _ := json.Marshal(map[string]any{"choices": []any{}, "usage": map[string]int{"prompt_tokens": asked.Tokens, "completion_tokens": used}})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
		flush()
	}
	for thought := 0; thought < min(m.Think, budget); thought += 1024 {
		send(map[string]any{"reasoning_content": "Let me look at this. "}, "")
	}
	left := budget - m.Think
	if left <= 0 {
		send(map[string]any{}, "length")
		end(budget)
		return
	}
	if steps < m.Steps && offered {
		input := "{}"
		if m.Input != nil {
			input = m.Input(steps)
		}
		call := func(id, name, args string) map[string]any {
			f := map[string]string{"arguments": args}
			c := map[string]any{"index": 0, "function": f}
			if name != "" {
				c["id"], c["type"], f["name"] = id, "function", name
			}
			return map[string]any{"tool_calls": []any{c}}
		}
		if m.Before != "" {
			send(map[string]any{"content": m.Before}, "")
		}
		send(call(fmt.Sprintf("call_%d_%d", steps, len(s.Requests())), m.Tool, ""), "")
		if len(input)/4 > left {
			send(call("", "", input[:left*4]), "")
			send(map[string]any{}, "length")
			end(budget)
			return
		}
		send(call("", "", input), "")
		send(map[string]any{}, "tool_calls")
		end(m.Think + len(input)/4)
		return
	}
	rest := strings.TrimPrefix(m.Answer, written)
	finish := "stop"
	if len(rest)/4 > left {
		rest, finish = rest[:left*4], "length"
	}
	const piece = 400
	for text := rest; text != ""; {
		n := min(piece, len(text))
		send(map[string]any{"content": text[:n]}, "")
		text = text[n:]
	}
	send(map[string]any{}, finish)
	end(m.Think + len(rest)/4)
}
