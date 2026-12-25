package agent

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/llm/llmtest"
)

func longLog(lines int) string {
	var b strings.Builder
	for i := range lines {
		fmt.Fprintf(&b, "line %d: all is well, größer als nötig\n", i)
	}
	return b.String()
}

// A long result is shown in part, and every word of it can be read and found.
func TestLongResultIsReadToItsEnd(t *testing.T) {
	log := longLog(2000) + "02:14 the service REFUSED the file\n" + longLog(2000)
	book := &resultBook{}
	first := book.show(llm.ToolResult{Name: "system_logs", Content: log})
	if len(first.Content) > maxToolOutputBytes+300 || !strings.Contains(first.Content, "result 1") || !strings.HasPrefix(log, first.Content[:maxToolOutputBytes-10]) {
		t.Fatalf("%d bytes shown: …%s", len(first.Content), first.Content[len(first.Content)-200:])
	}
	read := func(in map[string]any) string {
		t.Helper()
		if err := validateInput(book.tool().InputSchema, in); err != nil {
			t.Fatal(err)
		}
		out, err := book.tool().Execute(t.Context(), OwnerPrincipal(), in)
		if err != nil {
			t.Fatal(err)
		}
		return out.Data["text"].(string)
	}
	var all strings.Builder
	for all.Len() < len(log) {
		before := all.Len()
		text := read(map[string]any{"result": 1.0, "from": float64(before)})
		all.WriteString(text[:strings.LastIndex(text, "\n[")])
		if all.Len() == before {
			t.Fatal("reading stands still")
		}
	}
	if all.String() != log {
		t.Error("the parts are not the whole")
	}
	found := read(map[string]any{"result": 1.0, "find": "refused THE"})
	if !strings.Contains(found, "02:14 the service REFUSED the file") || !strings.Contains(found, "[1 matches") {
		t.Errorf("found %q", found)
	}
	many := read(map[string]any{"result": 1.0, "find": "line 17"})
	if !strings.Contains(many, "find again from position") {
		t.Errorf("many matches: %q", many[len(many)-200:])
	}
	if none := read(map[string]any{"result": 1.0, "find": "nowhere"}); !strings.Contains(none, "is not in result 1") {
		t.Errorf("nothing found: %q", none)
	}
	if text, err := book.read(1, -5, ""); err != nil || !strings.HasPrefix(text, "line 0:") {
		t.Errorf("a position before the start: %.40q, %v", text, err)
	}
	if _, err := book.tool().Execute(t.Context(), OwnerPrincipal(), map[string]any{"result": 2.0}); err == nil {
		t.Error("a result that is not there was read")
	}
}

// In a turn the model reads on by itself, and in the next one too.
func TestModelReadsOn(t *testing.T) {
	call := func(id, name, input string) []llm.Event {
		return []llm.Event{{Kind: llm.EventToolCallStart, ToolCallID: id, ToolName: name}, {Kind: llm.EventToolCall, ToolCallID: id, ToolName: name, Input: json.RawMessage(input)}}
	}
	model := &fakeModel{scripts: [][]llm.Event{
		call("a", "catalog_search", fmt.Sprintf(`{"title":%q}`, strings.Repeat("x", 30_000)+" needle")),
		call("b", readResultTool, `{"result":1,"find":"needle"}`),
		{{Kind: llm.EventTextDelta, Text: "Found."}},
		call("c", readResultTool, `{"result":1,"from":29000}`),
		{{Kind: llm.EventTextDelta, Text: "Read."}},
	}}
	fx := newFixture(t, model, Options{})
	emit, _ := fx.emitCollect()
	thread, _, err := fx.svc.RunTurn(t.Context(), fx.p, "", "Find it", TurnContext{}, emit)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fx.svc.RunTurn(t.Context(), fx.p, thread, "Read the end", TurnContext{}, emit); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{2, 4} {
		msgs := model.requests[i].Messages
		if got := msgs[len(msgs)-1].ToolResults[0]; got.IsError || !strings.Contains(got.Content, "needle") || strings.HasPrefix(got.Content, "{") {
			t.Errorf("request %d: %.200q", i, got.Content)
		}
	}
}

// A question that needs far more than the model holds at once is answered,
// whether or not the service says how much that is. No result is lost.
func TestSmallModelWorksThroughLongLogs(t *testing.T) {
	const answer = "The debrid service refused the file at 02:14."
	for _, tc := range []struct {
		name    string
		secret  bool
		context int
	}{{"known", false, 16_000}, {"found out by a refusal", true, 16_000}, {"very small", false, 8000}} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, requests := askServer(t, llmtest.Model{Context: tc.context, Secret: tc.secret, Steps: 30, Input: page, Answer: answer}, Options{},
				func(in map[string]any) map[string]any {
					return map[string]any{"page": in["page"], "lines": longLog(400)}
				})
			if got != answer {
				t.Fatalf("answer %q after %d requests", got, len(requests))
			}
			for i, r := range requests[1:] {
				if len(r.Results) > 0 && !strings.Contains(r.Results[len(r.Results)-1], "line 0") {
					t.Fatalf("request %d does not show the newest result: %.200q", i+1, r.Results[len(r.Results)-1])
				}
			}
			last := requests[len(requests)-1]
			if left := strings.Count(strings.Join(last.Results, "\n"), "Left out to save room"); left < 10 {
				t.Errorf("%d results left out", left)
			}
		})
	}
}

// Old exchanges go before the person's question does, and what stays is still a
// conversation services accept.
func TestFitKeepsQuestion(t *testing.T) {
	text := strings.Repeat("word ", 400)
	var msgs []llm.StreamMessage
	for i := range 6 {
		msgs = append(msgs, llm.StreamMessage{Role: "user", Content: fmt.Sprint("old question ", i, text)}, llm.StreamMessage{Role: "assistant", Content: text})
	}
	question := len(msgs)
	msgs = append(msgs, llm.StreamMessage{Role: "user", Content: "the question"})
	for i := range 6 {
		id := fmt.Sprint(i)
		msgs = append(msgs, llm.StreamMessage{Role: "assistant", Content: text, ToolCalls: []llm.ToolCall{{ID: id, Name: "a"}}},
			llm.StreamMessage{Role: "tool", ToolResults: []llm.ToolResult{{ToolCallID: id, Name: "a", Content: "{}"}}})
	}
	before := slices.Clone(msgs)
	for _, context := range []int{100_000, 8000, 5000, 3000, 1500} {
		req, at := llm.ToolRequest{Messages: msgs}, question
		(&resultBook{}).fit(&req, &at, room{context: context})
		if req.Messages[at].Content != "the question" {
			t.Fatalf("context %d: the question is not at %d", context, at)
		}
		if req.Messages[0].Role != "user" {
			t.Errorf("context %d begins with %s", context, req.Messages[0].Role)
		}
		for i, m := range req.Messages {
			if m.Role == "tool" && len(req.Messages[i-1].ToolCalls) == 0 {
				t.Errorf("context %d: a result without its call", context)
			}
		}
		if last := req.Messages[len(req.Messages)-1]; last.ToolResults[0].ToolCallID != "5" {
			t.Errorf("context %d: the newest round is gone", context)
		}
		if n := llm.EstimateTokens(req); context >= 3000 && n > context {
			t.Errorf("context %d: %d tokens", context, n)
		}
		if gone := len(req.Messages) < len(msgs); gone != strings.Contains(req.System, "left out") {
			t.Errorf("context %d: the model is not told", context)
		}
	}
	if len(msgs) != len(before) || msgs[0].Content != before[0].Content {
		t.Error("the conversation itself changed")
	}
}

// Where the reading tool is not offered, no note sends the model to it.
func TestNotesWithoutReadingTool(t *testing.T) {
	for _, off := range []bool{false, true} {
		book := &resultBook{off: off}
		req := llm.ToolRequest{Messages: []llm.StreamMessage{{Role: "user", Content: "the question"}}}
		for i := range 4 {
			id := fmt.Sprint(i)
			req.Messages = append(req.Messages, llm.StreamMessage{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Name: "a"}}},
				llm.StreamMessage{Role: "tool", ToolResults: []llm.ToolResult{book.show(llm.ToolResult{ToolCallID: id, Name: "a", Content: longLog(800)})}})
		}
		question := 0
		book.fit(&req, &question, room{context: 8000})
		var all strings.Builder
		for _, m := range req.Messages {
			for _, r := range m.ToolResults {
				all.WriteString(r.Content)
			}
		}
		if !strings.Contains(all.String(), "Left out to save room") || strings.Contains(all.String(), readResultTool) == off {
			t.Errorf("reading tool off %v: %.300q", off, all.String())
		}
	}
}

// Calls that came whole before the answer ended are closed in the console.
func TestCallsBeforeTheEndAreClosed(t *testing.T) {
	for _, end := range []error{llm.ErrAnswerLimit, llm.ErrReplyCut} {
		model := &fakeModel{scripts: [][]llm.Event{{
			{Kind: llm.EventToolCallStart, ToolCallID: "a", ToolName: "server_status"},
			{Kind: llm.EventToolCall, ToolCallID: "a", ToolName: "server_status", Input: json.RawMessage("{}")},
			{Kind: llm.EventError, Err: end},
		}}}
		fx := newFixture(t, model, Options{})
		emit, chunks := fx.emitCollect()
		if _, _, err := fx.svc.RunTurn(t.Context(), fx.p, "", "How is it?", TurnContext{}, emit); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(*chunks, func(c Chunk) bool { return c["type"] == "tool-output-error" && c["toolCallId"] == "a" }) {
			t.Errorf("%v: the step stays open", end)
		}
	}
}
