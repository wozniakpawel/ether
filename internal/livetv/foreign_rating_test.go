package livetv

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/livetvtest"
)

func TestForeignAndUncertifiedAdultLiveTVEnforcement(t *testing.T) {
	ctx := context.Background()
	s := testService(t, Options{})
	pg13 := &core.User{ID: 7, MaxContentRating: "PG-13"}
	owner := &core.User{ID: 1, IsOwner: true, MaxContentRating: ""}

	iptv := Channel{
		ID:        "intl-iptv",
		Name:      "Intl Cinema",
		Number:    "10",
		Kind:      "iptv",
		Enabled:   true,
		Rating:    "PG",
		StreamURL: "https://example.invalid/live.ts",
	}
	if _, err := s.SaveChannel(ctx, iptv); err != nil {
		t.Fatal(err)
	}
	s.ReconcileEnabled()

	cases := []struct {
		name string
		item Item
		want bool
	}{
		{name: "gb 12A allowed under PG-13", item: Item{Title: "Teen Film", Rating: "gb/12A"}, want: true},
		{name: "ph R-18 blocked under PG-13", item: Item{Title: "Manila R18", Rating: "ph/R-18"}, want: false},
		{name: "PH X blocked under PG-13 despite channel PG default", item: Item{Title: "Banned Film", Rating: "PH X"}, want: false},
		{name: "de 16 blocked under PG-13", item: Item{Title: "Berlin 16", Rating: "de/16"}, want: false},
		{name: "uncertified adult blocked despite channel PG fallback", item: itemFromTitle(core.Title{
			Key:      core.MovieKey(91),
			Type:     core.TypeMovie,
			Title:    "Softcore Unrated",
			Runtime:  90 * time.Minute,
			Keywords: []string{"softcore", "erotic"},
		}), want: false},
		{name: "genuinely unrated IPTV inherits channel PG fallback", item: Item{Title: "Local News", Rating: ""}, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := Programme{Item: tc.item}
			p.Item.Key = 0 // exercise unkeyed programme rating path first
			if got := s.allowed(ctx, pg13, iptv, &p); got != tc.want {
				t.Fatalf("allowed(%s) = %v, want %v (item=%+v)", tc.name, got, tc.want, p.Item)
			}
		})
	}

	// Verify itemFromTitle preserves displayed Rating while computing EnforcementRating.
	foreignItem := itemFromTitle(core.Title{
		Key:           core.MovieKey(92),
		Type:          core.TypeMovie,
		Title:         "PH X Movie",
		ContentRating: "PH X",
		Runtime:       90 * time.Minute,
	})
	if foreignItem.Rating != "PH X" || foreignItem.EnforcementRating != "NC-17" {
		t.Fatalf("foreignItem = %+v, want Rating=\"PH X\" EnforcementRating=\"NC-17\"", foreignItem)
	}
	softcoreItem := itemFromTitle(core.Title{
		Key:      core.MovieKey(93),
		Type:     core.TypeMovie,
		Title:    "Uncertified Adult",
		Keywords: []string{"softcore", "nudity"},
		Runtime:  90 * time.Minute,
	})
	if softcoreItem.Rating != "" || softcoreItem.EnforcementRating != contentrating.UncertifiedAdult {
		t.Fatalf("softcoreItem = %+v", softcoreItem)
	}
	_ = owner
}

func TestOnNowRatingLimitFiltersCurrentAndNextAndShowsTrustedRating(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, time.December, 5, 20, 0, 0, 0, time.UTC)
	s := testService(t, Options{Now: func() time.Time { return now }})
	save := func(id, number, defaultRating, currentRating, nextRating string) {
		t.Helper()
		channel, err := s.SaveChannel(ctx, Channel{
			ID: id, Name: id, Number: number, Kind: "iptv", Enabled: true, Rating: defaultRating,
			SourceID: "fixture", GuideID: id, StreamURL: "https://example.invalid/channel",
		})
		if err != nil {
			t.Fatal(err)
		}
		for n, rating := range []string{currentRating, nextRating} {
			start := now.Add(time.Duration(n)*time.Hour - time.Minute)
			programme := Programme{ID: id + start.Format("15:04"), ChannelID: id, Start: start,
				End: start.Add(time.Hour), Item: Item{Title: id, Rating: rating}}
			data, err := json.Marshal(programme)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := livetvtest.InsertAiring(ctx, s.o.DB, guideSource(channel), channel.GuideID, start.UnixMilli(), programme.End.UnixMilli(), data); err != nil {
				t.Fatal(err)
			}
		}
	}
	save("no-rating", "1", "", "", "")
	save("with-default", "2", "TV-PG", "", "TV-MA")
	save("with-rating", "3", "", "PG", "")
	kid := &core.User{ID: 7, MaxContentRating: "PG"}
	channels, programmes, err := s.OnNow(ctx, kid, now, now.Add(2*time.Hour))
	if err != nil || len(channels) != 2 || len(programmes) != 2 {
		t.Fatalf("PG lineup: %d channels, %d programmes, %v", len(channels), len(programmes), err)
	}
	if slices.ContainsFunc(programmes, func(p Programme) bool {
		return p.Start.After(now) || contentrating.EnforceExceeds(p.Item.Rating, kid.MaxContentRating)
	}) {
		t.Fatalf("unrated or blocked entry reached On Now: %+v", programmes)
	}
	hub, err := s.HomeHubAt(ctx, kid, now, 10)
	if err != nil || len(hub.Items) != 2 ||
		!slices.ContainsFunc(hub.Items, func(title core.Title) bool {
			return title.Title == "with-default" && title.ContentRating == "TV-PG"
		}) {
		t.Fatalf("PG home preview lost the allowed channel default: %+v, %v", hub.Items, err)
	}
	_, all, err := s.OnNow(ctx, &core.User{ID: 1, IsOwner: true}, now, now.Add(2*time.Hour))
	if err != nil || len(all) != 6 {
		t.Fatalf("unrestricted viewer received %d of 6 programmes: %v", len(all), err)
	}
}
