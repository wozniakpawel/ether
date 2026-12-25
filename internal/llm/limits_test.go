package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/llm/llmtest"
)

func TestSmallerBudgetReadsRefusals(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		message       string
		input         int
		next, context int
		now           bool // the size holds for this request only
	}{
		{"OpenAI", 400, "max_tokens is too large: 32768. This model supports at most 16384 completion tokens, whereas you provided 32768.", 100, 16384, 0, false},
		{"Anthropic", 400, "max_tokens: 32768 > 8192, which is the maximum allowed number of output tokens for the model", 100, 8192, 0, false},
		{"Gemini", 400, "Unable to submit request because it has a maxOutputTokens value of 32768 but the supported range is from 1 (inclusive) to 8193 (exclusive).", 100, 8192, 0, false},
		{"Groq", 400, "`max_tokens` must be less than or equal to `8192`, the maximum value for `max_tokens` is less than the `context_window` for this model", 100, 8192, 0, false},
		{"router without a route (#649)", 404, "No endpoints found for vendor/model. Every candidate endpoint was removed during routing", 100, 16384, 0, false},
		{"no money for so much", 402, "This request requires more credits, or fewer max_tokens. You requested up to 32768 tokens, but can only afford 5,120.", 100, 5120, 0, true},
		{"no money at all", 402, "This request requires more credits, or fewer max_tokens. You requested up to 32768 tokens, but can only afford 12.", 100, 0, 0, false},
		{"larger than a minute allows", 413, "Request too large for model on tokens per minute (TPM): Limit 12000, Requested 34768, please reduce your message size", 2000, 10000, 0, true},
		{"minute is used up", 429, "Rate limit reached on tokens per minute (TPM): Limit 90000, Used 88000, Requested 34768. Please try again in 20s.", 2000, 0, 0, false},
		{"small context", 400, "This model's maximum context length is 8192 tokens. However, you requested 34768 tokens (2000 in the messages, 32768 in the completion).", 1800, 6029, 8192, true},
		{"vLLM", 400, "'max_tokens' is too large: 32768. This model's maximum context length is 16384 tokens and your request has 5000 input tokens (32768 > 16384 - 5000).", 4000, 11057, 16384, true},
		{"question alone is too long", 400, "This model's maximum context length is 8192 tokens. However, you requested 42768 tokens (10000 in the messages, 32768 in the completion).", 9000, 0, 8192, false},
		{"no number", 422, "max_tokens is too large for this deployment", 100, 16384, 0, false},
		{"invalid value with its limit", 400, "Invalid parameter: max_tokens must be less than or equal to 8192", 100, 8192, 0, false},
		{"another name", 400, "Unsupported parameter: 'max_tokens' is not supported with this model. Use 'max_completion_tokens' instead.", 100, 0, 0, false},
		{"unknown name", 422, "Extra inputs are not permitted: max_tokens", 100, 0, 0, false},
		{"bad key", 401, "max_tokens: 1024 invalid key", 100, 0, 0, false},
		{"unknown model", 404, "model not found", 100, 0, 0, false},
		{"another mistake", 400, "messages.3: tool_use ids were found without tool_result blocks", 100, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := smallerReply{next: tc.next, context: tc.context, lasting: tc.next > 0 && !tc.now}
			if got := smallerBudget(tc.status, tc.message, startReplyTokens, tc.input); got != want {
				t.Fatalf("read %+v; want %+v", got, want)
			}
		})
	}
}

// budgetServer accepts a reply budget of at most limit and keeps what was
// asked for.
func budgetServer(t *testing.T, limit int, refusal func(asked int) (int, string)) (*httptest.Server, func() []int) {
	var asked []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			MaxTokens  int `json:"max_tokens"`
			Completion int `json:"max_completion_tokens"`
			Output     int `json:"max_output_tokens"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Error(err)
		}
		budget := body.MaxTokens + body.Completion + body.Output
		asked = append(asked, budget)
		if budget == 0 || budget > limit {
			status, message := refusal(budget)
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": message}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"fine"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	return server, func() []int { got := asked; asked = nil; return got }
}

func TestStreamStartsHighAndRemembersRefusal(t *testing.T) {
	server, asked := budgetServer(t, 8192, func(int) (int, string) {
		return http.StatusNotFound, "No endpoints found for vendor/model. Every candidate endpoint was removed during routing"
	})
	client := NewClient(ClientOptions{Config: config.LLM{Enabled: true, BaseURL: server.URL, Model: "vendor/model"}, HTTPClient: server.Client()})
	for i, want := range [][]int{{32768, 16384, 8192}, {8192}} {
		ch, err := client.StreamTools(t.Context(), toolReq())
		if err != nil {
			t.Fatal(err)
		}
		if events := collect(t, ch); events[0].Text != "fine" {
			t.Fatalf("events = %+v", events)
		}
		if got := asked(); !slices.Equal(got, want) {
			t.Fatalf("question %d asked for %v tokens, want %v", i+1, got, want)
		}
	}
	client.UpdateConfig(config.LLM{Enabled: true, BaseURL: server.URL, Model: "another"})
	if ch, err := client.StreamTools(t.Context(), toolReq()); err != nil {
		t.Fatal(err)
	} else {
		collect(t, ch)
	}
	if got := asked(); got[0] != startReplyTokens {
		t.Fatalf("another model started at %d", got[0])
	}
}

// Money and the limit of a minute change by themselves. The next question
// starts high again.
func TestRefusalOfTheMomentIsForgotten(t *testing.T) {
	poor := true
	server, asked := budgetServer(t, 32768, func(int) (int, string) { return 0, "" })
	inner := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		if poor && strings.Contains(string(raw), "32768") {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, `{"error":{"message":"You requested up to 32768 tokens, but can only afford 3000."}}`)
			return
		}
		inner.ServeHTTP(w, r)
	})
	client := NewClient(ClientOptions{Config: config.LLM{Enabled: true, BaseURL: server.URL, Model: "m"}, HTTPClient: server.Client()})
	for _, want := range []int{3000, 32768} {
		ch, err := client.StreamTools(t.Context(), toolReq())
		if err != nil {
			t.Fatal(err)
		}
		collect(t, ch)
		if got := asked(); !slices.Equal(got, []int{want}) {
			t.Fatalf("replies of %v tokens, want %d", got, want)
		}
		poor = false
	}
}

// A size is remembered once a reply has begun with it, not while it is being
// refused as well.
func TestOnlyAcceptedSizeIsRemembered(t *testing.T) {
	down := true
	server, asked := budgetServer(t, 8192, func(int) (int, string) { return http.StatusBadRequest, "max_tokens is too large" })
	inner := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		if down && !strings.Contains(string(raw), "32768") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		inner.ServeHTTP(w, r)
	})
	client := NewClient(ClientOptions{Config: config.LLM{Enabled: true, BaseURL: server.URL, Model: "m"}, HTTPClient: server.Client()})
	for _, want := range [][]int{{32768}, {32768, 16384, 8192}, {8192}} {
		ch, err := client.StreamTools(t.Context(), toolReq())
		if err != nil {
			t.Fatal(err)
		}
		for range ch {
		}
		if got := asked(); !slices.Equal(got, want) {
			t.Fatalf("asked for %v, want %v", got, want)
		}
		down = false
	}
}

func TestBudgetGetsItsOtherName(t *testing.T) {
	var names []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["max_tokens"] != nil {
			names = append(names, "max_tokens")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"Unsupported parameter: 'max_tokens' is not supported with this model. Use 'max_completion_tokens' instead."}}`)
			return
		}
		names = append(names, fmt.Sprint("max_completion_tokens ", body["max_completion_tokens"]))
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	client := NewClient(ClientOptions{Config: config.LLM{Enabled: true, BaseURL: server.URL, Model: "m"}, HTTPClient: server.Client()})
	for range 2 {
		ch, err := client.StreamTools(t.Context(), toolReq())
		if err != nil {
			t.Fatal(err)
		}
		collect(t, ch)
	}
	if want := []string{"max_tokens", "max_completion_tokens 32768", "max_completion_tokens 32768"}; !slices.Equal(names, want) {
		t.Fatalf("sent %q, want %q", names, want)
	}
}

func TestStreamDoesNotRepeatOtherRefusals(t *testing.T) {
	server, asked := budgetServer(t, 0, func(int) (int, string) { return http.StatusUnauthorized, "invalid key" })
	client := NewClient(ClientOptions{Config: config.LLM{Enabled: true, BaseURL: server.URL, Model: "m"}, HTTPClient: server.Client()})
	ch, err := client.StreamTools(t.Context(), toolReq())
	if err != nil {
		t.Fatal(err)
	}
	for ev := range ch {
		if ev.Kind == EventDone {
			t.Fatal("a refused request ended well")
		}
	}
	if got := asked(); len(got) != 1 {
		t.Fatalf("asked %d times", len(got))
	}
}

func TestReplyBudgetFitsSmallContext(t *testing.T) {
	client := NewClient(ClientOptions{Config: config.LLM{Enabled: true, BaseURL: "https://test.invalid", Model: "local"}})
	cfg := client.config()
	client.limits.entry(cfg).Context = 8192
	for input, want := range map[int]int{1000: 6783, 5000: 2783, 7900: 1024, 20_000: 1024} {
		if got := client.replyBudget(cfg, 0, input); got != want {
			t.Errorf("beside %d tokens: %d, want %d", input, got, want)
		}
	}
	if got := client.replyBudget(cfg, 500, 1000); got != 500 {
		t.Errorf("the caller's own number became %d", got)
	}
}

func TestLimitsFromServices(t *testing.T) {
	for _, tc := range []struct {
		name, provider, model string
		answers               map[string]string
		want                  ModelLimits
	}{
		{"OpenRouter", "", "vendor/model", map[string]string{"/v1/models": `{"data":[{"id":"other","context_length":1},{"id":"vendor/model","context_length":131072,"top_provider":{"context_length":65536,"max_completion_tokens":16384}}]}`}, ModelLimits{65536, 16384}},
		{"Groq", "", "m", map[string]string{"/v1/models": `{"data":[{"id":"m","context_window":131072,"max_completion_tokens":32768}]}`}, ModelLimits{131072, 32768}},
		{"vLLM", "", "m", map[string]string{"/v1/models": `{"data":[{"id":"m","max_model_len":16384}]}`}, ModelLimits{16384, 0}},
		{"LM Studio", "lmstudio", "vendor/m", map[string]string{"/api/v0/models/vendor/m": `{"id":"vendor/m","max_context_length":131072,"loaded_context_length":8192}`}, ModelLimits{8192, 0}},
		{"LM Studio before loading", "lmstudio", "m", map[string]string{"/api/v0/models/m": `{"id":"m","max_context_length":131072}`}, ModelLimits{}},
		{"Ollama", "ollama", "m", map[string]string{"/api/ps": `{"models":[{"name":"m:latest","context_length":4096}]}`}, ModelLimits{4096, 0}},
		{"Ollama before loading", "ollama", "m", map[string]string{"/api/ps": `{"models":[]}`, "/api/show": `{"parameters":"stop \"x\"\nnum_ctx                        16384"}`}, ModelLimits{16384, 0}},
		{"llama.cpp", "", "m", map[string]string{"/props": `{"default_generation_settings":{"n_ctx":8192}}`}, ModelLimits{8192, 0}},
		{"nobody says", "", "m", nil, ModelLimits{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				answer, ok := tc.answers[r.URL.Path]
				if !ok {
					http.NotFound(w, r)
					return
				}
				_, _ = io.WriteString(w, answer)
			}))
			defer server.Close()
			client := NewClient(ClientOptions{Config: config.LLM{Enabled: true, Provider: tc.provider, BaseURL: server.URL + "/v1", Model: tc.model}, HTTPClient: server.Client()})
			if got := client.Limits(t.Context()); got != tc.want {
				t.Fatalf("limits = %+v, want %+v", got, tc.want)
			}
			before := calls
			client.Limits(t.Context())
			if calls != before {
				t.Fatal("the service was asked again at once")
			}
		})
	}
}

func TestLimitsFromHostedServices(t *testing.T) {
	for provider, tc := range map[string]struct{ path, answer string }{
		"anthropic": {"/v1/models/claude-new", `{"id":"claude-new","max_input_tokens":1000000,"max_tokens":128000}`},
		"google":    {"/v1beta/models/claude-new", `{"name":"models/claude-new","inputTokenLimit":1000000,"outputTokenLimit":128000}`},
	} {
		client := NewClient(ClientOptions{Config: config.LLM{Enabled: true, Provider: provider, APIKey: "k", Model: "claude-new"},
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != tc.path || strings.Contains(r.URL.RawQuery, "k") {
					return nil, fmt.Errorf("unexpected request %s", r.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.answer))}, nil
			})}})
		if got := client.Limits(t.Context()); got != (ModelLimits{1_000_000, 128_000}) {
			t.Errorf("%s: %+v", provider, got)
		}
		if got := client.moreRoom(client.config(), startReplyTokens, 100); got != 65536 {
			t.Errorf("%s: a cut-off reply gets %d", provider, got)
		}
		if got := client.moreRoom(client.config(), 128_000, 100); got != 0 {
			t.Errorf("%s: more than the model has: %d", provider, got)
		}
	}
}

func TestQuestionTooLong(t *testing.T) {
	for _, tc := range []struct {
		status  int
		message string
		holds   int
	}{
		{400, "prompt is too long: 210000 tokens > 200000 maximum", 200_000},
		{400, "The input token count (1200000) exceeds the maximum number of tokens allowed (1048576).", 1_048_576},
		{400, "This model's maximum context length is 8192 tokens. However, your messages resulted in 9100 tokens. Please reduce the length of the messages.", 8192},
		{400, "the request exceeds the available context size, try increasing it", 0},
		{400, "The number of tokens to keep from the initial prompt is greater than the context length.", 0},
		{413, "Request too large", -1},
		{400, "messages.3: tool_use ids were found without tool_result blocks", -1},
		{401, "invalid key", -1},
	} {
		c := NewClient(ClientOptions{})
		cfg := config.LLM{Model: "m"}
		err := c.questionTooLong(cfg, &providerHTTPError{code: tc.status, message: tc.message})
		if errors.Is(err, ErrQuestionTooLong) != (tc.holds >= 0) {
			t.Errorf("%q: %v", tc.message, err)
		}
		if got := c.limits.entry(cfg).Context; got != max(0, tc.holds) {
			t.Errorf("%q: holds %d", tc.message, got)
		}
	}
}

// The owner's limit counts the whole answer, all its parts and the thinking.
func TestOwnerLimitEndsAnswer(t *testing.T) {
	answer := words(20_000)
	for _, tc := range []struct {
		name         string
		limit, reply int // the owner's, and the largest reply the service gives
		complete     bool
	}{
		{"none", 0, 0, true},
		{"larger than the answer", 40_000, 0, true},
		{"in one part", 6000, 0, false},
		{"over several parts", 6000, 2500, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := llmtest.Model{Answer: answer, Think: 100, LargestReply: tc.reply,
				Refusal: fmt.Sprintf("max_tokens is too large, at most %d", tc.reply)}
			got, asked := askModel(t, model, func(c *Client) {
				cfg := c.config()
				cfg.AnswerTokens = tc.limit
				c.UpdateConfig(cfg)
			})
			// Where one part ends and the next begins there can be a second space.
			text, whole := strings.ReplaceAll(got.text, " ", ""), strings.ReplaceAll(answer, " ", "")
			if (text == whole) != tc.complete || errors.Is(got.err, ErrAnswerLimit) == tc.complete || !strings.HasPrefix(whole, text) || text == "" {
				t.Fatalf("%d of %d characters, %v", len(text), len(whole), got.err)
			}
			if tc.limit > 0 && got.output > tc.limit {
				t.Errorf("%d tokens written, the limit is %d", got.output, tc.limit)
			}
			for _, r := range asked {
				if tc.limit > 0 && r.Budget > tc.limit {
					t.Errorf("asked for %d tokens", r.Budget)
				}
			}
		})
	}
}

// Every other call of the model keeps to the limit as well.
func TestOwnerLimitOnOtherCalls(t *testing.T) {
	fake := &llmtest.Server{Model: llmtest.Model{Name: "m", Answer: "Yes."}}
	server := httptest.NewServer(fake)
	defer server.Close()
	client := NewClient(ClientOptions{Config: config.LLM{Enabled: true, BaseURL: server.URL, Model: "m", AnswerTokens: 700}, HTTPClient: server.Client()})
	_, _ = client.Chat(t.Context(), []Message{{Role: "user", Content: "?"}}, false)
	_, _ = client.Complete(t.Context(), CompleteOptions{Messages: []Message{{Role: "user", Content: "?"}}, MaxTokens: 500})
	var budgets []int
	for _, r := range fake.Requests() {
		budgets = append(budgets, r.Budget)
	}
	if !slices.Equal(budgets, []int{700, 500}) {
		t.Errorf("asked for %v tokens", budgets)
	}
}
