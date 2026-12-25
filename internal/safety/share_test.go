package safety

import (
	"context"
	"testing"

	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/store"
)

func shareService(t *testing.T, share PlexShare) *Service {
	t.Helper()
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	s.SetPlexShare(func(*core.User) PlexShare { return share })
	s.SetFriendsDownloads(func() bool { return true })
	return s
}

func TestPlexSharePrunesByType(t *testing.T) {
	off := false
	s := shareService(t, PlexShare{
		FilterMovies:     "contentRating<=PG-13",
		FilterTelevision: "contentRating<=TV-PG|label!=Hidden",
		AllowSync:        &off,
	})
	u := &core.User{ID: 3}
	pg := &core.Title{Type: core.TypeMovie, ContentRating: "PG"}
	r := &core.Title{Type: core.TypeMovie, ContentRating: "R"}
	tvok := &core.Title{Type: core.TypeShow, ContentRating: "TV-PG"}
	tvno := &core.Title{Type: core.TypeShow, ContentRating: "TV-MA"}
	hidden := &core.Title{Type: core.TypeShow, ContentRating: "TV-PG", CollectionName: "Hidden"}
	if !s.Allowed(u, pg) || s.Allowed(u, r) || !s.Allowed(u, tvok) || s.Allowed(u, tvno) || s.Allowed(u, hidden) {
		t.Fatal("share filters")
	}
	if !s.Restricted(u) {
		t.Fatal("restricted")
	}
	if !experience.ViewerRestricted(s, u) {
		t.Fatal("visibility restricted")
	}
	if experience.TitleAllowedContext(context.Background(), s, u, r) || !experience.TitleAllowedContext(context.Background(), s, u, pg) {
		t.Fatal("browse/search/hubs prune")
	}
}

func TestPlexShareOwnerRatingWins(t *testing.T) {
	s := shareService(t, PlexShare{FilterMovies: "contentRating<=G|label=Kids"})
	u := &core.User{ID: 3, MaxContentRating: "PG-13"}
	if !s.Allowed(u, &core.Title{Type: core.TypeMovie, ContentRating: "PG", CollectionName: "Kids"}) {
		t.Fatal("owner cap + matching label")
	}
	if s.Allowed(u, &core.Title{Type: core.TypeMovie, ContentRating: "PG", CollectionName: "Other"}) {
		t.Fatal("label still applies when owner sets a rating")
	}
	if s.Allowed(u, &core.Title{Type: core.TypeMovie, ContentRating: "R", CollectionName: "Kids"}) {
		t.Fatal("owner rating cap")
	}
}

func TestPlexShareLabelUnmapped(t *testing.T) {
	s := shareService(t, PlexShare{FilterMovies: "label=Marvel"})
	u := &core.User{ID: 4}
	if s.Allowed(u, &core.Title{Type: core.TypeMovie, CollectionName: "Marvel"}) != true {
		t.Fatal("collection name maps")
	}
	if s.Allowed(u, &core.Title{Type: core.TypeMovie, CollectionName: "Other"}) {
		t.Fatal("other collections")
	}
	if LabelMapNote == "" {
		t.Fatal("document the unmapped labels")
	}
}

func TestPlexShareUnescapesMultiValueAllowAndDeny(t *testing.T) {
	s := shareService(t, PlexShare{
		FilterMovies:     "contentRating=G%2CPG%2CPG-13",
		FilterTelevision: "contentRating!=TV-MA%2CNC-17|label!=Hidden%2CKids",
	})
	u := &core.User{ID: 8}
	if !s.Allowed(u, &core.Title{Type: core.TypeMovie, ContentRating: "PG"}) {
		t.Fatal("PG is in G,PG,PG-13")
	}
	if !s.Allowed(u, &core.Title{Type: core.TypeMovie, ContentRating: "G"}) {
		t.Fatal("G is in the allow list")
	}
	if s.Allowed(u, &core.Title{Type: core.TypeMovie, ContentRating: "R"}) {
		t.Fatal("R is not in G,PG,PG-13")
	}
	if s.Allowed(u, &core.Title{Type: core.TypeMovie, ContentRating: "G,PG,PG-13"}) {
		t.Fatal("literal joined value must not match")
	}
	if !s.Allowed(u, &core.Title{Type: core.TypeShow, ContentRating: "TV-PG"}) {
		t.Fatal("TV-PG is not denied")
	}
	if s.Allowed(u, &core.Title{Type: core.TypeShow, ContentRating: "TV-MA"}) {
		t.Fatal("TV-MA is denied")
	}
	if s.Allowed(u, &core.Title{Type: core.TypeShow, ContentRating: "TV-PG", CollectionName: "Kids"}) {
		t.Fatal("Kids is a denied label")
	}
}

func TestPlexShareTitleWithoutCollection(t *testing.T) {
	s := shareService(t, PlexShare{
		FilterMovies:     "label=Kids",
		FilterTelevision: "label!=Hidden",
	})
	u := &core.User{ID: 9}
	if s.Allowed(u, &core.Title{Type: core.TypeMovie}) {
		t.Fatal("allow-label must hide a title that can't be shown to carry it")
	}
	if !s.Allowed(u, &core.Title{Type: core.TypeShow}) {
		t.Fatal("deny-label must not hide a title without a collection name")
	}
	if s.Allowed(u, &core.Title{Type: core.TypeMovie, CollectionName: "Other"}) {
		t.Fatal("allow-label still hides a different collection")
	}
	if s.Allowed(u, &core.Title{Type: core.TypeShow, CollectionName: "Hidden"}) {
		t.Fatal("deny-label still hides the named collection")
	}
}

func TestFormatShareFilterSplitsEscapedValues(t *testing.T) {
	parts := FormatShareFilter("contentRating=G%2CPG|label!=Hidden")
	if len(parts) != 2 || parts[0].Kind != "rating-allow" || strings.Join(parts[0].Values, ",") != "G,PG" {
		t.Fatalf("rating %+v", parts)
	}
	if parts[1].Kind != "label-deny" || strings.Join(parts[1].Values, ",") != "Hidden" {
		t.Fatalf("label %+v", parts)
	}
}

func TestBrowseShareFilterDropsRatingWhenOwnerCaps(t *testing.T) {
	s := shareService(t, PlexShare{FilterMovies: "contentRating<=PG|label=Kids"})
	f := s.BrowseShareFilter(&core.User{ID: 10, MaxContentRating: "PG-13"}, core.TypeMovie)
	if f.MaxContentRating != "" || len(f.IncludeCollectionNames) != 1 || f.IncludeCollectionNames[0] != "Kids" {
		t.Fatalf("owner cap must drop rating clauses: %+v", f)
	}
	raw := s.BrowseShareFilter(&core.User{ID: 11}, core.TypeMovie)
	if raw.MaxContentRating != "PG" || len(raw.IncludeCollectionNames) != 1 {
		t.Fatalf("share ceiling %+v", raw)
	}
}

func TestAllowSyncRefusesDownloads(t *testing.T) {
	off := false
	on := true
	s := shareService(t, PlexShare{AllowSync: &off})
	u := &core.User{ID: 5}
	if s.AllowDownloads(u) || experience.DownloadsAllowed(u, true, true, s) {
		t.Fatal("allowSync=0")
	}
	if err := s.Put(context.Background(), 5, Policy{AllowDownloads: &on}); err != nil {
		t.Fatal(err)
	}
	if !s.AllowDownloads(u) || !experience.DownloadsAllowed(u, true, true, s) {
		t.Fatal("owner download override")
	}
	s.SetPlexShare(func(*core.User) PlexShare { return PlexShare{AllowSync: &on} })
	if err := s.Put(context.Background(), 6, Policy{AllowDownloads: &off}); err != nil {
		t.Fatal(err)
	}
	if s.AllowDownloads(&core.User{ID: 6}) {
		t.Fatal("owner refuse wins over allowSync=1")
	}
	owner := &core.User{ID: 1, IsOwner: true}
	if !s.AllowDownloads(owner) {
		t.Fatal("owner always downloads")
	}
}

func TestForeignAndUncertifiedAdultShareAndPolicyEnforcement(t *testing.T) {
	u := &core.User{ID: 21}
	denyAdult := shareService(t, PlexShare{
		FilterMovies:     "contentRating!=R%2CNC-17",
		FilterTelevision: "contentRating!=TV-MA",
	})
	allowPG13WithUnrated := shareService(t, PlexShare{
		FilterMovies: "contentRating=G%2CPG%2CPG-13%2CNone",
	})

	blockedMovies := []*core.Title{
		{Type: core.TypeMovie, ContentRating: "ph/R-18", EnforcementRating: "NC-17"},
		{Type: core.TypeMovie, ContentRating: "", EnforcementRating: "NC-17"}, // e.g. PH "X"
		{Type: core.TypeMovie, ContentRating: "ph/X"},
		{Type: core.TypeMovie, ContentRating: "de/18"},
		{Type: core.TypeMovie, ContentRating: "gb/R18"},
		{Type: core.TypeMovie, ContentRating: "au/MA 15+"},
		{Type: core.TypeMovie, ContentRating: "in/A"},
		{Type: core.TypeMovie, ContentRating: "", EnforcementRating: contentrating.UncertifiedAdult},
		{Type: core.TypeMovie, ContentRating: "NR", Keywords: []string{"softcore"}},
		{Type: core.TypeMovie, ContentRating: "", Keywords: []string{"nudity", "seduction"}},
	}
	for _, m := range blockedMovies {
		if denyAdult.Allowed(u, m) {
			t.Fatalf("denyAdult allowed %+v", m)
		}
		if allowPG13WithUnrated.Allowed(u, m) {
			t.Fatalf("allowPG13WithUnrated allowed %+v", m)
		}
		if AllowedWithPolicy(&core.User{ID: 22, MaxContentRating: "PG-13"}, m, Policy{}) {
			t.Fatalf("MaxContentRating=PG-13 allowed %+v", m)
		}
	}

	if denyAdult.Allowed(u, &core.Title{Type: core.TypeShow, ContentRating: "kr/청소년 관람불가", EnforcementRating: "NC-17"}) {
		t.Fatal("FilterTelevision!=TV-MA must block foreign 18+/19 TV show")
	}

	allowedMovies := []*core.Title{
		{Type: core.TypeMovie, ContentRating: "gb/12A", EnforcementRating: "PG-13"},
		{Type: core.TypeMovie, ContentRating: "de/12", EnforcementRating: "PG-13"},
		{Type: core.TypeMovie, ContentRating: "", Keywords: []string{"nudity"}}, // single secondary tag stays unrated
	}
	for _, m := range allowedMovies {
		if !denyAdult.Allowed(u, m) {
			t.Fatalf("denyAdult rejected %+v", m)
		}
		if !allowPG13WithUnrated.Allowed(u, m) {
			t.Fatalf("allowPG13WithUnrated rejected %+v", m)
		}
	}
}

// A lineup hides a channel whose programme is unknown from any viewer whose
// own rules could hide a title; RestrictsTitles names those viewers.
func TestRestrictsTitlesNamesEveryOwnTitleRule(t *testing.T) {
	ctx := context.Background()
	open := shareService(t, PlexShare{})
	if open.RestrictsTitles(&core.User{ID: 1}) {
		t.Fatal("a viewer without rules counted as restricted")
	}
	if !open.RestrictsTitles(&core.User{ID: 1, MaxContentRating: "PG"}) {
		t.Fatal("rating limit not counted")
	}
	for name, p := range map[string]Policy{
		"genres":   {BlockedGenres: []string{"horror"}},
		"keywords": {BlockedKeywords: []string{"adult"}},
		"allowed":  {AllowedTags: []string{"kids"}},
		"excluded": {ExcludedTags: []string{"late night"}},
	} {
		if err := open.Put(ctx, 2, p); err != nil {
			t.Fatal(err)
		}
		if !open.RestrictsTitles(&core.User{ID: 2}) {
			t.Fatalf("%s rule not counted", name)
		}
	}
	shared := shareService(t, PlexShare{FilterMovies: "label=Kids"})
	if !shared.RestrictsTitles(&core.User{ID: 3}) {
		t.Fatal("share filter not counted")
	}
}
