package agent

import (
	"regexp"
	"time"

	"github.com/braedonsaunders/ether/internal/llm"
)

// A turn has no fixed number of rounds. It ends when the model is done or the
// person presses Stop. The one guard is against going in circles: the same
// call with the same input and the same result, over and over, with nothing
// new in between. A call that waits for something to change, such as a scan,
// gets a growing pause instead, and so does one that says something else each
// time, such as a clock. Neither may go on for ever.
const (
	circleCalls   = 3
	longestPause  = 30 * time.Second
	longestWait   = 30 * time.Minute // for one call made again and again
	freeRepeats   = 3                // calls whose result changes each time pause after this many
	circleMessage = "You have made the same tool calls with the same results several times. Do not call tools again. Answer now with what you have, and say plainly what you could not find out."
	// longestTurn is how long a turn works without a word from the person. It
	// is no limit on the answer, it only asks whether somebody is still there.
	longestTurn = 2 * time.Hour
	stillThere  = "I have been at this for two hours. Shall I go on?"
	circleNote  = "I got the same result again and again, so I stopped looking."
)

var stillWorkingRe = regexp.MustCompile(`(?i)"(status|state|phase|stage)"\s*:\s*"(running|pending|queued|waiting|starting|started|scanning|syncing|building|checking|installing|downloading|importing|updating|in[-_ ]?progress|processing)"|"(running|scanning|syncing|building|checking|installing|busy|in_?progress|pending)"\s*:\s*true`)

type repeatedCall struct {
	result string
	same   int // times with this result since the turn last learned something
	times  int
	since  time.Time // when the repeating began
}

type circleGuard struct {
	calls map[string]*repeatedCall
}

// step looks at one round of calls. It returns how long to wait before the
// next one, or that the turn goes in circles.
func (g *circleGuard) step(calls []llm.ToolCall, results []llm.ToolResult, now time.Time) (pause time.Duration, circling bool) {
	if g.calls == nil {
		g.calls = map[string]*repeatedCall{}
	}
	if len(results) == 0 {
		return 0, false
	}
	inputs := make(map[string]string, len(calls))
	for _, call := range calls {
		inputs[call.ID] = string(call.Input)
	}
	circling = true
	round := make(map[*repeatedCall]bool, len(results))
	repeats, working, news := 0, false, false
	for i, result := range results {
		key := result.Name + "\x00" + inputs[result.ToolCallID]
		content := result.Content
		proposal := pendingApprovalRe.MatchString(content)
		if proposal {
			content = "proposal" // each one has an ID of its own
		}
		call := g.calls[key]
		if call == nil {
			call = &repeatedCall{since: now}
			g.calls[key] = call
		}
		round[call] = true
		call.times++
		if call.times > 1 && call.result == content {
			call.same++
		} else {
			call.result, call.same = content, 1
			news = true
		}
		waits := !proposal && !result.IsError && stillWorkingRe.MatchString(content)
		working = working || waits
		if (call.same < circleCalls || waits) && now.Sub(call.since) < longestWait {
			circling = false
		}
		if i == 0 || call.times < repeats {
			repeats = call.times
		}
	}
	if news {
		for _, call := range g.calls {
			if !round[call] {
				// Other work may have changed what this call says.
				call.same, call.times, call.since = 0, 1, now
			}
		}
	}
	free := 1
	if !working {
		free = freeRepeats
	}
	if repeats > free && !circling {
		pause = min(time.Second<<min(repeats-free, 5), longestPause)
	}
	return pause, circling
}

var pendingApprovalRe = regexp.MustCompile(`"status"\s*:\s*"pending_approval"`)
