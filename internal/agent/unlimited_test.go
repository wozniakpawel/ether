package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/llm/llmtest"
)

// askServer runs one question against a model server through Ether's real
// client. logs answers the log tool.
func askServer(t *testing.T, model llmtest.Model, opts Options, logs func(input map[string]any) map[string]any) (string, []Chunk, []llmtest.Request) {
	t.Helper()
	model.Name, model.Tool = "m", "system_logs"
	fake := &llmtest.Server{Model: model}
	server := httptest.NewServer(fake)
	defer server.Close()
	client := llm.NewClient(llm.ClientOptions{Config: config.LLM{Enabled: true, BaseURL: server.URL, Model: "m"}, HTTPClient: server.Client()})
	opts.Model = client
	fx := newFixture(t, &fakeModel{}, opts)
	if err := fx.svc.catalogue.Register(tools.Tool{Name: "system_logs", Title: "Logs", Description: "Read the server log",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"page":{"type":"integer"}}}`),
		ReadOnly:    true, Audience: tools.AudienceOwner, Owner: "builtin",
		Execute: func(_ context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			return tools.Result{Data: logs(in)}, nil
		}}); err != nil {
		t.Fatal(err)
	}
	emit, chunks := fx.emitCollect()
	if _, _, err := fx.svc.RunTurn(t.Context(), fx.p, "", "Why did playback stop last night?", TurnContext{}, emit); err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for _, c := range *chunks {
		switch c["type"] {
		case "text-delta":
			text.WriteString(c["delta"].(string))
		case "error":
			t.Fatalf("the turn failed: %v", c)
		}
	}
	return text.String(), *chunks, fake.Requests()
}

func page(step int) string { return fmt.Sprintf(`{"page":%d}`, step) }

// The owner's case: a model that thinks longer than the old reply limit and a
// question that needs 30 looks at the log.
func TestQuestionThatNeedsThirtyRounds(t *testing.T) {
	const answer = "The debrid service refused the file at 02:14."
	got, chunks, requests := askServer(t, llmtest.Model{Think: 5000, Steps: 30, Input: page, Answer: answer}, Options{},
		func(in map[string]any) map[string]any {
			return map[string]any{"lines": fmt.Sprintf("page %v: %s", in["page"], strings.Repeat("entry ", 400))}
		})
	if got != answer || len(requests) != 31 {
		t.Fatalf("answer %q after %d rounds", got, len(requests))
	}
	for _, c := range chunks {
		if c["type"] == workLimitPartType {
			t.Fatal("the person was told about a work limit")
		}
	}
}

func TestCallsInCirclesEndWithAnswer(t *testing.T) {
	const answer = "The log says nothing about last night."
	got, _, requests := askServer(t, llmtest.Model{Steps: 1000, Answer: answer}, Options{},
		func(map[string]any) map[string]any { return map[string]any{"lines": "nothing"} })
	if got != answer && got != circleNote {
		t.Fatalf("answer %q", got)
	}
	if len(requests) != circleCalls+1 {
		t.Fatalf("%d rounds, want %d", len(requests), circleCalls+1)
	}
}

func TestOwnerCapStillEndsTurn(t *testing.T) {
	_, chunks, requests := askServer(t, llmtest.Model{Steps: 30, Input: page}, Options{TokenBudget: 3000},
		func(map[string]any) map[string]any { return map[string]any{"lines": strings.Repeat("entry ", 400)} })
	notice := false
	for _, c := range chunks {
		notice = notice || c["type"] == workLimitPartType
	}
	if !notice || len(requests) > 10 {
		t.Fatalf("notice=%v after %d rounds", notice, len(requests))
	}
}

func round(name, input, content string) ([]llm.ToolCall, []llm.ToolResult) {
	return []llm.ToolCall{{ID: "c", Name: name, Input: json.RawMessage(input)}},
		[]llm.ToolResult{{ToolCallID: "c", Name: name, Content: content}}
}

func TestCircleGuard(t *testing.T) {
	now := time.Now()
	type look struct{ name, input, content string }
	run := func(looks ...look) (pauses []time.Duration, end int) {
		var g circleGuard
		at := now
		for i, l := range looks {
			calls, results := round(l.name, l.input, l.content)
			pause, circling := g.step(calls, results, at)
			if circling {
				return pauses, i + 1
			}
			pauses = append(pauses, pause)
			at = at.Add(pause + time.Second)
		}
		return pauses, 0
	}
	repeat := func(n int, l look) (looks []look) {
		for range n {
			looks = append(looks, l)
		}
		return looks
	}
	a, b := look{"a", "{}", `{"x":1}`}, look{"b", "{}", `{"y":1}`}
	if _, end := run(a, a, a); end != 3 {
		t.Errorf("the same call three times ended at %d", end)
	}
	if _, end := run(a, b, a, b, a, b, a, b); end != 6 {
		t.Errorf("two calls in turn ended at %d", end)
	}
	if _, end := run(a, a, b, a, a, look{"c", "{}", "{}"}, a, a); end != 0 {
		t.Errorf("calls with something new in between ended at %d", end)
	}
	if _, end := run(a, look{"a", `{"page":2}`, `{"x":1}`}, look{"a", `{"page":3}`, `{"x":1}`}, look{"a", `{"page":4}`, `{"x":1}`}); end != 0 {
		t.Errorf("other inputs ended at %d", end)
	}
	// Each approval card has an ID of its own.
	if _, end := run(look{"w", "{}", `{"status":"pending_approval","approvalId":"1"}`}, look{"w", "{}", `{"status":"pending_approval","approvalId":"2"}`}, look{"w", "{}", `{"status":"pending_approval","approvalId":"3"}`}); end != 3 {
		t.Errorf("the same proposal ended at %d", end)
	}
	// Waiting for a scan pauses, longer each time, and does not end the turn.
	scan := look{"scan", "{}", `{"status":"running"}`}
	pauses, end := run(repeat(20, scan)...)
	if end != 0 || pauses[0] != 0 || pauses[1] != 2*time.Second || pauses[19] != longestPause {
		t.Errorf("a running scan: pauses %v, ended at %d", pauses, end)
	}
	if _, end := run(repeat(200, scan)...); end == 0 {
		t.Error("a state that never changes held the turn for ever")
	}
	// A result that differs each time slows down, too.
	var changing []look
	for i := range 6 {
		changing = append(changing, look{"up", "{}", fmt.Sprintf(`{"uptime":%d}`, i)})
	}
	if pauses, end := run(changing...); end != 0 || pauses[2] != 0 || pauses[3] == 0 {
		t.Errorf("a changing result: pauses %v, ended at %d", pauses, end)
	}
	for i := range 200 {
		changing = append(changing, look{"up", "{}", fmt.Sprintf(`{"uptime":%d}`, 100+i)})
	}
	if pauses, end := run(changing...); end == 0 || end > 70 {
		t.Errorf("a clock was asked %d times, ended at %d", len(pauses), end)
	}
	// Reading a draft again after changing it is no waiting.
	var edits []look
	for i := range 8 {
		edits = append(edits, look{"save", fmt.Sprintf(`{"v":%d}`, i), "{}"}, look{"read", "{}", fmt.Sprintf(`{"v":%d}`, i)})
	}
	pauses, end = run(edits...)
	for _, pause := range pauses {
		if pause != 0 || end != 0 {
			t.Fatalf("editing: pauses %v, ended at %d", pauses, end)
		}
	}
}

// Stop works at once while the turn waits for something to change.
func TestStopDuringPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripts := make([][]llm.Event, 0, 10)
		for i := range 10 {
			scripts = append(scripts, callEv(fmt.Sprintf("c%d", i), "scan_state", `{}`))
		}
		model := &fakeModel{scripts: scripts}
		fx := newFixture(t, model, Options{})
		if err := fx.svc.catalogue.Register(tools.Tool{Name: "scan_state", Title: "Scan", Description: "Scan", InputSchema: json.RawMessage(`{"type":"object"}`),
			ReadOnly: true, Audience: tools.AudienceOwner, Owner: "builtin",
			Execute: func(context.Context, tools.Principal, map[string]any) (tools.Result, error) {
				return tools.Result{Data: map[string]any{"status": "running"}}, nil
			}}); err != nil {
			t.Fatal(err)
		}
		emit, _ := fx.emitCollect()
		turn := make(chan string, 1)
		began := time.Now()
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			_, _, _ = fx.svc.RunTurn(t.Context(), fx.p, "", "wait for the scan", TurnContext{}, func(c Chunk) error {
				if c["type"] == "start" {
					turn <- c["messageId"].(string)
				}
				return emit(c)
			})
		}()
		id := <-turn
		time.Sleep(3 * time.Second) // inside the second pause
		if !fx.svc.CancelTurn(id) {
			t.Error("no turn to stop")
		}
		<-ended
		if took := time.Since(began); took != 3*time.Second {
			t.Fatalf("stopped after %s", took)
		}
	})
}

// Two calls in turn that always say something new are work, but after two
// hours Ether asks whether somebody is still there. The answer goes on.
func TestTurnAsksAfterTwoHours(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scripts := make([][]llm.Event, 0, 200)
		for i := range 200 {
			scripts = append(scripts, callEv(fmt.Sprintf("c%d", i), "slow_look", fmt.Sprintf(`{"n":%d}`, i)))
		}
		model := &fakeModel{scripts: scripts}
		fx := newFixture(t, model, Options{})
		if err := fx.svc.catalogue.Register(tools.Tool{Name: "slow_look", Title: "Look", Description: "Look",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}}}`),
			ReadOnly:    true, Audience: tools.AudienceOwner, Owner: "builtin",
			Execute: func(_ context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
				time.Sleep(5 * time.Minute)
				return tools.Result{Data: in}, nil
			}}); err != nil {
			t.Fatal(err)
		}
		emit, chunks := fx.emitCollect()
		began := time.Now()
		thread, _, err := fx.svc.RunTurn(t.Context(), fx.p, "", "look at everything", TurnContext{}, emit)
		if err != nil {
			t.Fatal(err)
		}
		asked := false
		for _, c := range *chunks {
			asked = asked || c["delta"] == stillThere
		}
		if took := time.Since(began); !asked || took != longestTurn || model.calls != 24 {
			t.Fatalf("asked=%v after %s and %d rounds", asked, took, model.calls)
		}
		model.scripts = [][]llm.Event{{{Kind: llm.EventTextDelta, Text: "Done."}}}
		if _, _, err := fx.svc.RunTurn(t.Context(), fx.p, thread, "yes", TurnContext{}, emit); err != nil {
			t.Fatal(err)
		}
		last := model.requests[len(model.requests)-1].Messages
		found := false
		for _, m := range last {
			found = found || strings.Contains(m.Content, stillThere)
		}
		if !found || last[len(last)-1].Content != "yes" {
			t.Fatalf("the model does not know what it asked: %+v", last[max(0, len(last)-2):])
		}
	})
}

// The owner's limit holds for the whole answer, over all its rounds. What was
// found stays, and so does a card that waits for the owner.
func TestAnswerLimitHoldsOverAllRounds(t *testing.T) {
	const limit = 4000
	model := llmtest.Model{Name: "m", Tool: "release_block", Think: 1500, Steps: 20,
		Input: func(step int) string { return fmt.Sprintf(`{"title":"release %d"}`, step) }}
	fake := &llmtest.Server{Model: model}
	server := httptest.NewServer(fake)
	defer server.Close()
	client := llm.NewClient(llm.ClientOptions{Config: config.LLM{Enabled: true, BaseURL: server.URL, Model: "m", AnswerTokens: limit}, HTTPClient: server.Client()})
	fx := newFixture(t, &fakeModel{}, Options{Model: client})
	fx.svc.model = client
	emit, chunks := fx.emitCollect()
	thread, _, err := fx.svc.RunTurn(t.Context(), fx.p, "", "Block them", TurnContext{}, emit)
	if err != nil {
		t.Fatal(err)
	}
	requests := fake.Requests()
	if len(requests) != 3 {
		t.Errorf("%d rounds, want the limit to end the third", len(requests))
	}
	left := limit
	for i, r := range requests {
		if r.Budget > left {
			t.Errorf("round %d may write %d tokens, %d are left", i+1, r.Budget, left)
		}
		left -= 1500
	}
	msgs, err := fx.store.AllMessages(t.Context(), thread)
	if err != nil {
		t.Fatal(err)
	}
	answer := string(msgs[len(msgs)-1].Parts)
	if !strings.Contains(answer, answerLimitNote) || strings.Contains(answer, `"turnStatus":"error"`) {
		t.Errorf("the end is not told: %s", answer)
	}
	if n := strings.Count(answer, `"type":"approval-request"`); n != 2 {
		t.Errorf("%d cards stay, want 2", n)
	}
	for _, c := range *chunks {
		if c["type"] == "error" {
			t.Errorf("shown as a failure: %v", c)
		}
	}
}
