package livetv

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Saving a channel ends its viewers' picture only when something they watch, or
// may watch, changed.
func TestChannelSaveKeepsViewers(t *testing.T) {
	s := testService(t, Options{DB: store.OpenTest(t)})
	if err := s.SaveOwnerGroups(t.Context(), []OwnerGroup{{ID: "kids", Name: "Kids", Rules: []OwnerGroupRule{{Field: "name", Op: "startsWith", Value: "Kids"}}}}); err != nil {
		t.Fatal(err)
	}
	channel := Channel{ID: "films", Name: "Films", Number: "7", Kind: "virtual", Enabled: true, Epoch: time.Unix(1700000000, 0).UTC(),
		Items: []Item{{Key: core.MovieKey(1), Title: "One", DurationMS: time.Hour.Milliseconds()}, {Key: core.MovieKey(2), Title: "Two", DurationMS: time.Hour.Milliseconds()}}}
	if _, err := s.SaveChannel(t.Context(), channel); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(*Channel)
		ends bool
	}{
		{"nothing", func(*Channel) {}, false},
		{"name, number and logo", func(c *Channel) {
			c.Name, c.Number, c.Logo, c.Favorite = "Cinema", "8", "https://logo.example/a.png", true
		}, false},
		{"name that a group's rule matches", func(c *Channel) { c.Name = "Kids cinema" }, true},
		{"order of the films", func(c *Channel) { c.Items[0], c.Items[1] = c.Items[1], c.Items[0] }, true},
		{"start", func(c *Channel) { c.Epoch = c.Epoch.Add(time.Minute) }, true},
		{"rating", func(c *Channel) { c.Rating = "R" }, true},
		{"private", func(c *Channel) { c.Private = true }, true},
		{"PIN", func(c *Channel) { c.PINLocked = true }, true},
		{"hidden from an app", func(c *Channel) { c.HiddenApps = []string{Apps[0]} }, true},
		{"provider group", func(c *Channel) { c.Group = "Other" }, true},
		{"off", func(c *Channel) { c.Enabled = false }, true},
	} {
		// One after the other: each save starts from what is stored.
		c, err := s.Channel(t.Context(), channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		viewer := &session{info: SessionInfo{ID: tc.name, UserID: 1, Channel: c}, ctx: t.Context(), ready: true}
		s.mu.Lock()
		s.sessions[tc.name] = viewer
		s.mu.Unlock()
		tc.edit(&c)
		if _, err := s.SaveChannel(t.Context(), c); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if viewer.isClosed() != tc.ends {
			t.Errorf("%s: picture ended = %v, want %v", tc.name, viewer.isClosed(), tc.ends)
		}
		s.mu.Lock()
		delete(s.sessions, tc.name)
		s.mu.Unlock()
	}
}
