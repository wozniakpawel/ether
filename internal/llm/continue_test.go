package llm

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/llm/llmtest"
)

// words is a text of n tokens without repetitions.
func words(n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n*4; i++ {
		fmt.Fprintf(&b, "word%d ", i)
	}
	return strings.TrimSpace(b.String()[:n*4])
}

type wholeReply struct {
	text    string
	calls   []Event
	started []string
	dropped int
	output  int
	err     error
}

func askModel(t *testing.T, model llmtest.Model, prepare func(*Client)) (wholeReply, []llmtest.Request) {
	t.Helper()
	model.Name = "m"
	fake := &llmtest.Server{Model: model}
	server := httptest.NewServer(fake)
	defer server.Close()
	client := NewClient(ClientOptions{Config: config.LLM{Enabled: true, BaseURL: server.URL, Model: "m"}, HTTPClient: server.Client()})
	if prepare != nil {
		prepare(client)
	}
	ch, err := client.StreamTools(t.Context(), toolReq())
	if err != nil {
		t.Fatal(err)
	}
	var got wholeReply
	for ev := range ch {
		switch ev.Kind {
		case EventTextDelta:
			got.text += ev.Text
		case EventToolCallStart:
			got.started = append(got.started, ev.ToolCallID)
		case EventToolCall:
			got.calls = append(got.calls, ev)
		case EventToolCallDropped:
			got.dropped++
		case EventUsage:
			got.output = ev.OutputTokens
		case EventError:
			got.err = ev.Err
		}
	}
	return got, fake.Requests()
}

func ceiling(n int) func(*Client) {
	return func(c *Client) {
		c.limits.entry(c.config()).ceiling = n
	}
}

func TestLongAnswerGoesOnByItself(t *testing.T) {
	answer := words(10_000)
	got, requests := askModel(t, llmtest.Model{Think: 1000, Answer: answer}, ceiling(4096))
	if got.err != nil || got.text != answer {
		t.Fatalf("%d of %d characters, %v", len(got.text), len(answer), got.err)
	}
	if len(requests) != 4 || got.output < 10_000 {
		t.Fatalf("%d requests, %d tokens counted", len(requests), got.output)
	}
}

// The case of a thinking model that spent the old 4,096 tokens before its
// first word.
func TestThinkingModelGetsRoomForItsAnswer(t *testing.T) {
	got, requests := askModel(t, llmtest.Model{Think: 5000, Answer: "The disk is full."}, nil)
	if got.err != nil || got.text != "The disk is full." || len(requests) != 1 {
		t.Fatalf("%q, %v after %d requests", got.text, got.err, len(requests))
	}
	got, requests = askModel(t, llmtest.Model{Think: 50_000, Answer: "The disk is full."}, nil)
	if got.err != nil || got.text != "The disk is full." || len(requests) != 2 || requests[1].Budget != 2*startReplyTokens {
		t.Fatalf("%q, %v after %+v", got.text, got.err, requests)
	}
}

func TestModelThatNeverGetsToItsAnswer(t *testing.T) {
	got, requests := askModel(t, llmtest.Model{Think: 5000, Answer: "Never."}, ceiling(4096))
	if !errors.Is(got.err, ErrReplyCut) || got.text != "" || len(requests) != maxStuckReplies+1 {
		t.Fatalf("%q, %v after %d requests", got.text, got.err, len(requests))
	}
}

func TestCutToolCallIsMadeAgain(t *testing.T) {
	input := `{"verbose":true,"note":"` + strings.Repeat("x", 80_000) + `"}`
	model := llmtest.Model{Think: 20_000, Steps: 1, Tool: "server_status", Input: func(int) string { return input }}
	got, requests := askModel(t, model, nil)
	if got.err != nil || len(got.calls) != 1 || string(got.calls[0].Input) != input {
		t.Fatalf("%d calls, %v", len(got.calls), got.err)
	}
	if len(requests) != 2 || got.dropped != 0 || len(got.started) != 2 || got.started[0] != got.started[1] || got.calls[0].ToolCallID != got.started[0] {
		t.Fatalf("%d requests, %d dropped, started %v", len(requests), got.dropped, got.started)
	}
	// Without more room the call can't be made. That is said plainly, also
	// when each try begins with the same short sentence.
	model.Before = "I'll save the file now. "
	got, requests = askModel(t, model, ceiling(startReplyTokens))
	if !errors.Is(got.err, ErrReplyCut) || len(got.calls) != 0 || got.dropped == 0 || len(requests) != maxStuckReplies+1 {
		t.Fatalf("%d calls, %d dropped, %v after %d requests", len(got.calls), got.dropped, got.err, len(requests))
	}
}

// A model that always finds something new to say, such as the next number, is
// stopped, too.
func TestEndlessReplyEnds(t *testing.T) {
	got, requests := askModel(t, llmtest.Model{Answer: words(1_000_000)}, ceiling(4096))
	if got.err != nil || len(requests) != maxReplyParts || len(got.text) < 4096*4*(maxReplyParts-1) {
		t.Fatalf("%d characters, %v after %d requests", len(got.text), got.err, len(requests))
	}
}

// A model that says the same thing for ever is stopped, and what it wrote
// stays.
func TestRepeatingReplyEnds(t *testing.T) {
	reply := &longReply{}
	client := NewClient(ClientOptions{Config: config.LLM{Enabled: true, BaseURL: "https://test.invalid", Model: "m"}})
	req := toolReq()
	req.MaxTokens = 4096
	for part := 1; ; part++ {
		reply.begin()
		reply.note(Event{Kind: EventTextDelta, Text: strings.Repeat("The same line again. ", 100)})
		more, err := client.goOn(client.config(), reply, toolReq(), &req)
		if err != nil || part > 2 {
			t.Fatalf("part %d: %v, %v", part, more, err)
		}
		if !more {
			if part != 2 {
				t.Fatalf("stopped after part %d", part)
			}
			return
		}
	}
}
