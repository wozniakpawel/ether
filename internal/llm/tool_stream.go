package llm

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

var (
	errStreamInterrupted = errors.New("the model reply ended before it was complete")
	errStreamIncomplete  = errors.New("the model could not finish its reply")
	errToolArguments     = errors.New("the model sent incomplete or invalid tool arguments")
	errToolConflict      = errors.New("the model sent conflicting tool arguments")
)

// madeUpCallID names a call for services that do not. The name has to be new in
// the whole conversation, because the console and the history go by it.
func madeUpCallID(index int) string {
	return fmt.Sprintf("call_%d_%s", index, rand.Text()[:8])
}

type streamedToolCall struct {
	id, name, fallbackID string
	started              bool
	initial, signature   string
	args                 strings.Builder
	snapshot             string
}

type toolStream struct {
	ctx   context.Context
	out   chan<- Event
	calls map[int]*streamedToolCall
	order []int
	done  bool
	err   error
}

func (s *toolStream) call(index int) *streamedToolCall {
	if s.calls == nil {
		s.calls = make(map[int]*streamedToolCall)
	}
	if call := s.calls[index]; call != nil {
		return call
	}
	call := &streamedToolCall{}
	s.calls[index] = call
	s.order = append(s.order, index)
	return call
}

func (s *toolStream) emit(event Event) {
	sendEvent(s.ctx, s.out, event)
}

func (s *toolStream) input(call *streamedToolCall, id, name, delta string) {
	// Wait for the provider's identity before publishing buffered fragments.
	if !call.started {
		if id != "" {
			call.id = id
		}
		if name != "" {
			call.name = name
		}
	}
	call.args.WriteString(delta)
	if !call.started {
		if call.id == "" || call.name == "" {
			return
		}
		call.started = true
		s.emit(Event{Kind: EventToolCallStart, ToolCallID: call.id, ToolName: call.name})
		delta = call.args.String()
	}
	if delta != "" {
		s.emit(Event{Kind: EventToolCallDelta, ToolCallID: call.id, ToolName: call.name, InputDelta: delta})
	}
}

func toolArgumentObject(raw string) map[string]any {
	if !json.Valid([]byte(raw)) {
		return nil
	}
	// Compare complete objects without rounding large JSON numbers.
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	var object map[string]any
	if d.Decode(&object) != nil {
		return nil
	}
	return object
}

func (call *streamedToolCall) setSnapshot(raw string) error {
	if raw == "" {
		return nil
	}
	object := toolArgumentObject(raw)
	if object == nil {
		return errToolArguments
	}
	if call.snapshot != "" && !reflect.DeepEqual(toolArgumentObject(call.snapshot), object) {
		return errToolConflict
	}
	call.snapshot = raw
	return nil
}

func (call *streamedToolCall) arguments() (json.RawMessage, error) {
	raw := call.args.String()
	if call.snapshot != "" {
		if object := toolArgumentObject(raw); object != nil && !reflect.DeepEqual(object, toolArgumentObject(call.snapshot)) {
			return nil, errToolConflict
		}
		raw = call.snapshot
	} else if raw == "" {
		raw = call.initial
	}
	if raw == "" {
		raw = "{}"
	}
	if toolArgumentObject(raw) == nil {
		return nil, errToolArguments
	}
	return json.RawMessage(raw), nil
}

func streamTokenLimit(reason string) bool {
	switch strings.ToLower(reason) {
	case "length", "max_tokens", "max_output_tokens":
		return true
	default:
		return false
	}
}

func (s *toolStream) finishReason(reason string) {
	if streamTokenLimit(reason) {
		s.err = errTruncated
	} else if reason != "" {
		s.done = true
	}
}

func (s *toolStream) finish(scanErr error) error {
	switch {
	case s.err != nil:
		return s.err
	case scanErr != nil:
		return scanErr
	case s.ctx.Err() != nil:
		return s.ctx.Err()
	case !s.done:
		return errStreamInterrupted
	}
	events := make([]Event, 0, len(s.order))
	ids := make(map[string]bool, len(s.order))
	for _, index := range s.order {
		call := s.calls[index]
		if call.id == "" {
			call.id = call.fallbackID
		}
		if call.id == "" {
			call.id = madeUpCallID(index)
		}
		if call.name == "" || ids[call.id] {
			return errors.New("the model sent an invalid tool call")
		}
		ids[call.id] = true
		args, err := call.arguments()
		if err != nil {
			return err
		}
		events = append(events, Event{Kind: EventToolCall, ToolCallID: call.id, ToolName: call.name, Input: args, Signature: call.signature})
	}
	for i, event := range events {
		call := s.calls[s.order[i]]
		if !call.started {
			s.emit(Event{Kind: EventToolCallStart, ToolCallID: call.id, ToolName: call.name})
			s.emit(Event{Kind: EventToolCallDelta, ToolCallID: call.id, ToolName: call.name, InputDelta: string(event.Input)})
		}
		s.emit(event)
	}
	return nil
}
