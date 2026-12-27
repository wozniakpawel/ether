package catalog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// removalCatalog stores films 1..n in each of languages (the server reads
// en-GB) and removes two rows a statement. read answers who reads what.
func removalCatalog(t *testing.T, n int, languages ...string) (c *Catalog, read *readLanguages) {
	t.Helper()
	c, _ = textCatalog(t)
	var rows []titleTextRow
	for _, language := range languages {
		for id := range n {
			rows = append(rows, titleTextRow{core.MovieKey(int64(id + 1)),
				core.TitleText{Language: language, Title: fmt.Sprintf("%s %d", language, id+1)}})
		}
	}
	if err := c.storeTitleTexts(context.Background(), rows); err != nil {
		t.Fatal(err)
	}
	read = &readLanguages{}
	c.titleText.removeChunk = 2
	c.SetViewerLanguagesRead(read.read)
	return c, read
}

type readLanguages struct {
	mu        sync.Mutex
	languages []string
	err       error
	asked     chan struct{} // receives every read, when set
}

func (r *readLanguages) set(err error, languages ...string) {
	r.mu.Lock()
	r.languages, r.err = languages, err
	r.mu.Unlock()
}

func (r *readLanguages) read(context.Context) ([]string, error) {
	if r.asked != nil {
		r.asked <- struct{}{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.languages, r.err
}

func textRowsIn(t *testing.T, c *Catalog, language string) int {
	t.Helper()
	var n int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM title_text WHERE language=?`, language).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func namesStale(c *Catalog) bool {
	c.titleText.names.mu.Lock()
	defer c.titleText.names.mu.Unlock()
	return c.titleText.names.stale
}

// The language nobody reads goes, two rows a statement with a pause after
// each full one. A language somebody reads and the server's own stay.
func TestTextInALanguageNobodyReadsIsRemoved(t *testing.T) {
	ctx := context.Background()
	c, read := removalCatalog(t, 5, "de-DE", "en-GB", "pl-PL")
	read.set(nil, "de-DE")
	var pauses []time.Duration
	c.titleText.removePause = func(_ context.Context, d time.Duration) bool {
		pauses = append(pauses, d)
		return true
	}
	c.titleText.names.mu.Lock()
	c.titleText.names.stale = false
	c.titleText.names.mu.Unlock()
	generation := c.TitleTextGeneration()
	if err := c.removeUnreadTitleTexts(ctx); err != nil {
		t.Fatal(err)
	}
	if pl, de, en := textRowsIn(t, c, "pl-PL"), textRowsIn(t, c, "de-DE"), textRowsIn(t, c, "en-GB"); pl != 0 || de != 5 || en != 5 {
		t.Fatalf("left: %d Polish, %d German, %d of the server's", pl, de, en)
	}
	// Five rows are 2, 2 and 1: the short statement is the last.
	if len(pauses) != 2 || pauses[0] != titleTextRemovePause {
		t.Fatal("pauses", pauses)
	}
	if !namesStale(c) || c.TitleTextGeneration() == generation {
		t.Fatal("the names search reads were not marked as changed")
	}

	// Nothing left to remove: nothing is marked.
	generation = c.TitleTextGeneration()
	if err := c.removeUnreadTitleTexts(ctx); err != nil || c.TitleTextGeneration() != generation || len(pauses) != 2 {
		t.Fatal(err, pauses)
	}
}

// A viewer who picks the language during the removal stops it before the
// next statement.
func TestRemovalStopsWhenAViewerReadsTheLanguageAgain(t *testing.T) {
	ctx := context.Background()
	c, read := removalCatalog(t, 5, "pl-PL")
	pauses := 0
	c.titleText.removePause = func(context.Context, time.Duration) bool {
		pauses++
		read.set(nil, "pl-PL")
		return true
	}
	if err := c.removeUnreadTitleTexts(ctx); err != nil {
		t.Fatal(err)
	}
	if left := textRowsIn(t, c, "pl-PL"); left != 3 || pauses != 1 {
		t.Fatalf("%d rows left after %d pauses", left, pauses)
	}
	if !namesStale(c) {
		t.Fatal("rows went, and the names were not marked as changed")
	}
}

// The service ends in the pause: the removal ends with it, and the next
// start removes the rest.
func TestRemovalEndsWithTheServiceAndGoesOnAtTheNextStart(t *testing.T) {
	c, _ := removalCatalog(t, 5, "pl-PL")
	ctx, stop := context.WithCancel(context.Background())
	c.titleText.removePause = func(ctx context.Context, _ time.Duration) bool {
		stop()
		return ctx.Err() == nil
	}
	if err := c.removeUnreadTitleTexts(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if left := textRowsIn(t, c, "pl-PL"); left != 3 {
		t.Fatal("rows left when the service ended:", left)
	}
	c.titleText.removePause = func(context.Context, time.Duration) bool { return true }
	if err := c.removeUnreadTitleTexts(context.Background()); err != nil || textRows(t, c) != 0 {
		t.Fatal(err, textRows(t, c))
	}
}

// Choices that cannot be read are not "nobody": nothing is removed, also not
// when the read fails between two statements, or was never set.
func TestNothingIsRemovedWhileTheChoicesCannotBeRead(t *testing.T) {
	ctx := context.Background()
	c, read := removalCatalog(t, 5, "pl-PL")
	failed := errors.New("no database")
	read.set(failed)
	if err := c.removeUnreadTitleTexts(ctx); !errors.Is(err, failed) || textRows(t, c) != 5 {
		t.Fatal(err, textRows(t, c))
	}
	read.set(nil)
	c.titleText.removePause = func(context.Context, time.Duration) bool {
		read.set(failed)
		return true
	}
	if err := c.removeUnreadTitleTexts(ctx); !errors.Is(err, failed) || textRows(t, c) != 3 {
		t.Fatal(err, textRows(t, c))
	}
	c.SetViewerLanguagesRead(nil)
	if err := c.removeUnreadTitleTexts(ctx); err != nil || textRows(t, c) != 3 {
		t.Fatal(err, textRows(t, c))
	}
}

// The loop removes at its start and whenever a choice changes, which is
// what WakeTitleTexts tells it.
func TestRemovalIsWokenByAChangedChoice(t *testing.T) {
	c, read := removalCatalog(t, 3, "pl-PL")
	read.set(nil, "pl-PL")
	read.asked = make(chan struct{})
	c.titleText.removePause = func(context.Context, time.Duration) bool { return true }
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.titleTextRemovalLoop(ctx)
	}()
	<-read.asked // the pass at the start: Polish is read
	read.set(nil)
	c.WakeTitleTexts()
	// The pass asks once, and once before each of its two statements. The
	// loop takes the second wake, and asks again, only when that pass is over.
	for range 3 {
		<-read.asked
	}
	c.WakeTitleTexts()
	<-read.asked
	if left := textRows(t, c); left != 0 {
		t.Fatal("rows left after the viewer went:", left)
	}
	stop()
	<-done
}
