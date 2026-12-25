package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/egress"
)

// Reply budgets. A budget is always sent: some routers size a request without
// one at the model's full output and then drop every provider that cannot
// serve it (#649). A high first budget costs nothing by itself, because only
// written tokens are billed, and a service that refuses it says so before it
// writes anything.
const (
	startReplyTokens = 32_768
	maxGuessedReply  = 131_072 // for a model whose limit nobody names
	minReplyTokens   = 1024
)

// ModelLimits is what a model can take and give, in tokens. Zero is unknown.
type ModelLimits struct {
	Context int // question and reply together
	Output  int // one reply, thinking included
}

// modelMemory is what Ether has learned about one model on one service.
type modelMemory struct {
	ModelLimits
	ceiling int // the largest budget accepted after a larger one was refused
	// otherName is set when the service knows the budget by the other of its
	// two names, max_tokens and max_completion_tokens.
	otherName bool
	asked     time.Time
	asking    chan struct{}
}

type limitBook struct {
	mu     sync.Mutex
	models map[string]*modelMemory
}

func limitKey(cfg config.LLM) string {
	p, base := cfg.Endpoint()
	return p.ID + "\x00" + base + "\x00" + cfg.Model
}

func (b *limitBook) entry(cfg config.LLM) *modelMemory {
	key := limitKey(cfg)
	m := b.models[key]
	if m == nil {
		if b.models == nil {
			b.models = make(map[string]*modelMemory)
		}
		m = &modelMemory{ModelLimits: knownModelLimits(cfg.Model)}
		b.models[key] = m
	}
	return m
}

// knownModelLimits covers families whose services do not report limits, or
// that are reached through a server that does not pass them on.
func knownModelLimits(model string) ModelLimits {
	model = strings.ToLower(model)
	if i := strings.LastIndexByte(model, '/'); i >= 0 {
		model = model[i+1:]
	}
	for _, family := range []struct {
		prefix string
		limits ModelLimits
	}{
		{"claude-3", ModelLimits{200_000, 4096}},
		{"claude-haiku-4-5", ModelLimits{200_000, 64_000}},
		{"claude-sonnet-4-5", ModelLimits{200_000, 64_000}},
		{"claude-opus-4-5", ModelLimits{200_000, 64_000}},
		{"claude-opus-4-1", ModelLimits{200_000, 32_000}},
		{"claude-", ModelLimits{200_000, 0}},
		{"gemini-2.5", ModelLimits{1_048_576, 65_536}},
		{"gemini-3", ModelLimits{1_048_576, 65_536}},
		{"gpt-5", ModelLimits{0, 128_000}},
		{"o3", ModelLimits{200_000, 100_000}},
		{"o4", ModelLimits{200_000, 100_000}},
		{"gpt-4.1", ModelLimits{1_047_576, 32_768}},
		{"gpt-4o", ModelLimits{128_000, 16_384}},
		{"gpt-4-turbo", ModelLimits{128_000, 4096}},
	} {
		if strings.HasPrefix(model, family.prefix) {
			return family.limits
		}
	}
	return ModelLimits{}
}

// replyBudget is the budget for one reply: as much as the model can give, but
// not more than was accepted before or than fits beside a question of input
// tokens. wanted is the caller's own number, or zero.
func (c *Client) replyBudget(cfg config.LLM, wanted, input int) int {
	c.limits.mu.Lock()
	defer c.limits.mu.Unlock()
	m := c.limits.entry(cfg)
	budget := wanted
	if budget <= 0 {
		budget = startReplyTokens
	}
	budget = ownerLimit(cfg, budget)
	if m.Output > 0 {
		budget = min(budget, m.Output)
	}
	if m.ceiling > 0 {
		budget = min(budget, m.ceiling)
	}
	if m.Context > 0 {
		// The estimate can be off. A small context still gets a usable reply.
		budget = min(budget, max(m.Context-input-m.Context/20, min(minReplyTokens, m.Context/4)))
	}
	return budget
}

// AnswerLimit is the most tokens the owner lets one answer take, or zero.
func (c *Client) AnswerLimit() int { return c.config().AnswerTokens }

// ownerLimit keeps a budget within what the owner lets one answer take.
func ownerLimit(cfg config.LLM, budget int) int {
	if cfg.AnswerTokens > 0 {
		return min(budget, cfg.AnswerTokens)
	}
	return budget
}

// moreRoom returns a larger budget for a reply that was cut off at used
// tokens, or zero when there is no more beside a question of input tokens.
func (c *Client) moreRoom(cfg config.LLM, used, input int) int {
	c.limits.mu.Lock()
	limit := c.limits.entry(cfg).Output
	c.limits.mu.Unlock()
	if limit == 0 {
		limit = maxGuessedReply
	}
	next := c.replyBudget(cfg, min(used*2, limit), input)
	if next <= used {
		return 0
	}
	return next
}

// refused reads a refusal that is about the size of the reply and returns the
// budget to try next. Nothing but the context size is remembered here, because
// the smaller budget may be refused as well.
func (c *Client) refused(cfg config.LLM, budget, input int, err error) (next int, lasting, ok bool) {
	var refusal *providerHTTPError
	if !errors.As(err, &refusal) || refusal.late {
		return 0, false, false
	}
	smaller := smallerBudget(refusal.code, refusal.message, budget, input)
	if smaller.context > 0 {
		c.limits.mu.Lock()
		c.limits.entry(cfg).Context = smaller.context
		c.limits.mu.Unlock()
	}
	if smaller.next <= 0 || smaller.next >= budget {
		return 0, false, false
	}
	c.log.Info("language model takes a smaller reply budget", "model", cfg.Model, "refused", budget, "next", smaller.next)
	return smaller.next, smaller.lasting, true
}

// ErrQuestionTooLong reports a conversation that is more than the model holds,
// however short the answer.
var ErrQuestionTooLong = errors.New("the conversation is longer than the model can hold")

// questionTooLong recognizes that refusal and remembers the size it names.
func (c *Client) questionTooLong(cfg config.LLM, err error) error {
	var refusal *providerHTTPError
	if !errors.As(err, &refusal) || refusal.late || refusal.code < 400 || refusal.code == http.StatusTooManyRequests ||
		!tooLongRe.MatchString(refusal.message) {
		return err
	}
	for _, n := range holdsRe.FindStringSubmatch(refusal.message) {
		if size := messageNumber(n); size >= minReplyTokens {
			c.limits.mu.Lock()
			c.limits.entry(cfg).Context = size
			c.limits.mu.Unlock()
		}
	}
	return fmt.Errorf("%w: %w", ErrQuestionTooLong, err)
}

// accepted remembers the largest budget a model takes, once a reply of that
// size has begun after a larger one was refused.
func (c *Client) accepted(cfg config.LLM, budget int) {
	c.limits.mu.Lock()
	defer c.limits.mu.Unlock()
	c.limits.entry(cfg).ceiling = budget
}

var (
	budgetWordRe = regexp.MustCompile(`(?i)max_?(completion_?|output_?|new_?)?tokens|max(imum)?[ _](output|completion|new)[ _]tokens|(output|completion) tokens|fewer tokens|context (length|window|size)|context_length|tokens per minute|\btpm\b`)
	// About the name of the budget, not its size.
	unknownNameRe = regexp.MustCompile(`(?i)\b(unsupported|unknown|unrecognized|unexpected|invalid|extra) (parameter|field|argument|key|property|inputs?)\b|\bnot (supported|permitted|allowed)\b`)
	otherNameRe   = regexp.MustCompile(`(?i)use '?"?max_completion_tokens|max_tokens.{0,60}(not supported|unsupported)|(unsupported|unknown|unrecognized) parameter:? '?"?max_tokens`)
	noRouteRe     = regexp.MustCompile(`(?i)\bno (allowed |available )?(endpoints?|providers?)\b`)
	contextRe     = regexp.MustCompile(`(?i)(?:maximum )?context (?:length|window|size)[^0-9]{0,40}?(\d[\d,]*)`)
	affordRe      = regexp.MustCompile(`(?i)only afford (\d[\d,]*)`)
	// The question alone is more than the model holds. Some name the size.
	tooLongRe   = regexp.MustCompile(`(?i)prompt is too long|input is too long|(prompt|input|messages?|request)[^.]{0,60}exceeds?[^.]{0,60}(context|maximum number of tokens|token limit)|context_length_exceeded|maximum context length|context (length|window|size)[^.]{0,40}(exceeded|of only)|reduce the length of the (messages|prompt)|tokens? to keep from the initial prompt`)
	holdsRe     = regexp.MustCompile(`(?i)tokens? > (\d[\d,]*) maximum|maximum number of tokens allowed \((\d[\d,]*)\)|context (?:length|window|size)[^0-9]{0,40}?(\d[\d,]*)`)
	perMinuteRe = regexp.MustCompile(`(?i)limit:? (\d[\d,]*),[^.]*?requested:? (\d[\d,]*)`)
	exclusiveRe = regexp.MustCompile(`(?i)(\d[\d,]*) \(exclusive\)`)
	numberRe    = regexp.MustCompile(`\d[\d,]*`)
)

func messageNumber(s string) int {
	n, _ := strconv.Atoi(strings.ReplaceAll(s, ",", ""))
	return n
}

// budgetName returns the name the service knows the reply budget by.
func (c *Client) budgetName(cfg config.LLM) string {
	c.limits.mu.Lock()
	defer c.limits.mu.Unlock()
	if useMaxCompletionTokens(cfg) != c.limits.entry(cfg).otherName {
		return "max_completion_tokens"
	}
	return "max_tokens"
}

// refusesBudgetName switches to the budget's other name when the service does
// not know max_tokens.
func (c *Client) refusesBudgetName(cfg config.LLM, err error) bool {
	var refusal *providerHTTPError
	if !errors.As(err, &refusal) || refusal.late || refusal.code != http.StatusBadRequest && refusal.code != http.StatusUnprocessableEntity ||
		!otherNameRe.MatchString(refusal.message) || c.budgetName(cfg) != "max_tokens" {
		return false
	}
	c.limits.mu.Lock()
	defer c.limits.mu.Unlock()
	m := c.limits.entry(cfg)
	m.otherName = !m.otherName
	return true
}

// smallerReply is what a refusal says about the size of a reply.
type smallerReply struct {
	next    int  // the budget to try next; zero when the refusal has another reason
	context int  // the model's context size, when the refusal names it
	lasting bool // the size is the model's, not this moment's or this question's
}

func smallerBudget(status int, message string, budget, input int) smallerReply {
	switch status {
	case http.StatusBadRequest, http.StatusPaymentRequired, http.StatusNotFound,
		http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity, http.StatusTooManyRequests:
	default:
		return smallerReply{}
	}
	usable := func(next int) smallerReply {
		if next < minReplyTokens/4 {
			return smallerReply{}
		}
		return smallerReply{next: next}
	}
	if m := affordRe.FindStringSubmatch(message); m != nil {
		return usable(messageNumber(m[1])) // almost nothing means there is no money left
	}
	if m := perMinuteRe.FindStringSubmatch(message); m != nil {
		limit, requested := messageNumber(m[1]), messageNumber(m[2])
		if requested <= limit {
			return smallerReply{} // used up for now; waiting helps, a smaller reply does not
		}
		return usable(budget - (requested - limit))
	}
	if status == http.StatusTooManyRequests || status == http.StatusPaymentRequired {
		return smallerReply{}
	}
	if !budgetWordRe.MatchString(message) {
		if status == http.StatusNotFound && noRouteRe.MatchString(message) && budget/2 >= minReplyTokens {
			return smallerReply{next: budget / 2, lasting: true}
		}
		return smallerReply{}
	}
	if m := contextRe.FindStringSubmatch(message); m != nil {
		if size := messageNumber(m[1]); size >= minReplyTokens {
			// Services count tokens more exactly than Ether can.
			for _, n := range numberRe.FindAllString(message, -1) {
				if v := messageNumber(n); v > input && v < size && v != budget && v+budget > size {
					input = v
				}
			}
			next := usable(min(budget/2, size-input-size/50)) // zero: the question alone is too long
			next.context = size
			return next
		}
	}
	if m := exclusiveRe.FindStringSubmatch(message); m != nil {
		if n := messageNumber(m[1]) - 1; n < budget && n >= minReplyTokens/4 {
			return smallerReply{next: n, lasting: true}
		}
	}
	next := 0
	for _, n := range numberRe.FindAllString(message, -1) {
		if v := messageNumber(n); v < budget && v >= minReplyTokens/4 {
			next = max(next, v)
		}
	}
	if next == 0 && budget/2 >= minReplyTokens && !unknownNameRe.MatchString(message) {
		next = budget / 2
	}
	return smallerReply{next: next, lasting: next > 0}
}

// EstimateTokens is roughly how large a request is for the model.
func EstimateTokens(req ToolRequest) int { return estimateTokens(req) }

// estimateTokens is the usual rough count of four bytes per token.
func estimateTokens(req ToolRequest) int {
	size := len(req.System)
	for _, m := range req.Messages {
		size += len(m.Content) + 16
		for _, call := range m.ToolCalls {
			size += len(call.Name) + len(call.Input) + 32
		}
		for _, result := range m.ToolResults {
			size += len(result.Content) + 32
		}
	}
	for _, tool := range req.Tools {
		size += len(tool.Name) + len(tool.Description) + len(tool.InputSchema) + 32
	}
	return (size + 3) / 4
}

const (
	limitsTimeout  = 3 * time.Second
	limitsKeep     = 24 * time.Hour
	limitsAskAgain = time.Minute // a local server only knows once the model is loaded
)

// Limits returns what is known about the model. The first call for a model
// asks the service, for at most limitsTimeout; a service that does not say is
// asked again later.
func (c *Client) Limits(ctx context.Context) ModelLimits {
	cfg := c.config()
	if !c.Enabled() {
		return ModelLimits{}
	}
	c.limits.mu.Lock()
	m := c.limits.entry(cfg)
	keep := limitsKeep
	if m.Context == 0 {
		keep = limitsAskAgain
	}
	if !m.asked.IsZero() && time.Since(m.asked) < keep {
		defer c.limits.mu.Unlock()
		return m.ModelLimits
	}
	asking := m.asking
	if asking == nil {
		asking = make(chan struct{})
		m.asking = asking
		// The answer helps the next question too, so it outlives this one.
		go c.askLimits(context.WithoutCancel(ctx), cfg, m, asking)
	}
	c.limits.mu.Unlock()
	select {
	case <-asking:
	case <-ctx.Done():
	}
	c.limits.mu.Lock()
	defer c.limits.mu.Unlock()
	return m.ModelLimits
}

func (c *Client) askLimits(ctx context.Context, cfg config.LLM, m *modelMemory, done chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, limitsTimeout)
	defer cancel()
	if cfg.BuiltIn {
		ctx = egress.WithOperatorCredential(ctx)
	}
	found, err := c.fetchLimits(ctx, cfg)
	if err != nil {
		c.log.Debug("language model limits unavailable", "model", cfg.Model, "err", err)
	}
	c.limits.mu.Lock()
	defer c.limits.mu.Unlock()
	if found.Context > 0 {
		m.Context = found.Context
	}
	if found.Output > 0 {
		m.Output = found.Output
	}
	m.asked, m.asking = time.Now(), nil
	close(done)
}

// reportedLimits holds the names services use for the same two numbers.
type reportedLimits struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	LoadedContextLength int    `json:"loaded_context_length"`
	MaxModelLen         int    `json:"max_model_len"`
	ContextLength       int    `json:"context_length"`
	ContextWindow       int    `json:"context_window"`
	MaxContextLength    int    `json:"max_context_length"`
	MaxInputTokens      int    `json:"max_input_tokens"`
	InputTokenLimit     int    `json:"inputTokenLimit"`
	MaxCompletionTokens int    `json:"max_completion_tokens"`
	MaxOutputTokens     int    `json:"max_output_tokens"`
	MaxTokens           int    `json:"max_tokens"`
	OutputTokenLimit    int    `json:"outputTokenLimit"`
	TopProvider         struct {
		ContextLength       int `json:"context_length"`
		MaxCompletionTokens int `json:"max_completion_tokens"`
	} `json:"top_provider"`
}

func firstPositive(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

func (r reportedLimits) limits() ModelLimits {
	return ModelLimits{
		Context: firstPositive(r.LoadedContextLength, r.MaxModelLen, r.TopProvider.ContextLength, r.ContextLength,
			r.ContextWindow, r.MaxContextLength, r.MaxInputTokens, r.InputTokenLimit),
		Output: firstPositive(r.TopProvider.MaxCompletionTokens, r.MaxCompletionTokens, r.MaxOutputTokens,
			r.MaxTokens, r.OutputTokenLimit),
	}
}

func (c *Client) fetchLimits(ctx context.Context, cfg config.LLM) (ModelLimits, error) {
	p, base := cfg.Endpoint()
	switch {
	case p.API == config.LLMAPIAnthropic:
		var out reportedLimits
		err := c.getJSON(ctx, base+"/models/"+url.PathEscape(cfg.Model), anthropicHeaders(cfg.APIKey), &out)
		return out.limits(), err
	case p.API == config.LLMAPIGoogle:
		h := http.Header{}
		h.Set("x-goog-api-key", cfg.APIKey)
		var out reportedLimits
		err := c.getJSON(ctx, base+"/models/"+url.PathEscape(strings.TrimPrefix(cfg.Model, "models/")), h, &out)
		return out.limits(), err
	case p.ID == "openai":
		return ModelLimits{}, nil // its model list has no limits
	}
	root := strings.TrimSuffix(base, "/v1")
	if p.Local {
		// The loaded size counts, not what the model could do. Servers are
		// often set up as custom endpoints, so each one is tried.
		if found, known := c.localLimits(ctx, root, cfg); known {
			return found, nil
		}
	}
	var out struct {
		Data   []reportedLimits `json:"data"`
		Models []reportedLimits `json:"models"`
	}
	if err := c.getJSON(ctx, base+"/models", openAIHeaders(cfg.APIKey), &out); err != nil {
		return ModelLimits{}, err
	}
	for _, m := range append(out.Data, out.Models...) {
		if m.ID == cfg.Model || m.ID == "" && m.Name == cfg.Model {
			return m.limits(), nil
		}
	}
	return ModelLimits{}, nil
}

// localLimits asks LM Studio, Ollama and llama.cpp for the context the model
// is loaded with. known is false when none of them answers.
func (c *Client) localLimits(ctx context.Context, root string, cfg config.LLM) (found ModelLimits, known bool) {
	h := openAIHeaders(cfg.APIKey)
	var lmStudio reportedLimits
	if c.getJSON(ctx, root+"/api/v0/models/"+cfg.Model, h, &lmStudio) == nil && lmStudio.MaxContextLength > 0 {
		return ModelLimits{Context: lmStudio.LoadedContextLength}, true // zero until it is loaded
	}
	var loaded struct {
		Models []reportedLimits `json:"models"`
	}
	if c.getJSON(ctx, root+"/api/ps", h, &loaded) == nil {
		for _, m := range loaded.Models {
			if (m.Name == cfg.Model || m.Name == cfg.Model+":latest") && m.ContextLength > 0 {
				return ModelLimits{Context: m.ContextLength}, true
			}
		}
		return ModelLimits{Context: c.ollamaContext(ctx, root, h, cfg.Model)}, true
	}
	var props struct {
		Defaults struct {
			Context int `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if c.getJSON(ctx, root+"/props", h, &props) == nil && props.Defaults.Context > 0 {
		return ModelLimits{Context: props.Defaults.Context}, true
	}
	return ModelLimits{}, false
}

var ollamaContextRe = regexp.MustCompile(`(?m)^num_ctx\s+(\d+)`)

// ollamaContext reads the size the owner gave the model. Without one Ollama
// chooses it when it loads the model.
func (c *Client) ollamaContext(ctx context.Context, root string, h http.Header, model string) int {
	body, _ := json.Marshal(map[string]string{"model": model})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, root+"/api/show", bytes.NewReader(body))
	if err != nil {
		return 0
	}
	req.Header = h
	req.Header.Set("Content-Type", "application/json")
	var out struct {
		Parameters string `json:"parameters"`
	}
	if _, _, err := c.do(req, &out); err != nil {
		return 0
	}
	if m := ollamaContextRe.FindStringSubmatch(out.Parameters); m != nil {
		return messageNumber(m[1])
	}
	return 0
}
