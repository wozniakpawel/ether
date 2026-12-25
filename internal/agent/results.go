package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// Nothing of a tool's result is lost to the model. A long one is shown by its
// first part, and when the conversation grows larger than the model can hold,
// older results give way to a short note. Either way the model can read on, or
// search in the whole of it, with readResultTool.
const readResultTool = "tool_result_read"

const (
	// maxToolOutputBytes is the first part of a result.
	maxToolOutputBytes = 16 << 10
	// A look has nine roles, and later scenes must not be missing.
	maxStyleToolOutputBytes = 64 << 10
	// smallestPart is the least a small model gets to see at once.
	smallestPart = 2 << 10
	// A result this short is not worth a note in its place.
	keepWhole     = 600
	findAround    = 200 // bytes shown on each side of a match
	maxFindShown  = 12
	olderLeftOut  = "[Left out to save room, %d characters. Read it again with " + readResultTool + ", result %d.]"
	resultLeftOut = "[Left out to save room.]"
	readLeftOut   = "[Left out to save room. Call " + readResultTool + " again if you need it.]"
	inputLeftOut  = `{"note":"left out to save room"}`
	roundsLeftOut = "\n\nEarlier parts of this conversation were left out to save room."
)

// resultBook has the tool results of one conversation in full, numbered from 1.
type resultBook struct {
	texts []string
	part  int // the first part of a result, in bytes
	off   bool
}

// show keeps a result and returns what the model sees of it.
func (b *resultBook) show(r llm.ToolResult) llm.ToolResult {
	limit := maxToolOutputBytes
	if r.Name == "look_draft" || r.Name == "livetv_look_draft" {
		limit = maxStyleToolOutputBytes
	} else if b.part > 0 {
		limit = min(limit, b.part)
	}
	if r.Name == readResultTool && !r.IsError {
		r.Content = plainText(r.Content)
		return r
	}
	b.texts = append(b.texts, r.Content)
	r.Ref = len(b.texts)
	r.Content = b.first(r, limit)
	return r
}

// plainText is a read result as it was, not packed into JSON once more.
func plainText(content string) string {
	var out struct {
		Text string `json:"text"`
	}
	if json.Unmarshal([]byte(content), &out) != nil || out.Text == "" {
		return content
	}
	return out.Text
}

// first is the first part of result r, with a word on how to get the rest.
func (b *resultBook) first(r llm.ToolResult, limit int) string {
	whole := b.texts[r.Ref-1]
	if len(whole) <= limit {
		return whole
	}
	shown := string(textclip.Bytes([]byte(whole), limit))
	if b.off {
		return shown + "…[truncated]"
	}
	return fmt.Sprintf("%s\n[This is result %d up to position %d of %d. Read on from there, or find a word in all of it, with %s.]",
		shown, r.Ref, len(shown), len(whole), readResultTool)
}

// tool reads the kept results.
func (b *resultBook) tool() tools.Tool {
	return tools.Tool{
		Name: readResultTool, Title: "Read more of a result",
		Description: "Read more of an earlier tool result that was shown in part or left out to save room. Give its number, and either the position to read from or a text to find in it.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"result":{"type":"integer","minimum":1,"description":"the number of the result"},"from":{"type":"integer","minimum":0,"description":"position to read from, 0 is the start"},"find":{"type":"string","description":"text to find, upper and lower case count the same"}},"required":["result"],"additionalProperties":false}`),
		ReadOnly:    true, Audience: tools.AudienceOwner, Owner: "builtin",
		Execute: func(_ context.Context, _ tools.Principal, in map[string]any) (tools.Result, error) {
			number, _ := in["result"].(float64)
			from, _ := in["from"].(float64)
			find, _ := in["find"].(string)
			if number < 1 || int(number) > len(b.texts) {
				return tools.Result{}, tools.Userf("There is no result with this number.")
			}
			text, err := b.read(int(number), int(from), find)
			if err != nil {
				return tools.Result{}, err
			}
			return tools.Result{Data: map[string]any{"text": text}}, nil
		},
	}
}

func (b *resultBook) read(number, from int, find string) (string, error) {
	whole := b.texts[number-1]
	limit := maxToolOutputBytes
	if b.part > 0 {
		limit = min(limit, b.part)
	}
	from = max(0, from)
	if from > len(whole) {
		return "", tools.Userf("Result %d ends at position %d.", number, len(whole))
	}
	for from > 0 && from < len(whole) && !utf8.RuneStart(whole[from]) {
		from--
	}
	if find = strings.TrimSpace(find); find != "" {
		return findIn(whole, number, from, find, limit), nil
	}
	shown := string(textclip.Bytes([]byte(whole[from:]), limit))
	end := from + len(shown)
	if end == len(whole) {
		return fmt.Sprintf("%s\n[The end of result %d.]", shown, number), nil
	}
	return fmt.Sprintf("%s\n[Result %d, position %d to %d of %d.]", shown, number, from, end, len(whole)), nil
}

// findIn lists the places of find in whole from a position on, with the text
// around them.
func findIn(whole string, number, from int, find string, limit int) string {
	// ToLower can change the length of a few letters, and positions must hold.
	low, want := strings.Map(lowerSameSize, whole), strings.Map(lowerSameSize, find)
	var out strings.Builder
	total, shown, last, next := 0, 0, 0, 0
	for at := from; at < len(low); {
		i := strings.Index(low[at:], want)
		if i < 0 {
			break
		}
		i += at
		at = i + len(want)
		total++
		if shown > 0 && i < last {
			continue // already in the text around the one before
		}
		if shown >= maxFindShown || out.Len() >= limit {
			if next == 0 {
				next = i
			}
			continue
		}
		start, end := max(0, i-findAround), min(len(whole), at+findAround)
		for start > 0 && !utf8.RuneStart(whole[start]) {
			start--
		}
		for end < len(whole) && !utf8.RuneStart(whole[end]) {
			end++
		}
		fmt.Fprintf(&out, "position %d: %s\n", i, whole[start:end])
		shown, last = shown+1, end
	}
	switch {
	case total == 0:
		return fmt.Sprintf("[%q is not in result %d from position %d on.]", find, number, from)
	case next > 0:
		fmt.Fprintf(&out, "[%d matches in result %d. For more, find again from position %d.]", total, number, next)
	default:
		fmt.Fprintf(&out, "[%d matches in result %d, all shown.]", total, number)
	}
	return out.String()
}

func lowerSameSize(r rune) rune {
	if low := []rune(strings.ToLower(string(r))); len(low) == 1 && utf8.RuneLen(low[0]) == utf8.RuneLen(r) {
		return low[0]
	}
	return r
}

// room is how many tokens the model holds, as far as Ether knows, and how its
// own count compares with Ether's.
type room struct {
	context int
	scale   float64
}

func (m room) tokens(req llm.ToolRequest) int {
	n := llm.EstimateTokens(req)
	if m.scale > 0 {
		n = int(float64(n) * m.scale)
	}
	return n
}

// learn compares the estimate for a request with the number the service gave.
func (m *room) learn(estimate, reported int) {
	if estimate > 0 && reported > 0 {
		m.scale = min(3, max(0.5, float64(reported)/float64(estimate)))
	}
}

// fit makes a request smaller when it leaves the model no room to answer. The
// newest results go last and the person's question never does. It clears more
// than it has to, so that it does not run again at every step, which would also
// cost the service's cache of the conversation.
// question is where that stands in the messages.
func (b *resultBook) fit(req *llm.ToolRequest, question *int, m room) {
	if m.context <= 0 || len(req.Messages) == 0 {
		return
	}
	full := m.context - min(m.context/3, 16_384)
	if m.tokens(*req) <= full {
		return
	}
	enough := full * 3 / 5
	req.Messages = slices.Clone(req.Messages)
	over := func(goal int) bool { return m.tokens(*req) > goal }
	last := len(req.Messages) - 1
	for last >= 0 && req.Messages[last].Role != "tool" {
		last--
	}
	for i := range req.Messages {
		if i >= last || !over(enough) {
			break
		}
		if req.Messages[i].Role == "tool" {
			b.shorten(&req.Messages[i], 0)
		}
	}
	for i := range req.Messages {
		if i >= last-1 || !over(enough) {
			break
		}
		shortenCalls(&req.Messages[i])
	}
	for part := b.partSize(); last >= 0 && part >= keepWhole && over(full); part /= 2 {
		b.shorten(&req.Messages[last], part)
	}
	for over(full) && dropOldest(req, question) {
	}
}

func (b *resultBook) partSize() int {
	if b.part > 0 {
		return b.part
	}
	return maxToolOutputBytes
}

// shorten cuts the results of a message to part bytes, or to a note.
func (b *resultBook) shorten(msg *llm.StreamMessage, part int) {
	msg.ToolResults = slices.Clone(msg.ToolResults)
	for i := range msg.ToolResults {
		r := &msg.ToolResults[i]
		switch {
		case len(r.Content) <= max(keepWhole, part):
		case b.off:
			if r.Content = resultLeftOut; part > 0 && r.Ref > 0 {
				r.Content = b.first(*r, part)
			}
		case r.Ref == 0:
			r.Content = readLeftOut
		case part > 0:
			r.Content = b.first(*r, part)
		default:
			r.Content = fmt.Sprintf(olderLeftOut, len(b.texts[r.Ref-1]), r.Ref)
		}
	}
}

func shortenCalls(msg *llm.StreamMessage) {
	for i := range msg.ToolCalls {
		if len(msg.ToolCalls[i].Input) > 4*keepWhole {
			msg.ToolCalls = slices.Clone(msg.ToolCalls)
			msg.ToolCalls[i].Input = json.RawMessage(inputLeftOut)
		}
	}
}

// dropOldest takes out the oldest exchange before the question, or the oldest
// round after it. The newest round stays.
func dropOldest(req *llm.ToolRequest, question *int) bool {
	from, to := 0, 1
	if *question > 0 {
		for to < *question && req.Messages[to].Role != "user" {
			to++
		}
		*question -= to
	} else {
		from, to = 1, 3
		if len(req.Messages) < 5 || req.Messages[1].Role != "assistant" {
			return false
		}
	}
	req.Messages = slices.Delete(req.Messages, from, to)
	if !strings.HasSuffix(req.System, roundsLeftOut) {
		req.System += roundsLeftOut
	}
	return true
}

// maxTooLong is how often in a row a question the service finds too long is
// made shorter.
const maxTooLong = 4

// modelRoom asks the model's service how much it holds.
func modelRoom(ctx context.Context, model Model) room {
	if m, ok := model.(interface {
		Limits(context.Context) llm.ModelLimits
	}); ok {
		return room{context: m.Limits(ctx).Context}
	}
	return room{}
}

// tooLong takes a refusal of a request of estimate tokens into account.
func (m *room) tooLong(ctx context.Context, model Model, estimate int) {
	known := modelRoom(ctx, model).context // the refusal may have named it
	scale := max(m.scale, 1)
	fits := int(float64(estimate) * scale * 3 / 4)
	if known <= 0 || known >= fits {
		known = fits
	}
	m.context = known
}
