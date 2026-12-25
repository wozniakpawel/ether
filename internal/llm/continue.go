package llm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

// ErrReplyCut reports a model that reaches its reply limit again and again
// without getting any further.
var ErrReplyCut = errors.New("the model reaches its reply limit before it can answer")

// ErrAnswerLimit reports an answer that ended at the owner's own limit
// (config.LLM.AnswerTokens).
var ErrAnswerLimit = errors.New("the answer reached the limit set for one answer")

// A reply that the length limit cuts off goes on by itself. Text continues
// where it stopped. A tool call cannot, because half its arguments are of no
// use, so the model makes it again with more room or in smaller steps.
const (
	continueText  = "Your reply was cut off by a length limit. Continue exactly where it stopped. Do not repeat anything and do not mention the interruption."
	repeatCall    = "Your reply was cut off by a length limit. These tool calls did not run: %s. Make them again, completely."
	splitCall     = "Your reply was cut off by a length limit after %d characters. These tool calls did not run: %s. Do the same work with smaller inputs, in several calls."
	answerBriefly = "Your last attempt used up its whole length before the answer began. Think only briefly, then answer."
)

const (
	// maxStuckReplies is how often a reply may be cut off in a row without
	// getting any further.
	maxStuckReplies = 2
	// maxReplyParts ends a reply that always finds something more to say.
	maxReplyParts = 10
)

// longReply collects one reply over all its parts.
type longReply struct {
	text    strings.Builder
	part    strings.Builder   // text of the current part
	open    []Event           // calls that have begun and not ended
	size    int               // characters of their arguments
	renamed map[string]string // a repeated call keeps the ID the reader knows
	dropped []Event           // calls that were cut off, oldest first
	output  int               // tokens of the finished parts
	last    int               // tokens of the current part
	stuck   int
	parts   int
}

func (r *longReply) begin() {
	r.parts++
	r.output += r.last
	r.last = 0
	r.part.Reset()
	r.open, r.size, r.renamed = nil, 0, map[string]string{}
}

// note records an event and gives it the form the reader of the whole reply
// expects.
func (r *longReply) note(ev Event) Event {
	switch ev.Kind {
	case EventTextDelta:
		r.part.WriteString(ev.Text)
	case EventToolCallStart:
		for i, old := range r.dropped {
			if old.ToolName == ev.ToolName {
				r.renamed[ev.ToolCallID] = old.ToolCallID
				r.dropped = append(r.dropped[:i:i], r.dropped[i+1:]...)
				break
			}
		}
	case EventUsage:
		if ev.OutputTokens > 0 {
			r.last = ev.OutputTokens
			ev.OutputTokens += r.output
		}
	}
	if id := r.renamed[ev.ToolCallID]; id != "" {
		ev.ToolCallID = id
	}
	switch ev.Kind {
	case EventToolCallStart:
		r.open = append(r.open, Event{ToolCallID: ev.ToolCallID, ToolName: ev.ToolName})
	case EventToolCallDelta:
		r.size += len(ev.InputDelta)
	case EventToolCall:
		r.open = slices.DeleteFunc(r.open, func(call Event) bool { return call.ToolCallID == ev.ToolCallID })
	}
	return ev
}

// circles reports text that only says again what the reply already says.
func (r *longReply) circles() bool {
	const tail = 400
	part := strings.TrimSpace(r.part.String())
	return len(part) >= tail && strings.Contains(r.text.String(), part[len(part)-tail:])
}

// stream runs one part of the reply and passes its events on.
func (r *longReply) stream(ctx context.Context, out chan<- Event, run func(chan<- Event) error) error {
	r.begin()
	part := make(chan Event, 32)
	done := make(chan error, 1)
	go func() {
		err := run(part)
		close(part)
		done <- err
	}()
	for ev := range part {
		sendEvent(ctx, out, r.note(ev))
	}
	return <-done
}

// goOn turns the request for a reply that was cut off into the one for its
// next part. It returns false when the reply is complete after all, or when
// the model gets no further.
func (c *Client) goOn(cfg config.LLM, r *longReply, original ToolRequest, req *ToolRequest) (bool, error) {
	circles := r.circles()
	wrote := strings.TrimSpace(r.part.String()) != ""
	r.text.WriteString(r.part.String())
	if cfg.AnswerTokens > 0 {
		if r.last == 0 {
			r.last = req.MaxTokens // not told, but the part was cut off there
		}
		if cfg.AnswerTokens -= r.output + r.last; cfg.AnswerTokens < config.MinAnswerTokens {
			r.dropped = append(r.dropped, r.open...)
			return false, ErrAnswerLimit
		}
		// The next part gets what is left of the whole.
		req.MaxTokens = ownerLimit(cfg, req.MaxTokens)
	}
	if len(r.open) == 0 && (circles || r.parts >= maxReplyParts) {
		return false, nil // what it wrote stays
	}
	room := c.moreRoom(cfg, req.MaxTokens, estimateTokens(*req))
	switch {
	case room > 0:
	case len(r.open) > 0 || !wrote:
		// The same sentence before a call that never fits is no progress.
		r.stuck++
	default:
		r.stuck = 0
	}
	r.dropped = append(r.dropped, r.open...)
	if r.stuck > maxStuckReplies || r.parts >= maxReplyParts {
		return false, ErrReplyCut
	}
	nudge := ""
	if len(r.open) > 0 {
		names := make([]string, len(r.open))
		for i, call := range r.open {
			names[i] = call.ToolName
		}
		nudge = fmt.Sprintf(repeatCall, strings.Join(names, ", "))
		if room == 0 {
			nudge = fmt.Sprintf(splitCall, r.size, strings.Join(names, ", "))
		}
	}
	switch {
	case nudge != "":
		req.MaxTokens = max(req.MaxTokens, room)
	case wrote:
		nudge = continueText
	case room > 0:
		req.MaxTokens = room // the same question with more room to think
	default:
		nudge, req.lowEffort = answerBriefly, true
	}
	req.Messages = original.Messages[:len(original.Messages):len(original.Messages)]
	if text := strings.TrimSpace(r.text.String()); text != "" {
		req.Messages = append(req.Messages, StreamMessage{Role: "assistant", Content: text})
		if nudge == "" {
			nudge = continueText
		}
	}
	if nudge != "" {
		req.Messages = append(req.Messages, StreamMessage{Role: "user", Content: nudge})
	}
	return true, nil
}
