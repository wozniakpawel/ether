// Package llm is an optional multi-provider chat client (OpenAI, Anthropic,
// Gemini, OpenRouter, Ollama, LM Studio, any OpenAI-compatible server, …)
// used for natural-language recommendation rows:
// "more like this" for a title and themed rows from a user's history
// ("Slow-burn sci-fi with a twist"). The model only ever returns
// titles+years; they are resolved to catalogue items via core.Catalog, so
// hallucinated titles simply drop out. Everything is off unless
// config.LLM.Enabled, results are cached, and Home rows are served
// stale-or-omitted while a refresh runs in the background — the LLM never
// blocks a Home request.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// Message is one chat message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Client talks to the owner's chosen provider (config.LLMProviders).
type Client struct {
	cfg        config.LLM
	health     *HealthTracker
	http       *http.Client
	retryDelay func(int) time.Duration
	log        *slog.Logger
	mu         sync.RWMutex
	limits     limitBook
}

// ClientOptions build a Client from a config snapshot.
type ClientOptions struct {
	Config     config.LLM
	Health     *HealthTracker
	HTTPClient *http.Client
	Logger     *slog.Logger
}

// NewClient builds a Client.
func NewClient(opts ClientOptions) *Client {
	if opts.HTTPClient == nil {
		opts.HTTPClient = egress.PatientClient(egress.CapMetadata, 120*time.Second)
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	cfg := opts.Config
	if !cfg.BuiltIn {
		cfg = cfg.Effective()
	}
	return &Client{cfg: cfg, health: opts.Health, http: opts.HTTPClient, log: opts.Logger, retryDelay: completionRetryDelay}
}

// UpdateConfig swaps the LLM settings.
func (c *Client) UpdateConfig(cfg config.LLM) {
	eff := cfg.Effective()
	c.mu.Lock()
	c.cfg = eff
	c.mu.Unlock()
}

// Enabled reports whether the LLM is configured on.
func (c *Client) Enabled() bool {
	cfg := c.config()
	_, base := cfg.Endpoint()
	return cfg.Enabled && base != "" && cfg.Model != ""
}

func (c *Client) config() config.LLM {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg
}

type chatRequest struct {
	MaxTokens           int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens int            `json:"max_completion_tokens,omitempty"`
	Model               string         `json:"model"`
	Messages            []Message      `json:"messages"`
	Temperature         *float64       `json:"temperature,omitempty"`
	ResponseFormat      map[string]any `json:"response_format,omitempty"`
	ReasoningEffort     string         `json:"reasoning_effort,omitempty"`
	Reasoning           *chatReasoning `json:"reasoning,omitempty"`
}

type chatReasoning struct {
	Effort string `json:"effort"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// ErrNotConfigured is returned when the owner has not enabled and configured
// a language model under Settings -> Integrations.
var ErrNotConfigured = errors.New("llm not configured")

var errTruncated = errors.New("model reply reached the token limit")

// CompleteOptions configures one direct completion against the owner's
// configured model. Zero/nil optional fields use safe defaults.
type CompleteOptions struct {
	Messages    []Message
	JSONMode    bool
	MaxTokens   int
	Temperature *float64
}

// temperature keeps suggestions varied without drifting off the request.
const temperature = 0.4

// Chat sends messages and returns the assistant content. Anthropic is
// spoken natively; Gemini and every other provider through the OpenAI
// chat-completions shape.
func (c *Client) Chat(ctx context.Context, msgs []Message, jsonMode bool) (string, error) {
	content, err := c.chat(ctx, msgs, jsonMode)
	if errors.Is(err, errTruncated) {
		err = nil
	}
	return content, err
}

func (c *Client) chat(ctx context.Context, msgs []Message, jsonMode bool) (string, error) {
	ctx, cancel := c.completionContext(ctx)
	defer cancel()
	cfg := c.config()
	if cfg.BuiltIn {
		ctx = egress.WithOperatorCredential(ctx)
	}
	if !cfg.Enabled {
		return "", fmt.Errorf("llm disabled")
	}
	p, base := cfg.Endpoint()
	if base == "" || cfg.Model == "" {
		return "", fmt.Errorf("llm endpoint and model are required")
	}
	generation := c.health.begin(cfg)
	var content string
	var err error
	switch p.API {
	case config.LLMAPIAnthropic:
		content, err = c.anthropicChat(ctx, base, cfg, msgs)
	case config.LLMAPIGoogle:
		content, err = c.openAIChat(ctx, base+"/openai", cfg, msgs, jsonMode)
	default:
		content, err = c.openAIChat(ctx, base, cfg, msgs, jsonMode)
	}
	c.health.finish(generation, err)
	return StripReasoning(content), err
}

// Complete sends a bounded completion request to the owner's configured
// language model, reusing the same provider implementations as Chat while
// honoring caller-specified MaxTokens and optional Temperature.
func (c *Client) Complete(ctx context.Context, opts CompleteOptions) (string, error) {
	ctx, cancel := c.completionContext(ctx)
	defer cancel()
	cfg := c.config()
	if cfg.BuiltIn {
		ctx = egress.WithOperatorCredential(ctx)
	}
	p, base := cfg.Endpoint()
	if !cfg.Enabled || base == "" || cfg.Model == "" {
		return "", ErrNotConfigured
	}
	budget := opts.MaxTokens
	if budget <= 0 {
		budget = defaultChatMaxTokens
	}
	generation := c.health.begin(cfg)
	var content string
	var err error
	switch p.API {
	case config.LLMAPIAnthropic:
		content, err = c.anthropicChatBudget(ctx, base, cfg, opts.Messages, budget)
	case config.LLMAPIGoogle:
		content, err = c.openAIComplete(ctx, base+"/openai", cfg, opts.Messages, opts.JSONMode, budget, opts.Temperature, "")
	default:
		content, err = c.openAIComplete(ctx, base, cfg, opts.Messages, opts.JSONMode, budget, opts.Temperature, "")
	}
	c.health.finish(generation, err)
	if errors.Is(err, errTruncated) {
		err = nil
	}
	return StripReasoning(content), err
}

func (c *Client) openAIComplete(ctx context.Context, base string, cfg config.LLM, msgs []Message, jsonMode bool, budget int, temp *float64, effort string) (string, error) {
	// Guide batches have an explicit cost ceiling of one HTTP request.
	if _, bounded := ctx.Value(chatBudgetKey{}).(int); bounded {
		p, _ := cfg.Endpoint()
		content, _, err := c.chatOnceBudget(ctx, base, cfg, msgs, jsonMode && p.ID == "openai", budget, nil, "", nil)
		return content, err
	}
	retries := 0
	useTemp := temp
	for {
		content, status, err := c.chatOnceBudget(ctx, base, cfg, msgs, jsonMode, budget, useTemp, effort, &retries)
		if err == nil || ctx.Err() != nil || (status != http.StatusBadRequest && status != http.StatusUnprocessableEntity) {
			return content, err
		}
		switch {
		case effort != "" && strings.Contains(strings.ToLower(err.Error()), "reasoning"):
			effort = ""
		case useTemp != nil && strings.Contains(strings.ToLower(err.Error()), "temperature"):
			useTemp = nil
		case jsonMode:
			jsonMode = false
		case effort != "":
			effort = ""
		case useTemp != nil:
			useTemp = nil
		default:
			return "", err
		}
		c.log.Debug("llm rejected a request option, retrying without it", "status", status)
	}
}

// openAIChat first asks for response_format=json_object (when jsonMode is
// set) and a low temperature, and drops either on a 400/422: many local
// servers reject response_format, and reasoning models (o-series, GPT-5)
// reject any temperature but the default. The prompt still asks for JSON
// and the parsers below are tolerant.
func (c *Client) openAIChat(ctx context.Context, base string, cfg config.LLM, msgs []Message, jsonMode bool) (string, error) {
	budget := defaultChatMaxTokens
	if b, ok := ctx.Value(chatBudgetKey{}).(int); ok {
		budget = b
	}
	temp := temperature
	return c.openAIComplete(ctx, base, cfg, msgs, jsonMode, budget, &temp, "")
}

var thinkRe = regexp.MustCompile(`(?is)<(think|thinking|reasoning)>.*?</(think|thinking|reasoning)>`)

// StripReasoning removes <think>…</think>-style blocks that reasoning models
// (DeepSeek-R1, Qwen3, …) emit before their answer, plus an unterminated
// leading block when the model ran out of tokens mid-thought.
func StripReasoning(content string) string {
	content = thinkRe.ReplaceAllString(content, "")
	low := strings.ToLower(content)
	for _, tag := range []string{"<think>", "<thinking>", "<reasoning>"} {
		if i := strings.Index(low, tag); i >= 0 {
			content = content[:i]
			break
		}
	}
	return strings.TrimSpace(content)
}

// defaultChatMaxTokens bounds one reply when the caller set no budget.
// It must always be sent: some routers (OpenRouter via a proxy) size an
// unbounded request at the model's full output limit and drop every
// provider that cannot serve it (#649). It matches the Anthropic bound
// the same features already run under.
const defaultChatMaxTokens = 4096

// useMaxCompletionTokens reports whether the endpoint takes the reply
// budget as max_completion_tokens (OpenAI and its reasoning models)
// rather than the legacy max_tokens.
func useMaxCompletionTokens(cfg config.LLM) bool {
	p, _ := cfg.Endpoint()
	return p.ID == "openai" || strings.HasPrefix(cfg.Model, "gpt-5") || strings.HasPrefix(cfg.Model, "o1") || strings.HasPrefix(cfg.Model, "o3") || strings.HasPrefix(cfg.Model, "o4")
}

func (c *Client) chatOnceBudget(ctx context.Context, base string, cfg config.LLM, msgs []Message, jsonMode bool, budget int, temp *float64, effort string, retries *int) (string, int, error) {
	cr := chatRequest{Model: cfg.Model, Messages: msgs}
	if effort != "" {
		p, _ := cfg.Endpoint()
		if p.ID == "openrouter" {
			cr.Reasoning = &chatReasoning{Effort: effort}
		} else {
			cr.ReasoningEffort = effort
		}
	}
	if budget <= 0 {
		budget = defaultChatMaxTokens
	}
	budget = ownerLimit(cfg, budget)
	if useMaxCompletionTokens(cfg) {
		cr.MaxCompletionTokens = budget
	} else {
		cr.MaxTokens = budget
	}
	if temp != nil {
		t := *temp
		cr.Temperature = &t
	}
	if jsonMode {
		cr.ResponseFormat = map[string]any{"type": "json_object"}
	}
	var out chatResponse
	status, err := c.postJSON(ctx, base+"/chat/completions", openAIHeaders(cfg.APIKey), cr, &out, retries)
	if err != nil {
		return "", status, fmt.Errorf("llm chat: %w", err)
	}
	if out.Error != nil {
		return "", status, fmt.Errorf("llm chat: %s", truncate(out.Error.Message, 300))
	}
	if len(out.Choices) == 0 {
		return "", status, fmt.Errorf("llm chat: no choices")
	}
	choice := out.Choices[0]
	switch strings.ToLower(choice.FinishReason) {
	case "length", "max_tokens":
		return choice.Message.Content, status, errTruncated
	}
	return choice.Message.Content, status, nil
}

func openAIHeaders(key string) http.Header {
	h := http.Header{}
	if key != "" {
		h.Set("Authorization", "Bearer "+key)
	}
	return h
}

// postJSON POSTs body and decodes a 200 response into out. Non-200
// responses become errors carrying the provider's message.
func (c *Client) postJSON(ctx context.Context, url string, h http.Header, body, out any, retries *int) (int, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
		if err != nil {
			return 0, err
		}
		req.Header = h.Clone()
		req.Header.Set("Content-Type", "application/json")
		status, header, err := c.do(req, out)
		if ctx.Err() != nil {
			return status, ctx.Err()
		}
		if err == nil || retries == nil || *retries >= 3 || !transientCompletionStatus(status) {
			return status, err
		}
		delay := c.retryDelay(*retries)
		deadline, hasDeadline := ctx.Deadline()
		if after, ok := retryAfter(header.Get("Retry-After"), time.Now()); ok && (!hasDeadline || after < time.Until(deadline)) {
			delay = after
		}
		if hasDeadline && delay >= time.Until(deadline) {
			return status, err
		}
		(*retries)++
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return status, ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *Client) do(req *http.Request, out any) (int, http.Header, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		if resp != nil {
			return resp.StatusCode, resp.Header, err
		}
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, resp.Header, err
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, resp.Header, &providerHTTPError{code: resp.StatusCode, status: resp.Status, message: providerMessage(b)}
	}
	if err := json.Unmarshal(b, out); err != nil {
		return resp.StatusCode, resp.Header, fmt.Errorf("decode: %w", err)
	}
	return resp.StatusCode, resp.Header, nil
}

// providerHTTPError lets diagnostics report the status without the provider
// message, which may include part of the request.
type providerHTTPError struct {
	code    int
	status  string
	message string
	late    bool // came inside a reply that had already begun
}

func (e *providerHTTPError) Error() string {
	if e.status == "" {
		return e.message
	}
	return e.status + ": " + e.message
}

// providerMessage pulls error.message out of an error body (OpenAI and
// Anthropic both use that shape; Gemini wraps it in a one-element array),
// falling back to the raw text.
func providerMessage(b []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
		return truncate(e.Error.Message, 300)
	}
	var arr []struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &arr) == nil && len(arr) > 0 && arr[0].Error.Message != "" {
		return truncate(arr[0].Error.Message, 300)
	}
	return truncate(strings.TrimSpace(string(b)), 200)
}

// TitleRef is a title the model suggested.
type TitleRef struct {
	Title  string `json:"title"`
	Year   int    `json:"year,omitempty"`
	Type   string `json:"type,omitempty"` // movie|show|tv
	Reason string `json:"reason,omitempty"`
}

// ThemedRow is one named row of suggestions.
type ThemedRow struct {
	Title  string     `json:"title"`
	Reason string     `json:"reason,omitempty"`
	Titles []TitleRef `json:"titles"`
}

// flexible decoding: models variously emit {"titles":[...]}, {"rows":[...]},
// a bare array, year as string, title under "name", etc.
type flexRef struct {
	Title  string          `json:"title"`
	Name   string          `json:"name"`
	Year   json.RawMessage `json:"year"`
	Type   string          `json:"type"`
	Reason string          `json:"reason"`
	Why    string          `json:"why"`
}

func (f flexRef) ref() TitleRef {
	r := TitleRef{Title: f.Title, Type: f.Type, Reason: f.Reason}
	if r.Title == "" {
		r.Title = f.Name
	}
	if r.Reason == "" {
		r.Reason = f.Why
	}
	if len(f.Year) > 0 {
		var n int
		if err := json.Unmarshal(f.Year, &n); err == nil {
			r.Year = n
		} else {
			var s string
			if err := json.Unmarshal(f.Year, &s); err == nil {
				r.Year, _ = strconv.Atoi(strings.TrimSpace(s))
			}
		}
	}
	r.Title = strings.TrimSpace(r.Title)
	return r
}

func parseRefs(raw json.RawMessage) []TitleRef {
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	var out []TitleRef
	for _, entry := range entries {
		var ref TitleRef
		switch entry[0] {
		case '{':
			var f flexRef
			if json.Unmarshal(entry, &f) == nil {
				ref = f.ref()
			}
		case '"':
			var line string
			if json.Unmarshal(entry, &line) == nil {
				ref = parseLineRef(line)
			}
		case '[':
			// Compact themed-row tuple: [title, year, type].
			var fields []json.RawMessage
			if json.Unmarshal(entry, &fields) != nil || len(fields) != 3 {
				continue
			}
			f := flexRef{Year: fields[1]}
			if json.Unmarshal(fields[0], &f.Title) != nil || json.Unmarshal(fields[2], &f.Type) != nil {
				continue
			}
			ref = f.ref()
			if ref.Year <= 0 || (ref.Type != "movie" && ref.Type != "show") {
				continue
			}
		}
		if ref.Title != "" {
			out = append(out, ref)
		}
	}
	return out
}

func collectionRefs(obj map[string]json.RawMessage) []TitleRef {
	var refs []TitleRef
	// The generic keys are alternatives for the same collection.
	for _, key := range []string{"titles", "items", "recommendations", "results"} {
		if refs = parseRefs(obj[key]); len(refs) > 0 {
			break
		}
	}
	genericCount := len(refs)
	for _, list := range []struct{ key, kind string }{{"movies", "movie"}, {"shows", "show"}} {
		for _, ref := range parseRefs(obj[list.key]) {
			ref.Type = list.kind
			refs = append(refs, ref)
		}
	}
	if len(refs) == genericCount {
		return refs
	}

	type titleYear struct {
		title string
		year  int
	}
	type identity struct {
		titleYear
		kind string
	}
	// Infer a missing type from a typed list only when both sides agree
	// on the name and year and there is a single possible media type.
	typed := make(map[titleYear]string)
	for _, ref := range refs[genericCount:] {
		key := titleYear{normTitle(ref.Title), ref.Year}
		if kind, ok := typed[key]; ok && kind != ref.Type {
			typed[key] = ""
		} else {
			typed[key] = ref.Type
		}
	}
	seen := make(map[identity]bool)
	out := refs[:0]
	for _, ref := range refs {
		key := titleYear{normTitle(ref.Title), ref.Year}
		kind := strings.ToLower(strings.TrimSpace(ref.Type))
		switch kind {
		case "":
			kind = typed[key]
			ref.Type = kind
		case "film":
			kind = "movie"
		case "tv", "series", "tv show", "tv series":
			kind = "show"
		}
		id := identity{key, kind}
		if key.title != "" && seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, ref)
	}
	return out
}

var lineRefRe = regexp.MustCompile(`^(?:\d+[.)]\s*|[-*]\s*)?(.+?)(?:\s*\((\d{4})\))?\s*$`)

func parseLineRef(line string) TitleRef {
	line = strings.Trim(strings.TrimRight(strings.TrimSpace(line), ","), " \t\"'")
	m := lineRefRe.FindStringSubmatch(line)
	if m == nil {
		return TitleRef{Title: line}
	}
	r := TitleRef{Title: strings.Trim(m[1], " \t\"'")}
	if m[2] != "" {
		r.Year, _ = strconv.Atoi(m[2])
	}
	return r
}

var trailingCommaRe = regexp.MustCompile(`,(\s*[}\]])`)

// repairJSON fixes the two most common model JSON faults: trailing commas
// and output truncated by a token limit (closed after the last complete
// object/array, dropping the partial tail). Valid input is returned as is.
func repairJSON(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || json.Valid([]byte(s)) {
		return s
	}
	s = trailingCommaRe.ReplaceAllString(s, "$1")
	if json.Valid([]byte(s)) {
		return s
	}
	var stack, safeStack []byte
	inStr, esc := false, false
	lastSafe := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			stack = append(stack, c)
		case '}', ']':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			lastSafe = i + 1
			safeStack = append(safeStack[:0], stack...)
		}
	}
	if lastSafe < 0 {
		return s
	}
	var b strings.Builder
	b.WriteString(strings.TrimRight(s[:lastSafe], " \t\r\n,"))
	for i := len(safeStack) - 1; i >= 0; i-- {
		if safeStack[i] == '{' {
			b.WriteByte('}')
		} else {
			b.WriteByte(']')
		}
	}
	return b.String()
}

// extractJSON finds the first balanced {...} or [...] in model output,
// tolerating code fences and prose around it, and repairs common faults.
// ExtractJSON extracts and repairs the first balanced JSON object or array in model output.
func ExtractJSON(s string) string { return extractJSON(StripReasoning(s)) }

func extractJSON(s string) string {
	return repairJSON(extractJSONRaw(s))
}

func extractJSONRaw(s string) string {
	s = strings.ReplaceAll(s, "```json", "```")
	if i := strings.Index(s, "```"); i >= 0 {
		rest := s[i+3:]
		if j := strings.Index(rest, "```"); j >= 0 {
			s = rest[:j]
		}
	}
	start := strings.IndexAny(s, "{[")
	if start < 0 {
		return ""
	}
	open, closeCh := s[start], byte('}')
	if open == '[' {
		closeCh = ']'
	}
	depth := 0
	inStr := false
	esc := false
	for i := start; i < len(s); i++ {
		c := s[i]
		switch {
		case esc:
			esc = false
		case c == '\\' && inStr:
			esc = true
		case c == '"':
			inStr = !inStr
		case inStr:
		case c == open:
			depth++
		case c == closeCh:
			depth--
			if depth == 0 {
				return s[start : i+1]
			}
		}
	}
	return s[start:]
}

// ParseTitles extracts title refs from model output in whatever shape it
// arrived: {"titles":[...]}, {"rows":[...]}, a bare array, or a plain list
// of "Title (Year)" lines.
func ParseTitles(content string) []TitleRef {
	var out []TitleRef
	for _, row := range ParseRows(content) {
		out = append(out, row.Titles...)
	}
	if len(out) > 0 {
		return out
	}
	return parseTitleLines(content, true)
}

// ParseRows extracts themed rows from model output.
func ParseRows(content string) []ThemedRow {
	return parseRows(content, true)
}

func parseRow(obj map[string]json.RawMessage) ThemedRow {
	var row ThemedRow
	for _, key := range []string{"title", "name", "theme"} {
		if json.Unmarshal(obj[key], &row.Title) == nil && row.Title != "" {
			break
		}
	}
	_ = json.Unmarshal(obj["reason"], &row.Reason)
	row.Titles = collectionRefs(obj)
	return row
}

func parseRowList(raw json.RawMessage) []ThemedRow {
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	var rows []ThemedRow
	for _, entry := range entries {
		var obj map[string]json.RawMessage
		if json.Unmarshal(entry, &obj) == nil {
			if row := parseRow(obj); len(row.Titles) > 0 {
				rows = append(rows, row)
			}
		}
	}
	return rows
}

func parseRows(content string, allowPlainText bool) []ThemedRow {
	asShelf := func(refs []TitleRef) []ThemedRow {
		if len(refs) == 0 {
			return nil
		}
		return []ThemedRow{{Title: "Picked for you", Titles: refs}}
	}
	js := extractJSON(content)
	if js == "" {
		if allowPlainText {
			return asShelf(parseTitleLines(content, false))
		}
		return nil
	}
	if strings.HasPrefix(js, "[") {
		if rows := parseRowList(json.RawMessage(js)); len(rows) > 0 {
			return rows
		}
		return asShelf(parseRefs(json.RawMessage(js)))
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(js), &obj); err != nil {
		return nil
	}
	for _, key := range []string{"rows", "themes", "collections", "hubs"} {
		if rows := parseRowList(obj[key]); len(rows) > 0 {
			return rows
		}
	}
	row := parseRow(obj)
	if row.Title != "" && len(row.Titles) > 0 {
		return []ThemedRow{row}
	}
	return asShelf(row.Titles)
}

func parseTitleLines(content string, skipJSONLines bool) []TitleRef {
	var out []TitleRef
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if skipJSONLines && (strings.HasPrefix(line, "{") || strings.HasPrefix(line, "}") || strings.Contains(line, "\"") && strings.Contains(line, ":")) {
			continue
		}
		if r := parseLineRef(line); r.Title != "" && len(r.Title) < 120 {
			out = append(out, r)
		}
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) > n {
		return textclip.Bytes(s, n) + "…"
	}
	return s
}

// chatBudgetKey bounds feature calls without adding owner configuration.
type chatBudgetKey struct{}

// ChatGuide uses the shared connection with structured output and a reply budget.
func (s *Service) ChatGuide(ctx context.Context, system, user string) (string, error) {
	if s == nil || s.client == nil {
		return "", fmt.Errorf("llm disabled")
	}
	ctx = context.WithValue(ctx, chatBudgetKey{}, 2048)
	raw, err := s.client.Chat(ctx, []Message{{Role: "system", Content: system}, {Role: "user", Content: user}}, true)
	if err != nil {
		return "", err
	}
	// Only OpenAI gets strict JSON mode; other providers and reasoning models
	// wrap the object in fences, prose or a thinking block.
	if j := ExtractJSON(raw); j != "" {
		return j, nil
	}
	return raw, nil
}
