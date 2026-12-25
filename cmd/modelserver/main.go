// Command modelserver runs a badly behaving language model for the lab, so
// that Ask Ether can be tried without a paid service. Enter its address as a
// custom OpenAI-compatible server with the model name "lab".
//
// It asks for one tool, by default Ether's server log, as often as -steps
// says and then answers.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/llm/llmtest"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:18200", "address")
	think := flag.Int("think", 5000, "tokens it thinks before every reply")
	steps := flag.Int("steps", 30, "tool calls before it answers")
	tool := flag.String("tool", "logs_tail", "the tool it calls")
	input := flag.String("input", `{"lines":{n}}`, "input of each call; {n} becomes the number of the call")
	answer := flag.String("answer", "The model server has finished. This is the whole answer.", "its answer")
	long := flag.Int("long", 0, "make the answer this many tokens long")
	largest := flag.Int("largest", 0, "refuse a larger or missing reply budget, as a router does (#649)")
	context := flag.Int("context", 0, "tokens it can hold, 0 for no limit")
	silence := flag.Duration("silence", 0, "how long it says nothing before each reply")
	flag.Parse()

	model := llmtest.Model{Name: "lab", Think: *think, Steps: *steps, Tool: *tool, Answer: *answer,
		LargestReply: *largest, Refusal: "No endpoints found for lab. Every candidate endpoint was removed during routing",
		Context: *context, Silence: *silence}
	if *input != "" {
		model.Input = func(step int) string { return strings.ReplaceAll(*input, "{n}", fmt.Sprint(step+1)) }
	}
	if *long > 0 {
		var text strings.Builder
		for i := 1; text.Len() < *long*4; i++ {
			fmt.Fprintf(&text, "Sentence %d of the long answer. ", i)
		}
		model.Answer = strings.TrimSpace(text.String())
	}
	server := &llmtest.Server{Model: model}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		began := time.Now()
		before := len(server.Requests())
		server.ServeHTTP(w, r)
		if asked := server.Requests(); len(asked) > before {
			last := asked[len(asked)-1]
			log.Printf("request %d: question %d tokens, %d tools, reply budget %d, %d results so far, %s",
				len(asked), last.Tokens, len(last.Tools), last.Budget, len(last.Results), time.Since(began).Round(time.Millisecond))
		}
	})
	log.Printf("model \"lab\" on http://%s/v1", *listen)
	log.Fatal((&http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second}).ListenAndServe())
}
