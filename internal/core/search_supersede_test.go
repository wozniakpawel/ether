package core

import (
	"context"
	"errors"
	"testing"
)

func superseded(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestEnterSearchSupersedesOlderQueryFromSameClient(t *testing.T) {
	var turns SearchTurnTable
	bg := context.Background()
	old, leaveOld := turns.EnterSearch(bg, 7, "tv", "ja")
	defer leaveOld()
	sameQuery, leaveSame := turns.EnterSearch(bg, 7, "tv", " JA ")
	defer leaveSame()
	otherClient, leaveOther := turns.EnterSearch(bg, 7, "phone", "x")
	defer leaveOther()
	otherViewer, leaveViewer := turns.EnterSearch(bg, 8, "tv", "x")
	defer leaveViewer()
	if old.Err() != nil || sameQuery.Err() != nil || superseded(SearchSuperseded(old)) {
		t.Fatal("the same query from the same client must share the turn, not cancel it")
	}

	newer, leaveNewer := turns.EnterSearch(bg, 7, "tv", "jam")
	defer leaveNewer()
	for _, ctx := range []context.Context{old, sameQuery} {
		if !errors.Is(context.Cause(ctx), ErrSearchSuperseded) || !SearchWasSuperseded(ctx) || !superseded(SearchSuperseded(ctx)) {
			t.Fatal("a newer query must cancel every request running the older one")
		}
	}
	if newer.Err() != nil || SearchWasSuperseded(newer) || superseded(SearchSuperseded(newer)) {
		t.Fatal("the newest search must keep running")
	}
	if otherClient.Err() != nil || otherViewer.Err() != nil {
		t.Fatal("another client or viewer must not be superseded")
	}

	// A finished search stays the latest: its detached work is still wanted
	// until the client asks something else.
	leaveNewer()
	if superseded(SearchSuperseded(newer)) {
		t.Fatal("finishing a search must not supersede it")
	}
	_, leaveNext := turns.EnterSearch(bg, 7, "tv", "jame")
	defer leaveNext()
	if !superseded(SearchSuperseded(newer)) {
		t.Fatal("the next query must supersede a finished search's detached work")
	}

	// Without a client nothing can be superseded; nested entry is a no-op.
	anon, leaveAnon := turns.EnterSearch(bg, 7, "", "a")
	defer leaveAnon()
	if SearchSuperseded(anon) != nil {
		t.Fatal("a search without a client cannot be superseded")
	}
	nested, leaveNested := turns.EnterSearch(newer, 7, "tv", "other")
	leaveNested()
	if nested != newer {
		t.Fatal("a ctx that already entered a search is returned as is")
	}
}

func TestIsShortSearch(t *testing.T) {
	for q, want := range map[string]bool{"": true, "j": true, " ja ": true, "a b": true, "jam": false, "007": false, "up": true} {
		if IsShortSearch(q) != want {
			t.Fatalf("IsShortSearch(%q) = %v", q, !want)
		}
	}
}

func TestEnterSearchGenerationLateKeystrokeDoesNotSupersedeNewer(t *testing.T) {
	var turns SearchTurnTable
	bg := context.Background()
	newer, leaveNewer := turns.EnterSearchGeneration(bg, 9, "tv", "jame", 4)
	defer leaveNewer()
	late, leaveLate := turns.EnterSearchGeneration(bg, 9, "tv", "jam", 3)
	defer leaveLate()
	if !SearchWasSuperseded(late) || newer.Err() != nil {
		t.Fatal("an older generation arriving late must answer superseded, not cancel the newer search")
	}
	next, leaveNext := turns.EnterSearchGeneration(bg, 9, "tv", "james", 5)
	defer leaveNext()
	if !SearchWasSuperseded(newer) || next.Err() != nil {
		t.Fatal("a newer generation must supersede the older search")
	}
}

// A client that does not number its queries can have the request for "hom"
// arrive just after the one for "home".
func TestEnterSearchLateShorterQueryDoesNotSupersedeRunning(t *testing.T) {
	var turns SearchTurnTable
	bg := context.Background()
	running, leaveRunning := turns.EnterSearch(bg, 7, "tv", "home")
	defer leaveRunning()
	late, leaveLate := turns.EnterSearch(bg, 7, "tv", "Hom")
	defer leaveLate()
	if SearchWasSuperseded(running) || superseded(SearchSuperseded(running)) {
		t.Fatal("a late shorter query must not supersede the running search")
	}
	if late.Err() != nil || superseded(SearchSuperseded(late)) {
		t.Fatal("the late query must run, not answer empty")
	}
	rest, leaveRest := turns.EnterSearch(bg, 7, "tv", "home")
	defer leaveRest()
	if late.Err() != nil || rest.Err() != nil {
		t.Fatal("the running query's other requests must still share its turn")
	}

	newer, leaveNewer := turns.EnterSearch(bg, 7, "tv", "homes")
	defer leaveNewer()
	for _, ctx := range []context.Context{running, late, rest} {
		if !SearchWasSuperseded(ctx) || !superseded(SearchSuperseded(ctx)) {
			t.Fatal("newer text must supersede the running search and the late one")
		}
	}

	// Text that is not a beginning of the running one is newer text.
	other, leaveOther := turns.EnterSearch(bg, 7, "tv", "omen")
	defer leaveOther()
	if !SearchWasSuperseded(newer) || other.Err() != nil {
		t.Fatal("different text must supersede the running search")
	}

	// Once nothing runs, a shorter query is simply the latest search.
	leaveOther()
	shorter, leaveShorter := turns.EnterSearch(bg, 7, "tv", "ome")
	defer leaveShorter()
	if !superseded(SearchSuperseded(other)) || shorter.Err() != nil {
		t.Fatal("a shorter query must replace a finished search")
	}
}
