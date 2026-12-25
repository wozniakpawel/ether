package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// silentModel says nothing for a while and then answers, or its line breaks.
type silentModel struct {
	silence time.Duration
	broken  bool
}

func (m silentModel) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Request: req,
		Body: &silentBody{ctx: req.Context(), model: m, answer: strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"Done.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")}}, nil
}

type silentBody struct {
	ctx    context.Context
	model  silentModel
	answer io.Reader
	spoke  bool
}

func (b *silentBody) Read(p []byte) (int, error) {
	if !b.spoke {
		select {
		case <-time.After(b.model.silence):
			b.spoke = true
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		}
		if b.model.broken {
			return 0, errors.New("read tcp: operation timed out")
		}
	}
	return b.answer.Read(p)
}

func (b *silentBody) Close() error { return nil }

func TestSilenceOfThinkingModel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		model silentModel
		stop  time.Duration // the person's, or never
		text  string
		err   error
		took  time.Duration
	}{
		{"thinks for forty minutes", silentModel{silence: 40 * time.Minute}, 0, "Done.", nil, 40 * time.Minute},
		{"stopped while it thinks", silentModel{silence: time.Hour}, 3 * time.Minute, "", context.Canceled, 3 * time.Minute},
		{"the line breaks", silentModel{silence: 2 * time.Minute, broken: true}, 0, "", ErrNoConnection, 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := NewClient(ClientOptions{Config: config.LLM{Enabled: true, BaseURL: "http://model.invalid/v1", Model: "m"},
					HTTPClient: &http.Client{Timeout: 2 * time.Minute, Transport: tc.model}})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.stop > 0 {
					time.AfterFunc(tc.stop, cancel)
				}
				began, text := time.Now(), ""
				var failed error
				ch, err := client.StreamTools(ctx, toolReq())
				if err != nil {
					t.Fatal(err)
				}
				for ev := range ch {
					text += ev.Text
					if ev.Err != nil {
						failed = ev.Err
					}
				}
				if ctx.Err() != nil {
					failed = ctx.Err() // a stopped reader gets no last event
				}
				if text != tc.text || !errors.Is(failed, tc.err) || time.Since(began) != tc.took {
					t.Errorf("%q, %v after %v", text, failed, time.Since(began))
				}
			})
		})
	}
}
