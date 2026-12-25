package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/egress"
)

// ErrToolsUnsupported reports that the configured provider or model cannot
// use tools. Callers show a clean "choose another model" message.
var ErrToolsUnsupported = errors.New("this model can't use tools")

// ToolDef is one tool offered to a model.
type ToolDef struct {
	Name        string
	Description string
	InputSchema json.RawMessage // JSON Schema object
}

// ToolCall is one model-requested tool call.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
	// Signature is an opaque provider token that must return with the call
	// when the conversation is replayed (Gemini 3 thoughtSignature).
	Signature string
}

// ToolResult is one tool outcome fed back to the model.
type ToolResult struct {
	ToolCallID string
	Name       string
	Content    string
	IsError    bool
	// Ref is a number the caller knows the result by. It is not sent.
	Ref int
}

// StreamMessage is a tool-capable chat message. Role is system, user,
// assistant or tool. Assistant messages may carry ToolCalls; tool messages
// carry ToolResults.
type StreamMessage struct {
	Role        string
	Content     string
	ToolCalls   []ToolCall
	ToolResults []ToolResult
}

// ToolRequest is one streaming tool-calling request.
type ToolRequest struct {
	System      string
	Messages    []StreamMessage
	Tools       []ToolDef
	Temperature float64
	// MaxTokens is the largest reply to ask for; zero is what the model gives.
	MaxTokens int
	// AnswerLeft is what is left of the owner's limit for an answer that takes
	// several requests (Client.AnswerLimit). Zero is all of it.
	AnswerLeft int
	// ToolChoice is empty for automatic selection, "required",
	// ToolChoiceNone, or a tool name.
	ToolChoice string
	// lowEffort asks a thinking model to think less.
	lowEffort bool
}

// ToolChoiceNone asks for an answer in words. The tools are still sent, since
// some services want them for the calls in the history.
const ToolChoiceNone = "none"

// EventKind classifies stream events.
type EventKind string

const (
	EventTextDelta     EventKind = "text-delta"
	EventToolCallStart EventKind = "tool-call-start"
	EventToolCallDelta EventKind = "tool-call-delta"
	EventToolCall      EventKind = "tool-call"
	// EventToolCallDropped ends a call that was cut off and not made again.
	EventToolCallDropped EventKind = "tool-call-dropped"
	EventUsage           EventKind = "usage"
	EventDone            EventKind = "done"
	EventError           EventKind = "error"
)

// Event is one streamed model output unit.
type Event struct {
	Kind              EventKind
	Text              string
	ToolCallID        string
	ToolName          string
	InputDelta        string
	Input             json.RawMessage
	InputTokens       int // Total input, including cache reads and writes.
	CachedInputTokens int // Input served from an existing cache.
	OutputTokens      int
	FinishReason      string
	// Signature accompanies EventToolCall; see ToolCall.Signature.
	Signature string
	Err       error
}

// ProviderID returns the configured provider id.
func (c *Client) ProviderID() string {
	p, _ := c.config().Endpoint()
	return p.ID
}

// ModelName returns the configured model.
func (c *Client) ModelName() string { return c.config().Model }

// ToolsSupported reports whether tool calling can run, with a plain reason
// when it cannot.
func (c *Client) ToolsSupported() (bool, string) {
	cfg := c.config()
	if !cfg.Enabled {
		return false, "Language model is off."
	}
	p, base := cfg.Endpoint()
	if base == "" {
		return false, "No language model endpoint is configured."
	}
	if cfg.Model == "" {
		return false, "No model is chosen."
	}
	if !p.SupportsTools {
		return false, "This model can't use tools. Choose another model."
	}
	if !chatModel(cfg.Model) {
		return false, "This model can't use tools. Choose another model."
	}
	return true, ""
}

// toolMentionRe spots an error that is about tools or functions at all.
var toolMentionRe = regexp.MustCompile(`(?i)\b(tools?|functions?|function[-_ ]?calls?|tool_choice)\b`)

// toolUnsupportedRe spots the words providers use when a model or endpoint
// cannot take tools. Both this and toolMentionRe must match before a
// 400/404/422 becomes ErrToolsUnsupported; a generic 400 that merely names a
// tool (bad arguments, unknown tool name) keeps its own message.
var toolUnsupportedRe = regexp.MustCompile(`(?i)(not\s+(?:supported|available|allowed|permitted|enabled)|unsupport|does\s*n[o']?t\s+support|isn'?t\s+support|does\s*n[o']?t\s+(?:accept|allow|support)|is\s+not\s+supported|can'?t\s+(?:use|call|accept|handle)|no\s+(?:tools?|functions?)\b)`)

// isToolRefusal reports whether a provider error body clearly says tools or
// functions are unsupported by this model or endpoint.
func isToolRefusal(msg string) bool {
	return toolMentionRe.MatchString(msg) && toolUnsupportedRe.MatchString(msg)
}

func toolsRefusal(status int, body []byte) error {
	msg := providerMessage(body)
	if (status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusUnprocessableEntity) &&
		isToolRefusal(msg) {
		return fmt.Errorf("%w: %s", ErrToolsUnsupported, msg)
	}
	return &providerHTTPError{code: status, message: "llm stream: " + msg}
}

// refusesToolChoice reports a model that takes tools but not the order to use
// one.
func refusesToolChoice(err error) bool {
	return errors.Is(err, ErrToolsUnsupported) && strings.Contains(strings.ToLower(err.Error()), "tool_choice")
}

func refusesEffort(err error) bool {
	var refusal *providerHTTPError
	return errors.As(err, &refusal) && !refusal.late && refusal.code/100 == 4 &&
		(strings.Contains(strings.ToLower(refusal.message), "reasoning") || strings.Contains(strings.ToLower(refusal.message), "effort"))
}

// lateRefusal is toolsRefusal for an error event inside a stream.
func lateRefusal(body []byte) error {
	err := toolsRefusal(http.StatusBadRequest, body)
	var refusal *providerHTTPError
	if errors.As(err, &refusal) {
		refusal.late = true
	}
	return err
}

// normalizeToolRequest collects system instructions before provider encoding.
func normalizeToolRequest(req ToolRequest) ToolRequest {
	for i, message := range req.Messages {
		if message.Role != "system" {
			continue
		}
		var system strings.Builder
		system.WriteString(req.System)
		messages := append([]StreamMessage(nil), req.Messages[:i]...)
		for _, message := range req.Messages[i:] {
			if message.Role != "system" {
				messages = append(messages, message)
			} else if message.Content != "" {
				if system.Len() > 0 {
					system.WriteString("\n\n")
				}
				system.WriteString(message.Content)
			}
		}
		req.System, req.Messages = system.String(), messages
		break
	}
	if req.MaxTokens < 0 {
		req.MaxTokens = 0
	}
	return req
}

// StreamTools streams a tool-calling chat. The channel closes after a done
// or error event.
func (c *Client) StreamTools(ctx context.Context, req ToolRequest) (<-chan Event, error) {
	cfg := c.config()
	if cfg.BuiltIn {
		ctx = egress.WithOperatorCredential(ctx)
	}
	if ok, reason := c.ToolsSupported(); !ok {
		if !cfg.Enabled || cfg.Model == "" {
			return nil, fmt.Errorf("llm stream: %s", reason)
		}
		return nil, fmt.Errorf("%w: %s", ErrToolsUnsupported, reason)
	}
	p, base := cfg.Endpoint()
	req = normalizeToolRequest(req)
	if req.AnswerLeft > 0 {
		cfg.AnswerTokens = ownerLimit(cfg, req.AnswerLeft)
	}
	generation := c.health.begin(cfg)
	out := make(chan Event, 32)
	go func() {
		defer close(out)
		finish := ""
		send := func(req ToolRequest, out chan<- Event) (err error) {
			switch {
			// api.openai.com's reasoning models take function tools only on the
			// Responses API (/v1/responses); OpenAI-compatible servers (including
			// OpenRouter, Groq and custom endpoints) stay on chat/completions.
			case p.ID == "openai":
				finish, err = c.streamOpenAIResponses(ctx, base, cfg, req, out)
			case p.API == config.LLMAPIAnthropic:
				err = c.streamAnthropic(ctx, base, cfg, req, out)
			case p.API == config.LLMAPIGoogle:
				err = c.streamGemini(ctx, base, cfg, req, out)
			default:
				err = c.streamOpenAI(ctx, base, cfg, req, out)
			}
			return err
		}
		reply, original := &longReply{}, req
		err := errTruncated
		for errors.Is(err, errTruncated) {
			input := estimateTokens(req)
			req.MaxTokens = c.replyBudget(cfg, req.MaxTokens, input)
			err = reply.stream(ctx, out, func(out chan<- Event) error {
				return c.sendAccepted(ctx, cfg, &req, input, func(req ToolRequest) error { return send(req, out) })
			})
			if !errors.Is(err, errTruncated) || ctx.Err() != nil {
				break
			}
			more, stop := c.goOn(cfg, reply, original, &req)
			if !more {
				err = stop
				finish = "stop"
				break
			}
			c.log.Debug("model reply goes on after its length limit", "model", cfg.Model, "budget", req.MaxTokens)
		}
		for _, call := range reply.dropped {
			call.Kind = EventToolCallDropped
			sendEvent(ctx, out, call)
		}
		healthErr := err
		if errors.Is(err, ErrAnswerLimit) {
			healthErr = nil // the owner's wish, no fault of the service
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			healthErr = ctxErr
			if err != nil {
				err = ctxErr
			}
		}
		c.health.finish(generation, healthErr)
		if err != nil {
			sendEvent(ctx, out, Event{Kind: EventError, Err: err})
			return
		}
		sendEvent(ctx, out, Event{Kind: EventDone, FinishReason: finish})
	}()
	return out, nil
}

// sendAccepted sends a request and repeats it as long as the service refuses
// something Ether can do without. Refusals come before the reply begins.
func (c *Client) sendAccepted(ctx context.Context, cfg config.LLM, req *ToolRequest, input int, send func(ToolRequest) error) error {
	lasting := false
	for {
		err := send(*req)
		if ctx.Err() != nil {
			return err
		}
		if req.ToolChoice != "" && refusesToolChoice(err) {
			// Newer models choose for themselves; the messages say what is
			// expected of them.
			req.ToolChoice = ""
			continue
		}
		if req.lowEffort && refusesEffort(err) {
			req.lowEffort = false
			continue
		}
		if c.refusesBudgetName(cfg, err) {
			continue
		}
		budget, stays, smaller := c.refused(cfg, req.MaxTokens, input, err)
		if !smaller {
			if lasting && replyBegan(err) {
				c.accepted(cfg, req.MaxTokens)
			}
			return c.questionTooLong(cfg, err)
		}
		req.MaxTokens, lasting = budget, stays
	}
}

// replyBegan reports whether the service took the request, however the reply
// ended.
func replyBegan(err error) bool {
	return err == nil || errors.Is(err, errTruncated) || errors.Is(err, errStreamInterrupted)
}

func sendEvent(ctx context.Context, out chan<- Event, ev Event) bool {
	select {
	case out <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

// ErrNoConnection reports that the model's service cannot be reached or that
// its connection broke off.
var ErrNoConnection = errors.New("no connection to the language model")

// openStream POSTs and returns the SSE body, mapping tool refusals. A model may
// think in silence for as long as it needs: only ctx ends the wait, or the
// network when nobody is at the other end any more (streamTransport).
func (c *Client) openStream(ctx context.Context, url string, h http.Header, body any) (io.ReadCloser, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header = h.Clone()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	streaming := *c.http
	streaming.Timeout = 0
	resp, err := streaming.Do(req)
	if err != nil {
		return nil, noConnection(ctx, err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, toolsRefusal(resp.StatusCode, raw)
	}
	return &streamBody{ReadCloser: resp.Body, ctx: ctx}, nil
}

func noConnection(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %w", ErrNoConnection, err)
}

type streamBody struct {
	io.ReadCloser
	ctx context.Context
}

func (b *streamBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		err = noConnection(b.ctx, err)
	}
	return n, err
}

// scanSSE dispatches each data frame and reports whether it saw [DONE].
func scanSSE(ctx context.Context, r io.Reader, fn func([]byte) bool) (bool, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var data strings.Builder
	done := false
	flush := func() bool {
		if data.Len() == 0 {
			return true
		}
		payload := data.String()
		data.Reset()
		if strings.TrimSpace(payload) == "[DONE]" {
			done = true
			return false
		}
		return fn([]byte(payload))
	}
	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		case line == "":
			if !flush() {
				return done, nil
			}
		}
	}
	if err := sc.Err(); err != nil {
		return false, err
	}
	flush()
	return done, nil
}

func schemaOrEmpty(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return raw
}

// --- OpenAI and OpenAI-compatible ---

type oaiTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type oaiMsg struct {
	Role       string `json:"role"`
	Content    string `json:"content,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls,omitempty"`
}

func (c *Client) streamOpenAI(ctx context.Context, base string, cfg config.LLM, req ToolRequest, out chan<- Event) error {
	msgs := make([]oaiMsg, 0, len(req.Messages)+1)
	if req.System != "" {
		msgs = append(msgs, oaiMsg{Role: "system", Content: req.System})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case "tool":
			for _, r := range m.ToolResults {
				msgs = append(msgs, oaiMsg{Role: "tool", ToolCallID: r.ToolCallID, Content: r.Content})
			}
		case "assistant":
			om := oaiMsg{Role: "assistant", Content: m.Content}
			for _, tc := range m.ToolCalls {
				var call struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				}
				call.ID, call.Type = tc.ID, "function"
				call.Function.Name = tc.Name
				call.Function.Arguments = string(schemaOrEmptyInput(tc.Input))
				om.ToolCalls = append(om.ToolCalls, call)
			}
			msgs = append(msgs, om)
		default:
			msgs = append(msgs, oaiMsg{Role: m.Role, Content: m.Content})
		}
	}
	tools := make([]oaiTool, 0, len(req.Tools))
	for _, t := range req.Tools {
		var ot oaiTool
		ot.Type = "function"
		ot.Function.Name, ot.Function.Description = t.Name, t.Description
		ot.Function.Parameters = schemaOrEmpty(t.InputSchema)
		tools = append(tools, ot)
	}
	body := map[string]any{
		"model": cfg.Model, "messages": msgs, "stream": true,
		"stream_options": map[string]any{"include_usage": true},
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if req.ToolChoice != "" {
		choice := any(req.ToolChoice)
		if req.ToolChoice != "required" && req.ToolChoice != ToolChoiceNone {
			choice = map[string]any{"type": "function", "function": map[string]any{"name": req.ToolChoice}}
		}
		body["tool_choice"] = choice
	}
	if req.Temperature != 0 {
		body["temperature"] = req.Temperature
	}
	body[c.budgetName(cfg)] = req.MaxTokens
	if p, _ := cfg.Endpoint(); req.lowEffort && p.ID == "openrouter" {
		body["reasoning"] = chatReasoning{Effort: "low"}
	} else if _, effort := themedRowsBudget(p, cfg.Model); req.lowEffort && effort != "" {
		body["reasoning_effort"] = effort
	}
	rc, err := c.openStream(ctx, base+"/chat/completions", openAIHeaders(cfg.APIKey), body)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "stream_options") {
		// Some OpenAI-compatible servers reject stream_options; retry without.
		delete(body, "stream_options")
		rc, err = c.openStream(ctx, base+"/chat/completions", openAIHeaders(cfg.APIKey), body)
	}
	if err != nil {
		return err
	}
	defer rc.Close()
	stream := toolStream{ctx: ctx, out: out}
	done, err := scanSSE(ctx, rc, func(data []byte) bool {
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens         int `json:"prompt_tokens"`
				CompletionTokens     int `json:"completion_tokens"`
				PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
				PromptTokensDetails  struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &chunk) != nil {
			return true
		}
		if chunk.Error != nil {
			stream.err = lateRefusal(data)
			return false
		}
		if chunk.Usage != nil {
			u := chunk.Usage
			sendEvent(ctx, out, Event{Kind: EventUsage, InputTokens: u.PromptTokens, CachedInputTokens: max(u.PromptTokensDetails.CachedTokens, u.PromptCacheHitTokens), OutputTokens: u.CompletionTokens})
		}
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != "" {
				sendEvent(ctx, out, Event{Kind: EventTextDelta, Text: ch.Delta.Content})
			}
			for _, d := range ch.Delta.ToolCalls {
				stream.input(stream.call(d.Index), d.ID, d.Function.Name, d.Function.Arguments)
			}
			stream.finishReason(ch.FinishReason)
			if stream.err != nil && !errors.Is(stream.err, errTruncated) {
				return false
			}
		}
		return true // a cut-off reply still reports its tokens
	})
	// Compatible servers may use [DONE] without a choice finish reason.
	stream.done = stream.done || done
	return stream.finish(err)
}

func schemaOrEmptyInput(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	return raw
}

// --- OpenAI Responses API (api.openai.com) ---
//
// OpenAI's newer reasoning models accept function tools (with reasoning)
// only on /v1/responses, and reject max_tokens and non-default
// temperatures there. Ether mirrors appkit-ai (Vercel AI SDK), whose OpenAI
// provider speaks the Responses API. It returns the finish reason the
// chat/completions path would report: "tool-calls" when a function call was
// emitted, else "stop".

type oaiResponsesInput struct {
	Type      string `json:"type"`
	Role      string `json:"role,omitempty"`
	Content   string `json:"content,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Output    string `json:"output,omitempty"`
}

type oaiResponsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	// Keep optional builder fields optional rather than provider-normalizing them.
	Strict bool `json:"strict"`
}

func (c *Client) streamOpenAIResponses(ctx context.Context, base string, cfg config.LLM, req ToolRequest, out chan<- Event) (string, error) {
	input := make([]oaiResponsesInput, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch m.Role {
		case "tool":
			for _, r := range m.ToolResults {
				input = append(input, oaiResponsesInput{Type: "function_call_output", CallID: r.ToolCallID, Output: r.Content})
			}
		case "assistant":
			if m.Content != "" {
				input = append(input, oaiResponsesInput{Type: "message", Role: "assistant", Content: m.Content})
			}
			for _, tc := range m.ToolCalls {
				input = append(input, oaiResponsesInput{Type: "function_call", CallID: tc.ID, Name: tc.Name, Arguments: string(schemaOrEmptyInput(tc.Input))})
			}
		default:
			input = append(input, oaiResponsesInput{Type: "message", Role: m.Role, Content: m.Content})
		}
	}
	tools := make([]oaiResponsesTool, 0, len(req.Tools))
	for _, t := range req.Tools {
		tools = append(tools, oaiResponsesTool{Type: "function", Name: t.Name, Description: t.Description, Parameters: schemaOrEmpty(t.InputSchema)})
	}
	body := map[string]any{"model": cfg.Model, "input": input, "stream": true, "store": false}
	if req.System != "" {
		body["instructions"] = req.System
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if req.ToolChoice != "" {
		choice := any(req.ToolChoice)
		if req.ToolChoice != "required" && req.ToolChoice != ToolChoiceNone {
			choice = map[string]any{"type": "function", "name": req.ToolChoice}
		}
		body["tool_choice"] = choice
	}
	body["max_output_tokens"] = req.MaxTokens
	if req.lowEffort {
		body["reasoning"] = chatReasoning{Effort: "low"}
	}
	rc, err := c.openStream(ctx, base+"/responses", openAIHeaders(cfg.APIKey), body)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	stream := toolStream{ctx: ctx, out: out}
	type outputItem struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	finalItem := func(index int, item outputItem) {
		if item.Type == "function_call" {
			call := stream.call(index)
			if item.ID != "" {
				call.fallbackID = item.ID
			}
			stream.input(call, item.CallID, item.Name, "")
			stream.err = call.setSnapshot(item.Arguments)
		}
	}
	_, err = scanSSE(ctx, rc, func(data []byte) bool {
		var ev struct {
			Type        string     `json:"type"`
			Delta       string     `json:"delta"`
			Arguments   string     `json:"arguments"`
			ItemID      string     `json:"item_id"`
			Item        outputItem `json:"item"`
			OutputIndex int        `json:"output_index"`
			Response    struct {
				Output            []outputItem `json:"output"`
				IncompleteDetails struct {
					Reason string `json:"reason"`
				} `json:"incomplete_details"`
				Usage *struct {
					InputTokens        int `json:"input_tokens"`
					OutputTokens       int `json:"output_tokens"`
					InputTokensDetails struct {
						CachedTokens int `json:"cached_tokens"`
					} `json:"input_tokens_details"`
				} `json:"usage"`
				Error *struct {
					Message string `json:"message"`
				} `json:"error"`
			} `json:"response"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &ev) != nil {
			return true
		}
		switch ev.Type {
		case "response.output_text.delta":
			if ev.Delta != "" {
				sendEvent(ctx, out, Event{Kind: EventTextDelta, Text: ev.Delta})
			}
		case "response.output_item.added":
			if ev.Item.Type == "function_call" {
				call := stream.call(ev.OutputIndex)
				call.fallbackID, call.initial = ev.Item.ID, ev.Item.Arguments
				stream.input(call, ev.Item.CallID, ev.Item.Name, "")
			}
		case "response.function_call_arguments.delta":
			call := stream.call(ev.OutputIndex)
			if ev.ItemID != "" {
				call.fallbackID = ev.ItemID
			}
			stream.input(call, "", "", ev.Delta)
		case "response.function_call_arguments.done":
			stream.err = stream.call(ev.OutputIndex).setSnapshot(ev.Arguments)
		case "response.output_item.done":
			finalItem(ev.OutputIndex, ev.Item)
		case "response.completed":
			for index, item := range ev.Response.Output {
				finalItem(index, item)
				if stream.err != nil {
					return false
				}
			}
			if u := ev.Response.Usage; u != nil && (u.InputTokens > 0 || u.OutputTokens > 0) {
				stream.emit(Event{Kind: EventUsage, InputTokens: u.InputTokens, CachedInputTokens: u.InputTokensDetails.CachedTokens, OutputTokens: u.OutputTokens})
			}
			stream.done = true
			return false
		case "response.incomplete":
			if u := ev.Response.Usage; u != nil {
				stream.emit(Event{Kind: EventUsage, InputTokens: u.InputTokens, CachedInputTokens: u.InputTokensDetails.CachedTokens, OutputTokens: u.OutputTokens})
			}
			stream.err = errStreamIncomplete
			if streamTokenLimit(ev.Response.IncompleteDetails.Reason) {
				stream.err = errTruncated
			}
			return false
		case "response.failed", "error":
			msg := data
			if ev.Error != nil && ev.Error.Message != "" {
				msg = []byte(ev.Error.Message)
			} else if ev.Response.Error != nil && ev.Response.Error.Message != "" {
				msg = []byte(ev.Response.Error.Message)
			}
			// StreamTools reports the returned error as the one EventError.
			stream.err = lateRefusal(msg)
		}
		return stream.err == nil
	})
	if err := stream.finish(err); err != nil {
		return "", err
	}
	if len(stream.order) > 0 {
		return "tool-calls", nil
	}
	return "stop", nil
}

// --- Anthropic Messages ---

func (c *Client) streamAnthropic(ctx context.Context, base string, cfg config.LLM, req ToolRequest, out chan<- Event) error {
	type block struct {
		Type      string          `json:"type"`
		Text      string          `json:"text,omitempty"`
		ID        string          `json:"id,omitempty"`
		Name      string          `json:"name,omitempty"`
		Input     json.RawMessage `json:"input,omitempty"`
		ToolUseID string          `json:"tool_use_id,omitempty"`
		Content   string          `json:"content,omitempty"`
		IsError   bool            `json:"is_error,omitempty"`
	}
	type msg struct {
		Role    string  `json:"role"`
		Content []block `json:"content"`
	}
	msgs := []msg{}
	for _, m := range req.Messages {
		switch m.Role {
		case "tool":
			blocks := []block{}
			for _, r := range m.ToolResults {
				blocks = append(blocks, block{Type: "tool_result", ToolUseID: r.ToolCallID, Content: r.Content, IsError: r.IsError})
			}
			msgs = append(msgs, msg{Role: "user", Content: blocks})
		case "assistant":
			blocks := []block{}
			if m.Content != "" {
				blocks = append(blocks, block{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				blocks = append(blocks, block{Type: "tool_use", ID: tc.ID, Name: tc.Name, Input: schemaOrEmptyInput(tc.Input)})
			}
			msgs = append(msgs, msg{Role: "assistant", Content: blocks})
		default:
			msgs = append(msgs, msg{Role: "user", Content: []block{{Type: "text", Text: m.Content}}})
		}
	}
	tools := []map[string]any{}
	for _, t := range req.Tools {
		tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "input_schema": schemaOrEmpty(t.InputSchema)})
	}
	body := map[string]any{"model": cfg.Model, "max_tokens": req.MaxTokens, "stream": true, "messages": msgs}
	if p, _ := cfg.Endpoint(); req.lowEffort {
		if _, effort := themedRowsBudget(p, cfg.Model); effort != "" {
			body["output_config"] = anthropicOutputConfig{Effort: effort}
		}
	}
	if req.System != "" {
		body["system"] = req.System
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if req.ToolChoice != "" {
		choice := map[string]any{"type": "any"}
		switch req.ToolChoice {
		case "required":
		case ToolChoiceNone:
			choice = map[string]any{"type": "none"}
		default:
			choice = map[string]any{"type": "tool", "name": req.ToolChoice}
		}
		body["tool_choice"] = choice
	}
	rc, err := c.openStream(ctx, base+"/messages", anthropicHeaders(cfg.APIKey), body)
	if err != nil {
		return err
	}
	defer rc.Close()
	stream := toolStream{ctx: ctx, out: out}
	_, err = scanSSE(ctx, rc, func(data []byte) bool {
		var ev struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message struct {
				Usage struct {
					InputTokens              int `json:"input_tokens"`
					OutputTokens             int `json:"output_tokens"`
					CacheReadInputTokens     int `json:"cache_read_input_tokens"`
					CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
			ContentBlock struct {
				Type  string          `json:"type"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			} `json:"content_block"`
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage struct {
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &ev) != nil {
			return true
		}
		switch ev.Type {
		case "error":
			if ev.Error != nil {
				stream.err = lateRefusal(data)
				return false
			}
		case "message_start":
			u := ev.Message.Usage
			input := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
			if input > 0 || u.OutputTokens > 0 {
				sendEvent(ctx, out, Event{Kind: EventUsage, InputTokens: input, CachedInputTokens: u.CacheReadInputTokens, OutputTokens: u.OutputTokens})
			}
		case "content_block_start":
			if ev.ContentBlock.Type == "tool_use" {
				call := stream.call(ev.Index)
				call.initial = string(ev.ContentBlock.Input)
				stream.input(call, ev.ContentBlock.ID, ev.ContentBlock.Name, "")
			}
		case "content_block_delta":
			if ev.Delta.Type == "text_delta" && ev.Delta.Text != "" {
				stream.emit(Event{Kind: EventTextDelta, Text: ev.Delta.Text})
			}
			if ev.Delta.Type == "input_json_delta" {
				stream.input(stream.call(ev.Index), "", "", ev.Delta.PartialJSON)
			}
		case "message_delta":
			if ev.Usage.OutputTokens > 0 {
				stream.emit(Event{Kind: EventUsage, OutputTokens: ev.Usage.OutputTokens})
			}
			if streamTokenLimit(ev.Delta.StopReason) {
				stream.err = errTruncated
				return false
			}
		case "message_stop":
			stream.done = true
			return false
		}
		return true
	})
	return stream.finish(err)
}

// --- Google Gemini (native) ---

func (c *Client) streamGemini(ctx context.Context, base string, cfg config.LLM, req ToolRequest, out chan<- Event) error {
	type part struct {
		Text             string `json:"text,omitempty"`
		FunctionCall     any    `json:"functionCall,omitempty"`
		FunctionResponse any    `json:"functionResponse,omitempty"`
		// Gemini 3 rejects a replayed function call without the signature it
		// was issued with ("Function call is missing a thought_signature").
		ThoughtSignature string `json:"thoughtSignature,omitempty"`
	}
	type content struct {
		Role  string `json:"role"`
		Parts []part `json:"parts"`
	}
	contents := []content{}
	for _, m := range req.Messages {
		switch m.Role {
		case "tool":
			parts := []part{}
			for _, r := range m.ToolResults {
				raw := json.RawMessage(strings.TrimSpace(r.Content))
				var parsed any = raw
				switch {
				case !json.Valid(raw):
					parsed = map[string]string{"content": r.Content}
				case raw[0] != '{':
					// Gemini functionResponse.response must be an object.
					parsed = map[string]json.RawMessage{"content": raw}
				}
				parts = append(parts, part{FunctionResponse: map[string]any{"name": r.Name, "response": parsed}})
			}
			contents = append(contents, content{Role: "user", Parts: parts})
		case "assistant":
			parts := []part{}
			if m.Content != "" {
				parts = append(parts, part{Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				args := schemaOrEmptyInput(tc.Input)
				if !json.Valid(args) {
					args = nil
				}
				parts = append(parts, part{FunctionCall: map[string]any{"name": tc.Name, "args": args}, ThoughtSignature: tc.Signature})
			}
			contents = append(contents, content{Role: "model", Parts: parts})
		default:
			contents = append(contents, content{Role: "user", Parts: []part{{Text: m.Content}}})
		}
	}
	decls := []map[string]any{}
	for _, t := range req.Tools {
		decl := map[string]any{"name": t.Name, "description": t.Description}
		if params := GeminiSchema(t.InputSchema); params != nil {
			decl["parameters"] = params
		}
		decls = append(decls, decl)
	}
	body := map[string]any{"contents": contents}
	if req.System != "" {
		body["systemInstruction"] = map[string]any{"parts": []map[string]any{{"text": req.System}}}
	}
	if len(decls) > 0 {
		body["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}
	if req.ToolChoice != "" {
		choice := map[string]any{"mode": "ANY"}
		switch req.ToolChoice {
		case "required":
		case ToolChoiceNone:
			choice["mode"] = "NONE"
		default:
			choice["allowedFunctionNames"] = []string{req.ToolChoice}
		}
		body["toolConfig"] = map[string]any{"functionCallingConfig": choice}
	}
	generation := map[string]any{"maxOutputTokens": req.MaxTokens}
	if req.Temperature != 0 {
		generation["temperature"] = req.Temperature
	}
	body["generationConfig"] = generation
	h := http.Header{}
	h.Set("x-goog-api-key", cfg.APIKey)
	url := fmt.Sprintf("%s/models/%s:streamGenerateContent?alt=sse", base, cfg.Model)
	rc, err := c.openStream(ctx, url, h, body)
	if err != nil {
		return err
	}
	defer rc.Close()
	stream := toolStream{ctx: ctx, out: out}
	_, err = scanSSE(ctx, rc, func(data []byte) bool {
		var chunk struct {
			Candidates []struct {
				FinishReason string `json:"finishReason"`
				Content      struct {
					Parts []struct {
						Text         string `json:"text"`
						FunctionCall *struct {
							Name string          `json:"name"`
							Args json.RawMessage `json:"args"`
						} `json:"functionCall"`
						ThoughtSignature string `json:"thoughtSignature"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
			UsageMetadata *struct {
				PromptTokenCount        int `json:"promptTokenCount"`
				CandidatesTokenCount    int `json:"candidatesTokenCount"`
				CachedContentTokenCount int `json:"cachedContentTokenCount"`
			} `json:"usageMetadata"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &chunk) != nil {
			return true
		}
		if chunk.Error != nil {
			stream.err = lateRefusal(data)
			return false
		}
		if chunk.UsageMetadata != nil {
			u := chunk.UsageMetadata
			sendEvent(ctx, out, Event{Kind: EventUsage, InputTokens: u.PromptTokenCount, CachedInputTokens: u.CachedContentTokenCount, OutputTokens: u.CandidatesTokenCount})
		}
		for _, cand := range chunk.Candidates {
			for _, p := range cand.Content.Parts {
				if p.Text != "" {
					sendEvent(ctx, out, Event{Kind: EventTextDelta, Text: p.Text})
				}
				if p.FunctionCall != nil {
					index := len(stream.order) + 1
					call := stream.call(index)
					call.signature = p.ThoughtSignature
					stream.input(call, madeUpCallID(index), p.FunctionCall.Name, string(schemaOrEmptyInput(p.FunctionCall.Args)))
				}
			}
			stream.finishReason(cand.FinishReason)
			if stream.err != nil {
				return false
			}
		}
		return true
	})
	return stream.finish(err)
}
