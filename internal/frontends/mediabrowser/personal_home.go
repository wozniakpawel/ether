// Personalized home rows are extra CollectionFolders on this engine.
// Jellyfin Web and jellyfin-androidtv turn each user view into a
// "Recently Added in {name}" / "Latest in {name}" shelf from /Items/Latest,
// in view order, with no client sort. Swiftfin, Findroid, Streamyfin and
// JellyCon open a view with SortBy=SortName; these folders still return rank
// order. Infuse on Jellyfin calls /Items/Latest per view after /UserViews.
// The Emby SDK sample browses /Items?ParentId. Native activity sections
// use Resume and NextUp instead of publishing duplicate folders.
package mediabrowser

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/jellyfinweb"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

const (
	personalRowFetch          = frontend.MaxPageRows
	recommendationCategoryMax = frontend.MaxPageRows
	playCreditCap             = 4096
	personalIdentityTTL       = 30 * time.Second
	personalConfigurationWait = 250 * time.Millisecond
	// personalFolderWait bounds a read of one folder that has to wait for the
	// shared build. It leaves room in the listener's 15 second page budget.
	personalFolderWait = 10 * time.Second
)

// personalHandleDelay waits out a Swiftfin home burst (Latest per view, then
// Resume and Next Up) before minting row receipts. Issuing them on the shared
// shelf load writes one receipt per title and held the first Latest for seconds.
var personalHandleDelay = 750 * time.Millisecond

// personalListWait is how long a viewer's first folder list waits for rows that a finished
// build still lacks. After that the list has the ones that are ready.
var personalListWait = 5 * time.Second

// personalListWaitKept is how long that is remembered.
const personalListWaitKept = 10 * time.Minute

// personalListSpare is what is left of a request's time for the answer itself.
const personalListSpare = time.Second

// The layout stamp invalidates cached folders across Home Designer edits.
type personalHomeConfig struct {
	layout string
}

func (i *instance) personalConfig() personalHomeConfig {
	if i.host.ProfileRowPages != nil {
		return personalHomeConfig{layout: i.host.ProfileRowPages.ViewerHomeLayoutStamp()}
	}
	return personalHomeConfig{}
}

func (i *instance) hasDesignerHome() bool {
	return i.personalConfig().layout != ""
}

func validatePersonalSettings(s frontend.Settings, jellyfin bool) error {
	for key := range s {
		switch key {
		case "port", "serverName", "discovery", "quickConnect", "publicViewerPicker":
		case "webTheme":
			if name, ok := s[key].(string); !jellyfin || !ok || !jellyfinweb.ValidTheme(name) {
				return fmt.Errorf("invalid %s", key)
			}
		case "customCss":
			if css, ok := s[key].(string); !jellyfin || !ok || len(css) > jellyfinweb.MaxCustomCSS {
				return fmt.Errorf("invalid %s", key)
			}
		default:
			return fmt.Errorf("unknown setting %s", key)
		}
	}
	return nil
}

// personalViewNumber is stable for one viewer and one row identity.
func personalViewNumber(viewerID int64, rowID string) int64 {
	sum := sha256.Sum256([]byte(strconv.FormatInt(viewerID, 10) + "\n" + rowID))
	n := int64(binary.BigEndian.Uint64(sum[:8]) & 0x3FFFFFFFFFFFFFFF)
	if n == 0 {
		n = 1
	}
	return n | ids.PersonalViewBit
}

type personalShelf struct {
	number    int64
	wireID    string
	name      string
	kind      string
	count     int
	placement frontend.Placement
	viewID    string
	row       frontend.Row
	titles    []frontend.Title
	keys      []frontend.RatingKey // of its titles; a list without them has only these
	// parts are the folders of a row of movies and shows, for a client that
	// needs one kind in each. only is the kind a part holds; "" is every kind.
	parts []personalPart
	only  frontend.MediaType
}

type personalIdentitySlot struct {
	at      time.Time
	gen     personalHomeStamp
	shelves []personalShelf
	// load is the build that made it, as inflight had it.
	load <-chan struct{}
	// pending marks a load that ended while deferred work was unfinished. It
	// stands until that work settles (epoch). Its shelves are not a complete
	// list and only answer reads of one folder (heldPersonalShelves).
	pending bool
	epoch   uint64
	// unfinished is what such a load has, for a first folder list that can't wait longer.
	unfinished []personalShelf
	// awaited says that some of what it lacks is still being made. A source that has failed
	// is not waited for.
	awaited bool
}

// personalFewTitles is how many titles of a row in a list from before are looked for
// first. Most rows have one of them still.
const personalFewTitles = 3

// personalEmptiedWait is how long a list from before may wait for that. It goes out as it is
// then: the titles are read from the disk, and right after a start that can be busy.
const personalEmptiedWait = 300 * time.Millisecond

// withoutEmptied is a list from before without the rows that nothing is left of for the
// viewer now.
func (i *instance) withoutEmptied(ctx context.Context, v *frontend.Viewer, shelves []personalShelf) []personalShelf {
	reader, ok := i.host.Experience.(frontend.TitleBatchReader)
	if !ok {
		return shelves
	}
	ctx, cancel := context.WithTimeout(frontend.WithPublishedAvailability(i.host.Experience.NoProviderWait(ctx)), personalEmptiedWait)
	defer cancel()
	there := map[frontend.RatingKey]bool{}
	empty := func(shelf personalShelf) bool {
		return len(shelf.keys) > 0 && !slices.ContainsFunc(shelf.keys, func(key frontend.RatingKey) bool { return there[key] })
	}
	for _, rest := range []bool{false, true} {
		var keys []frontend.RatingKey
		for _, shelf := range shelves {
			few := min(personalFewTitles, len(shelf.keys))
			if !rest {
				keys = append(keys, shelf.keys[:few]...)
			} else if empty(shelf) {
				keys = append(keys, shelf.keys[few:]...)
			}
		}
		if len(keys) == 0 {
			break
		}
		titles, err := reader.BatchTitles(ctx, v, keys)
		if err != nil {
			return shelves
		}
		for _, title := range titles {
			there[title.Key] = true
		}
	}
	return slices.DeleteFunc(shelves, empty)
}

// leftShelf is a row that an app may still have in its list although Home has others now:
// its name and the keys of its titles.
type leftShelf struct {
	shelf personalShelf
	at    time.Time // when it went; zero while the list of before the start is the last one
	last  bool      // the viewer has done something since that list: it goes with it
}

func (l leftShelf) forgotten(now time.Time) bool {
	return !l.at.IsZero() && now.Sub(l.at) >= personalLeftFor
}

const (
	// personalLeftFor is how long such a row can still be opened. An app reads the list and
	// then each of its rows, and Home becomes the viewer's own in between, minutes after an
	// update.
	personalLeftFor = 15 * time.Minute
	// personalLeftRows is how many are kept for one device.
	personalLeftRows = 40
)

func leaveShelf(shelf personalShelf, at time.Time) leftShelf {
	shelf.titles, shelf.row.Items, shelf.row.Entries = nil, nil, nil
	return leftShelf{shelf: shelf, at: at}
}

// putSavedLocked takes in a viewer's list from before the start. Home may have other rows by
// now, after an update or on another day: those of the list can be opened all the same.
func (c *personalIdentityCache) putSavedLocked(key string, shelves []personalShelf) {
	if c.saved == nil {
		c.saved = map[string][]personalShelf{}
	}
	if c.left == nil {
		c.left = map[string][]leftShelf{}
	}
	c.saved[key] = shelves
	rows := make([]leftShelf, 0, len(shelves))
	for _, shelf := range shelves {
		if len(shelf.keys) > 0 {
			rows = append(rows, leaveShelf(shelf, time.Time{}))
		}
	}
	c.left[key] = rows
}

// putLoadedLocked replaces what Home has for key and keeps the rows it has no more.
func (c *personalIdentityCache) putLoadedLocked(key string, slot personalIdentitySlot) {
	now := time.Now()
	for other, rows := range c.left {
		rows = slices.DeleteFunc(rows, func(row leftShelf) bool { return row.forgotten(now) })
		if c.left[other] = rows; len(rows) == 0 {
			delete(c.left, other)
		}
	}
	rows := slices.DeleteFunc(c.left[key], func(row leftShelf) bool {
		_, back := findPersonalShelf(slot.shelves, row.shelf.number)
		return back
	})
	// An unfinished list goes out, too, when there is no other.
	for _, shelf := range slices.Concat(c.loaded[key].shelves, c.loaded[key].unfinished) {
		_, stays := findPersonalShelf(slot.shelves, shelf.number)
		if stays || len(shelf.keys) == 0 || slices.ContainsFunc(rows, func(row leftShelf) bool { return row.shelf.number == shelf.number }) {
			continue
		}
		rows = append(rows, leaveShelf(shelf, now))
	}
	rows = rows[max(0, len(rows)-personalLeftRows):]
	if c.left == nil {
		c.left = map[string][]leftShelf{}
	}
	if c.left[key] = rows; len(rows) == 0 {
		delete(c.left, key)
	}
	if c.loaded == nil {
		c.loaded = map[string]personalIdentitySlot{}
	}
	c.loaded[key] = slot
}

// leftPersonalShelf is a row that Home had a moment ago or has not finished yet, with what
// the viewer may see of it now. The app that asks for it has its name from there. It has the
// first most titles, or all of them when most is 0.
func (i *instance) leftPersonalShelf(ctx context.Context, v *frontend.Viewer, dev frontend.Device, number int64, most int) (personalShelf, bool) {
	reader, ok := i.host.Experience.(frontend.TitleBatchReader)
	if v == nil || !ok {
		return personalShelf{}, false
	}
	cfg := i.personalConfig()
	key, savedKey := personalCacheKey(string(i.protocol), v, dev, cfg), personalSavedKey(string(i.protocol), v.ID, cfg)
	i.personal.mu.Lock()
	var left leftShelf
	if shelf, there := findPersonalFolder(i.personal.loaded[key].unfinished, number, dev.Language); there {
		left = leaveShelf(shelf, time.Time{})
	} else {
		now := time.Now()
		for _, row := range slices.Concat(i.personal.left[key], i.personal.left[savedKey]) {
			if row.forgotten(now) {
				continue
			}
			if shelf, there := findPersonalFolder([]personalShelf{row.shelf}, number, dev.Language); there {
				left.shelf = shelf
				break
			}
		}
	}
	i.personal.mu.Unlock()
	if len(left.shelf.keys) == 0 {
		return personalShelf{}, false
	}
	titles, err := leftTitles(frontend.WithPublishedAvailability(i.host.Experience.NoProviderWait(ctx)), reader, v, left.shelf.keys, most)
	shelf := left.shelf
	titles = slices.DeleteFunc(titles, func(title frontend.Title) bool {
		return shelf.only != "" && personalMediaType(title) != shelf.only
	})
	if err != nil || len(titles) == 0 {
		return personalShelf{}, false
	}
	shelf.titles, shelf.count = titles, len(titles)
	return shelf, true
}

const (
	// leftTitlesAtOnce is how many titles of such a row are read together: few enough that
	// a slow disk gets through them in a moment.
	leftTitlesAtOnce = 4
	// rowCountsPatience is how long an opened row waits for the numbers of its series.
	rowCountsPatience = 3 * time.Second
	// leftTitlesSpare is what the rest of the page has of the request's time.
	leftTitlesSpare = 3 * time.Second
)

// leftTitles reads the first most titles that the viewer may see. After a start they come
// from the disk one by one, so nothing is read that the app didn't ask for, and what is
// there when the time is up goes out: a row is never refused for its last titles.
func leftTitles(ctx context.Context, reader frontend.TitleBatchReader, v *frontend.Viewer, keys []frontend.RatingKey, most int) ([]frontend.Title, error) {
	atOnce := leftTitlesAtOnce
	if most <= 0 {
		most, atOnce = len(keys), len(keys)
	}
	var titles []frontend.Title
	for len(keys) > 0 && len(titles) < most {
		n := min(len(keys), atOnce)
		read, stop := ctx, context.CancelFunc(func() {})
		if end, ok := ctx.Deadline(); ok && len(titles) > 0 {
			read, stop = context.WithDeadline(ctx, end.Add(-leftTitlesSpare))
		}
		part, err := reader.BatchTitles(read, v, keys[:n])
		late := read.Err() != nil && ctx.Err() == nil
		stop()
		if err != nil {
			if late {
				break
			}
			return nil, err
		}
		for _, wanted := range keys[:n] {
			if at := slices.IndexFunc(part, func(t frontend.Title) bool { return t.Key == wanted }); at >= 0 {
				titles = append(titles, part[at])
			}
		}
		keys = keys[n:]
	}
	return titles[:min(len(titles), most)], nil
}

type personalCredit struct {
	request         *http.Request
	done            func()
	viewer          frontend.Viewer
	device          frontend.Device
	placement       frontend.Placement
	viewID          string
	rowID           string
	row             frontend.Row
	recommendations bool
}

// personalLoad is a running load of a viewer's shelves.
type personalLoad struct {
	done chan struct{}
	turn frontend.HomeTurn
}

type personalIdentityCache struct {
	mu       sync.Mutex
	items    map[string]personalIdentitySlot
	saved    map[string][]personalShelf
	loaded   map[string]personalIdentitySlot
	left     map[string][]leftShelf // rows that went out of loaded, by its key
	inflight map[string]*personalLoad
	// abandoned marks loads a reader stopped waiting for and answered
	// without; their completion is a settle event for that answer.
	abandoned    map[string]bool
	pending      []personalCredit
	issueTimer   *time.Timer
	creditsReady chan struct{}
	// listWaits is when a viewer without a whole list was first made to wait for its missing
	// rows. A row that never comes is not waited for at every question.
	listWaits map[string]time.Time
	// saveSeq numbers each viewer's saved list, so a save deferred behind a
	// play start never overwrites a newer one.
	saveSeq map[string]uint64
}

// personalSaveDeferLimit bounds how long a background save of a viewer's
// library list waits for foreground play preparations to finish. After it
// the save runs anyway.
const personalSaveDeferLimit = 10 * time.Second

type policyGeneration interface {
	PolicyGeneration(context.Context) (int64, error)
}

func (i *instance) policyGeneration(ctx context.Context) int64 {
	src, ok := i.host.Experience.(policyGeneration)
	if !ok || src == nil {
		return 0
	}
	gen, err := src.PolicyGeneration(ctx)
	if err != nil {
		return 0
	}
	return gen
}

type personalHomeStamp struct {
	policy          int64
	recommendations uint64
}

// Personal folders and their loaded shelves both follow Home publications.
func (i *instance) personalHomeGeneration(ctx context.Context, viewerID int64) personalHomeStamp {
	stamp := personalHomeStamp{policy: i.policyGeneration(ctx)}
	if revision := i.host.RecommendationRevision; revision != nil {
		stamp.recommendations = revision(viewerID)
	}
	return stamp
}

func personalCacheKey(protocol string, v *frontend.Viewer, dev frontend.Device, cfg personalHomeConfig) string {
	return fmt.Sprintf("%s\n%d\n%q\n%q\n%q\n%q\n%q\n%s", protocol, v.ID, dev.ID, dev.Language, dev.Product, dev.Platform, dev.DeviceName, personalConfigKey(cfg))
}

// personalShelves is the cached identity list. It never builds row items and
// never waits on a model. A request serves the last list for this device, or
// the last list saved for this viewer, and refreshes in
// the background.
func (i *instance) personalShelves(r *http.Request, v *frontend.Viewer) []personalShelf {
	return i.personalShelvesWithWait(r, v, 0)
}

func (i *instance) personalShelvesWithWait(r *http.Request, v *frontend.Viewer, wait time.Duration) []personalShelf {
	cfg := i.personalConfig()
	if v == nil || i.host.Experience == nil {
		return nil
	}
	dev := device(r)
	if dev.ID == "" {
		return nil
	}
	if p, ok := i.callerPrincipal(r); ok && p.viewer.ID != v.ID {
		// An owner reading another viewer's record gets that viewer's
		// saved list. Shelves are built for the device that shows them,
		// so building them for the owner's device here would be wasted.
		return i.savedPersonalShelves(r, v.ID, cfg)
	}
	key := personalCacheKey(string(i.protocol), v, dev, cfg)
	gen := i.personalHomeGeneration(r.Context(), v.ID)
	i.personal.mu.Lock()
	slot, ok := i.personal.items[key]
	saved := i.personal.saved[personalSavedKey(string(i.protocol), v.ID, cfg)]
	fresh := ok && time.Since(slot.at) < personalIdentityTTL && slot.gen == gen
	var load *personalLoad
	if !fresh && !i.personalLoadPendingLocked(key, gen) {
		load = i.fillPersonalShelvesLocked(key, gen, cfg, v, dev)
	}
	i.personal.mu.Unlock()
	if !ok && len(saved) == 0 {
		saved = i.readPersonalIdentities(r.Context(), v.ID, cfg)
	}
	if load != nil && wait > 0 && len(slot.shelves) == 0 && len(saved) == 0 {
		ctx, cancel := context.WithTimeout(r.Context(), wait)
		defer cancel()
		left := load.turn.Awaited()
		select {
		case <-load.done:
			i.personal.mu.Lock()
			slot, ok = i.personal.items[key]
			saved = i.personal.saved[personalSavedKey(string(i.protocol), v.ID, cfg)]
			i.personal.mu.Unlock()
		case <-ctx.Done():
			left(r.Context())
		}
	}
	if fresh {
		return cloneShelves(slot.shelves)
	}
	if ok {
		return i.withoutEmptied(r.Context(), v, cloneShelves(slot.shelves))
	}
	if len(saved) > 0 {
		return i.withoutEmptied(r.Context(), v, cloneShelves(saved))
	}
	return nil
}

// personalLoadPendingLocked reports whether the last load for key ended
// with deferred work unfinished and none of that work has settled since.
func (i *instance) personalLoadPendingLocked(key string, gen personalHomeStamp) bool {
	slot, ok := i.personal.loaded[key]
	return ok && slot.pending && slot.gen == gen && slot.epoch == frontend.HomeWorkEpoch() && time.Since(slot.at) < personalIdentityTTL
}

// fillPersonalShelvesLocked joins or registers a load while the caller still
// holds personal.mu from checking the cache.
func (i *instance) fillPersonalShelvesLocked(key string, gen personalHomeStamp, cfg personalHomeConfig, v *frontend.Viewer, dev frontend.Device) *personalLoad {
	if load := i.personal.inflight[key]; load != nil {
		return load
	}
	if i.personal.inflight == nil {
		i.personal.inflight = map[string]*personalLoad{}
	}
	viewer := *v
	done := make(chan struct{})
	load := &personalLoad{done: done}
	i.personal.inflight[key] = load
	if !i.startBackground(func(parent context.Context) {
		var releaseWaiters sync.Once
		finished := func() {
			releaseWaiters.Do(func() {
				i.personal.mu.Lock()
				delete(i.personal.inflight, key)
				close(done)
				i.personal.mu.Unlock()
			})
		}
		defer finished()
		ctx, finishBuild, admitted := frontend.StartHomeBuild(parent, &load.turn, func(stage string) {
			if i.host.Log != nil {
				i.host.Log.Warn("Personal shelves took too long to load", "protocol", i.protocol, "stage", stage)
			}
		})
		if !admitted {
			return
		}
		loaded := func() []personalShelf {
			defer finishBuild()
			var work frontend.HomeWork
			epoch := frontend.HomeWorkEpochFor(ctx)
			// allowedShelves judges what a change overtook.
			shelves := i.loadPersonalShelves(frontend.WithRowsJudgedAgain(work.Observe(frontend.WithKeptHome(ctx))), &viewer, dev)
			if ctx.Err() != nil {
				return nil
			}
			if i.policyGeneration(ctx) != gen.policy {
				// It moves with every change to a title anywhere, so while
				// titles are written no build would ever count. This one
				// does for those who wait for it, without what the viewer
				// may not see now. Later requests get a new one.
				var err error
				if shelves, err = i.allowedShelves(ctx, &viewer, dev, shelves); err != nil {
					return nil
				}
			}
			if work.Pending() {
				// Clients keep the folder list, so an incomplete load is not
				// shown. Remember that it was incomplete: loading again before
				// the pending work settles reads the same unfinished inputs.
				i.personal.mu.Lock()
				var held []personalShelf
				if mayReuseStalePersonalFolders(v) {
					held = i.withHeldShelvesLocked(key, gen, shelves)
				}
				i.personal.putLoadedLocked(key, personalIdentitySlot{at: time.Now(), gen: gen, load: done, shelves: held, pending: true, epoch: epoch, unfinished: shelves, awaited: work.Awaited()})
				i.personal.mu.Unlock()
				return nil
			}
			return shelves
		}()
		i.personal.mu.Lock()
		abandoned := i.personal.abandoned[key]
		delete(i.personal.abandoned, key)
		i.personal.mu.Unlock()
		if loaded == nil {
			return
		}
		save := i.rememberLoaded(key, gen, done, cfg, &viewer, loaded)
		// Publish both in-memory caches before releasing waiters. The disk
		// copy can follow independently.
		finished()
		if abandoned {
			frontend.HomeWorkSettled()
		}
		if save != nil {
			i.savePersonalIdentitiesAfterPlays(parent, save)
		}
	}) {
		delete(i.personal.inflight, key)
		close(done)
	}
	return load
}

// InvalidatePersonalHome makes the next client request refresh the shelf list.
func (i *instance) InvalidatePersonalHome(viewerID int64) { i.renewPersonalHome(viewerID, false) }

// renewPersonalHome lets the next request make the rows anew. When it is because Ether has
// others for the viewer now, those of before can still be opened (leftPersonalShelf). When
// they have done something themselves, a row that is empty then is so on purpose.
func (i *instance) renewPersonalHome(viewerID int64, keep bool) {
	prefix := fmt.Sprintf("%s\n%d\n", i.protocol, viewerID)
	i.personal.mu.Lock()
	defer i.personal.mu.Unlock()
	for key, slot := range i.personal.items {
		if strings.HasPrefix(key, prefix) {
			slot.at = time.Time{}
			i.personal.items[key] = slot
		}
	}
	if !keep {
		for key, rows := range i.personal.left {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			// The list of before the start is still given out until there is another.
			rows = slices.DeleteFunc(rows, func(row leftShelf) bool { return !row.at.IsZero() })
			for n := range rows {
				rows[n].last = true
			}
			if i.personal.left[key] = rows; len(rows) == 0 {
				delete(i.personal.left, key)
			}
		}
	}
	for key := range i.personal.loaded {
		if strings.HasPrefix(key, prefix) {
			if slot := i.personal.loaded[key]; keep {
				// They are of an older Home now. The app has their names until it is given
				// others, however long it is until it asks: they go when a new one is made.
				slot.at, slot.gen.recommendations = time.Time{}, ^uint64(0)
				i.personal.loaded[key] = slot
				continue
			}
			delete(i.personal.loaded, key)
		}
	}
}

func cloneShelves(in []personalShelf) []personalShelf {
	out := make([]personalShelf, len(in))
	copy(out, in)
	return out
}

func cloneLoaded(in []personalShelf) []personalShelf {
	if in == nil {
		return nil
	}
	out := make([]personalShelf, len(in))
	for i, shelf := range in {
		shelf.titles = append([]frontend.Title(nil), shelf.titles...)
		out[i] = shelf
	}
	return out
}

func personalSavedKey(protocol string, viewerID int64, cfg personalHomeConfig) string {
	return fmt.Sprintf("%s\n%d\n%s", protocol, viewerID, personalConfigKey(cfg))
}

// personalConfigKey names the form of the saved lists as well. Those of v3 don't have the
// titles of their rows: a row that Home no longer has would be empty, so they are not used.
func personalConfigKey(cfg personalHomeConfig) string {
	return "designer-v4\n" + cfg.layout
}

type storedPersonalShelf struct {
	TitleMessage   *rowtext.Message    `json:"titleMessage,omitempty"`
	Purpose        frontend.RowPurpose `json:"purpose,omitempty"`
	RankedTop10    bool                `json:"rankedTop10,omitempty"`
	PreviewOnFocus bool                `json:"previewOnFocus,omitempty"`
	Layout         string              `json:"layout,omitempty"`
	Card           string              `json:"card,omitempty"`
	CleanBackdrop  bool                `json:"cleanBackdrop,omitempty"`
	Number         int64               `json:"number"`
	WireID         string              `json:"wireID"`
	Name           string              `json:"name"`
	Kind           string              `json:"kind"`
	Count          int                 `json:"count"`
	// Titles are those of the row, for when Home no longer has it.
	Titles []frontend.RatingKey `json:"titles,omitempty"`
	Parts  []personalPart       `json:"parts,omitempty"`
}

func encodeShelves(in []personalShelf) ([]byte, error) {
	out := make([]storedPersonalShelf, len(in))
	for i, shelf := range in {
		present := shelf.row.Layout.Present
		out[i] = storedPersonalShelf{
			TitleMessage:   shelf.row.TitleMessage,
			Purpose:        shelf.row.Purpose,
			PreviewOnFocus: shelf.row.PreviewOnFocus,
			RankedTop10:    shelf.row.RankedTop10,
			Layout:         present.Layout,
			Card:           present.Card,
			CleanBackdrop:  present.CleanBackdrop,
			Number:         shelf.number,
			WireID:         shelf.wireID,
			Name:           shelf.name,
			Kind:           shelf.kind,
			Count:          shelf.count,
			Titles:         shelf.keys,
			Parts:          shelf.parts,
		}
	}
	return json.Marshal(out)
}

func decodeShelves(body []byte) ([]personalShelf, error) {
	var stored []storedPersonalShelf
	if err := json.Unmarshal(body, &stored); err != nil {
		return nil, err
	}
	out := make([]personalShelf, 0, len(stored))
	for _, shelf := range stored {
		if shelf.WireID == "" || shelf.Name == "" {
			continue
		}
		row := frontend.Row{
			TitleMessage:   shelf.TitleMessage,
			Purpose:        shelf.Purpose,
			PreviewOnFocus: shelf.PreviewOnFocus,
			RankedTop10:    shelf.RankedTop10,
		}
		row.Layout.Present.Layout = shelf.Layout
		row.Layout.Present.Card = shelf.Card
		row.Layout.Present.CleanBackdrop = shelf.CleanBackdrop
		out = append(out, personalShelf{
			number:    shelf.Number,
			wireID:    shelf.WireID,
			name:      shelf.Name,
			kind:      shelf.Kind,
			count:     shelf.Count,
			keys:      shelf.Titles,
			parts:     shelf.Parts,
			placement: frontend.PlacementHome,
			row:       row,
		})
	}
	return out, nil
}

func (i *instance) storePersonalIdentities(key string, gen personalHomeStamp, cfg personalHomeConfig, v *frontend.Viewer, identities []personalShelf) {
	if save := i.cachePersonalIdentities(key, gen, cfg, v, identities); save != nil {
		i.savePersonalIdentities(save)
	}
}

// personalHomeSave is one viewer's library list waiting to be written.
type personalHomeSave struct {
	cfg        personalHomeConfig
	viewerID   int64
	savedKey   string
	seq        uint64
	identities []personalShelf
}

// cachePersonalIdentities updates the in-memory lists and returns the disk
// save to run, or nil when there is none.
func (i *instance) cachePersonalIdentities(key string, gen personalHomeStamp, cfg personalHomeConfig, v *frontend.Viewer, identities []personalShelf) *personalHomeSave {
	i.personal.mu.Lock()
	defer i.personal.mu.Unlock()
	return i.cachePersonalIdentitiesLocked(key, gen, cfg, v, identities)
}

func (i *instance) cachePersonalIdentitiesLocked(key string, gen personalHomeStamp, cfg personalHomeConfig, v *frontend.Viewer, identities []personalShelf) *personalHomeSave {
	if cfg != i.personalConfig() {
		return nil
	}
	if i.personal.items == nil {
		i.personal.items = map[string]personalIdentitySlot{}
	}
	if i.personal.saved == nil {
		i.personal.saved = map[string][]personalShelf{}
	}
	i.personal.items[key] = personalIdentitySlot{at: time.Now(), gen: gen, shelves: identities}
	savedKey := personalSavedKey(string(i.protocol), v.ID, cfg)
	i.personal.saved[savedKey] = cloneShelves(identities)
	delete(i.personal.listWaits, savedKey)
	rows := slices.DeleteFunc(i.personal.left[savedKey], func(row leftShelf) bool { return row.last })
	for n := range rows {
		if rows[n].at.IsZero() {
			rows[n].at = time.Now()
		}
	}
	if len(rows) == 0 {
		delete(i.personal.left, savedKey)
	} else {
		i.personal.left[savedKey] = rows
	}
	prefix := fmt.Sprintf("%s\n%d\n", i.protocol, v.ID)
	for existing := range i.personal.saved {
		if strings.HasPrefix(existing, prefix) && !strings.HasSuffix(existing, "\n"+personalConfigKey(cfg)) {
			delete(i.personal.saved, existing)
		}
	}
	for existing := range i.personal.loaded {
		if strings.HasPrefix(existing, prefix) && !strings.HasSuffix(existing, "\n"+personalConfigKey(cfg)) {
			delete(i.personal.loaded, existing)
		}
	}
	for existing := range i.personal.items {
		if strings.HasPrefix(existing, prefix) && !strings.HasSuffix(existing, "\n"+personalConfigKey(cfg)) {
			delete(i.personal.items, existing)
		}
	}
	if i.personal.saveSeq == nil {
		i.personal.saveSeq = map[string]uint64{}
	}
	i.personal.saveSeq[savedKey]++
	seq := i.personal.saveSeq[savedKey]
	if i.host.PersonalHomes == nil {
		return nil
	}
	return &personalHomeSave{cfg: cfg, viewerID: v.ID, savedKey: savedKey, seq: seq, identities: identities}
}

// savePersonalIdentitiesAfterPlays writes a background save once no
// foreground play preparation is running, waiting at most
// personalSaveDeferLimit: the write would otherwise queue for SQLite's
// single writer ahead of the play's own writes. It is deferred, never dropped;
// only a newer save of the same list replaces it.
func (i *instance) savePersonalIdentitiesAfterPlays(ctx context.Context, save *personalHomeSave) {
	if waited, deferred := i.plays.waitIdle(ctx, personalSaveDeferLimit); deferred && i.host.Log != nil {
		i.host.Log.Info("personal home save deferred", "frontend", i.protocol, "deferred_ms", waited.Milliseconds())
	}
	i.savePersonalIdentities(save)
}

func (i *instance) savePersonalIdentities(save *personalHomeSave) {
	if save == nil || i.host.PersonalHomes == nil || save.cfg != i.personalConfig() {
		return
	}
	i.personal.mu.Lock()
	superseded := i.personal.saveSeq[save.savedKey] != save.seq
	i.personal.mu.Unlock()
	if superseded {
		return
	}
	body, err := encodeShelves(save.identities)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(i.life, 2*time.Second)
	defer cancel()
	if err := i.host.PersonalHomes.SavePersonalHome(ctx, string(i.protocol), save.viewerID, personalConfigKey(save.cfg), body); err != nil && i.host.Log != nil {
		i.host.Log.Warn("personal home save", "err", err)
	}
}

// PreparePersonalHomes retains explicit identity warmup for callers that ask
// for it. Runtime listeners load the saved list by viewer as needed.
func (i *instance) PreparePersonalHomes(ctx context.Context) {
	if i.host.PersonalHomes == nil {
		return
	}
	users, err := i.host.PersonalHomes.PersonalHomeViewers(ctx)
	if err != nil {
		return
	}
	cfg := i.personalConfig()
	for _, user := range users {
		i.readPersonalIdentities(ctx, user.ID, cfg)
	}
}

// savedPersonalShelves is a viewer's last saved list, read from a page batch
// when the request prepared one.
func (i *instance) savedPersonalShelves(r *http.Request, viewerID int64, cfg personalHomeConfig) []personalShelf {
	i.personal.mu.Lock()
	saved := i.personal.saved[personalSavedKey(string(i.protocol), viewerID, cfg)]
	i.personal.mu.Unlock()
	if len(saved) == 0 {
		page, ok := r.Context().Value(personalHomePageKey{}).(personalHomePage)
		if ok && page.cfg == cfg && page.read[viewerID] {
			return nil
		}
		saved = i.readPersonalIdentities(r.Context(), viewerID, cfg)
	}
	return cloneShelves(saved)
}

type personalHomePageKey struct{}

// personalHomePage lists the viewers whose saved lists a page read in one
// statement. The lists themselves are in personal.saved.
type personalHomePage struct {
	cfg  personalHomeConfig
	read map[int64]bool
}

type personalHomeBatch interface {
	LoadPersonalHomes(ctx context.Context, protocol string, viewerIDs []int64, config string) (map[int64][]byte, error)
}

// withSavedPersonalHomes reads the saved lists of a page of viewers at once,
// so listing viewers costs the same number of queries for any page size.
func (i *instance) withSavedPersonalHomes(ctx context.Context, viewerIDs []int64) context.Context {
	batch, ok := i.host.PersonalHomes.(personalHomeBatch)
	if !ok || i.host.Experience == nil || len(viewerIDs) == 0 {
		return ctx
	}
	cfg := i.personalConfig()
	missing := make([]int64, 0, len(viewerIDs))
	i.personal.mu.Lock()
	for _, id := range viewerIDs {
		if len(i.personal.saved[personalSavedKey(string(i.protocol), id, cfg)]) == 0 {
			missing = append(missing, id)
		}
	}
	i.personal.mu.Unlock()
	if len(missing) == 0 {
		return ctx
	}
	bodies, err := batch.LoadPersonalHomes(ctx, string(i.protocol), missing, personalConfigKey(cfg))
	if err != nil {
		return ctx
	}
	page := personalHomePage{cfg: cfg, read: make(map[int64]bool, len(missing))}
	i.personal.mu.Lock()
	defer i.personal.mu.Unlock()
	for _, id := range missing {
		page.read[id] = true
		if len(bodies[id]) == 0 {
			continue
		}
		shelves, err := decodeShelves(bodies[id])
		if err != nil || len(shelves) == 0 {
			continue
		}
		key := personalSavedKey(string(i.protocol), id, cfg)
		if len(i.personal.saved[key]) == 0 {
			i.personal.putSavedLocked(key, shelves)
		}
	}
	return context.WithValue(ctx, personalHomePageKey{}, page)
}

func (i *instance) readPersonalIdentities(ctx context.Context, viewerID int64, cfg personalHomeConfig) []personalShelf {
	if i.host.PersonalHomes == nil {
		return nil
	}
	body, err := i.host.PersonalHomes.LoadPersonalHome(ctx, string(i.protocol), viewerID, personalConfigKey(cfg))
	if err != nil || len(body) == 0 {
		return nil
	}
	shelves, err := decodeShelves(body)
	if err != nil || len(shelves) == 0 {
		return nil
	}
	i.personal.mu.Lock()
	defer i.personal.mu.Unlock()
	key := personalSavedKey(string(i.protocol), viewerID, cfg)
	if current := i.personal.saved[key]; len(current) > 0 {
		return current
	}
	i.personal.putSavedLocked(key, shelves)
	return shelves
}

// RefreshPersonalHome marks a viewer's shelves for refresh on their next visit.
func (i *instance) RefreshPersonalHome(userID int64) {
	if userID != 0 {
		i.renewPersonalHome(userID, true)
	}
}

// allowedShelves takes the titles out of shelves that the viewer may not see
// now, and the shelves that nothing is left of.
func (i *instance) allowedShelves(ctx context.Context, v *frontend.Viewer, dev frontend.Device, shelves []personalShelf) ([]personalShelf, error) {
	var keys []frontend.RatingKey
	seen := map[frontend.RatingKey]bool{}
	for _, shelf := range shelves {
		for _, title := range shelf.titles {
			if !seen[title.Key] {
				seen[title.Key] = true
				keys = append(keys, title.Key)
			}
		}
	}
	if len(keys) == 0 {
		return shelves, nil
	}
	reader, ok := i.host.Experience.(frontend.TitleBatchReader)
	if !ok {
		return nil, frontend.ErrNotAvailable
	}
	ctx = frontend.WithPublishedAvailability(i.host.Experience.NoProviderWait(frontend.WithFreshRequestMemo(reqmemo.Detach(ctx))))
	titles, err := reader.BatchTitles(ctx, v, keys)
	if err != nil {
		return nil, err
	}
	allowed := make(map[frontend.RatingKey]bool, len(titles))
	for _, title := range titles {
		allowed[title.Key] = true
	}
	var out []personalShelf
	for _, shelf := range shelves {
		if len(shelf.titles) > 0 {
			shelf.titles = slices.DeleteFunc(slices.Clone(shelf.titles), func(t frontend.Title) bool { return !allowed[t.Key] })
			shelf.row.Items = slices.DeleteFunc(slices.Clone(shelf.row.Items), func(t frontend.Title) bool { return !allowed[t.Key] })
			shelf.row.Entries = slices.DeleteFunc(slices.Clone(shelf.row.Entries), func(e frontend.RowEntry) bool {
				return e.Kind == frontend.RowEntryTitle && e.Title != nil && !allowed[e.Title.Key]
			})
			if len(shelf.titles) == 0 && personalCollectionCount(shelf.row)+personalPlaylistCount(shelf.row) == 0 {
				continue
			}
			if personalCollectionCount(shelf.row)+personalPlaylistCount(shelf.row) == 0 {
				// The whole list behind the folder is counted anew, too.
				shelf.count = len(shelf.titles)
				splitPersonalRow(v.ID, shelf.row.ID, &shelf, personalKindCounts(shelf.titles))
				i.measurePersonalShelf(ctx, v, dev, &shelf)
			}
		}
		out = append(out, shelf)
	}
	return out, nil
}

func (i *instance) loadPersonalShelves(ctx context.Context, v *frontend.Viewer, dev frontend.Device) []personalShelf {
	if v == nil || i.host.Experience == nil || dev.ID == "" {
		return nil
	}
	rows, err := i.personalHomeRows(ctx, v, dev)
	if err != nil {
		return nil
	}
	shelves := shelvesFromRows(v, rows, frontend.PlacementHome, "")
	for n := range shelves {
		i.measurePersonalShelf(ctx, v, dev, &shelves[n])
	}
	return shelves
}

func shelvesFromRows(v *frontend.Viewer, rows []frontend.Row, placement frontend.Placement, viewID string) []personalShelf {
	out := make([]personalShelf, 0, len(rows))
	seen := map[string]bool{}
	for _, row := range rows {
		if row.ID == "" || seen[row.ID] || !personalShelfCompatible(row) {
			continue
		}
		titles := personalTitles(row)
		collections := personalCollectionCount(row)
		playlists := personalPlaylistCount(row)
		if len(titles) == 0 && collections == 0 && playlists == 0 {
			continue
		}
		seen[row.ID] = true
		rowKey := row.ID
		if viewID != "" {
			rowKey = "library:" + viewID + ":" + row.ID
		}
		number := personalViewNumber(v.ID, rowKey)
		wire, err := ids.GUID(ids.View, number)
		if err != nil {
			continue
		}
		shelf := personalShelf{number: number, wireID: wire, name: personalLibraryName(row), kind: personalCollectionType(titles), count: len(titles), placement: placement, viewID: viewID, row: row, titles: titles}
		if collections > 0 {
			shelf.count = collections
			if slices.ContainsFunc(row.Entries, func(entry frontend.RowEntry) bool {
				return entry.Collection != nil && entry.Collection.Key.IsHomeNetwork()
			}) {
				shelf.kind = "tvshows"
			} else if row.Layout.Present.Card == "landscape" {
				shelf.kind = "mixed"
			}
		}
		if playlists > 0 {
			shelf.count = playlists
			shelf.kind = "playlists"
		}
		if collections+playlists == 0 {
			shelf.keys = personalShelfKeys(shelf)
		}
		if collections == 0 && playlists == 0 {
			splitPersonalRow(v.ID, rowKey, &shelf, personalKindCounts(titles))
		}
		out = append(out, shelf)
	}
	return out
}

// personalShelfCompatible reports whether a Recommendations row becomes a
// personal Home folder. Explicit activity rows have Designer identities;
// implicit activity stays on the native endpoints. Live and plugin surfaces
// use their own client representations.
func personalShelfCompatible(row frontend.Row) bool {
	if row.Layout.Present.Surface != nil {
		return false
	}
	if personalActivityRow(row) {
		return row.Layout.Present.RowID != ""
	}
	return row.Purpose != frontend.RowLive && row.Purpose != frontend.RowRecentContexts
}

func personalActivityRow(row frontend.Row) bool {
	return row.Purpose == frontend.RowContinue || row.Purpose == frontend.RowNextUp
}

// These clients have their own activity sections. Emby also supplies native
// section types in HomeSections, where the server can specify their position.
func (i *instance) nativeHomeActivity(r *http.Request) bool {
	if i.protocol == "emby" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(device(r).Client)) {
	case "jellyfin web", "jellyfin-web", "swiftfin", "findroid", "streamyfin", "jellyfin android tv",
		"jellyfin for android tv", "jellyfin roku", "jellyfin for roku", "infuse-direct", "infuse":
		return true
	}
	return false
}

func (i *instance) personalViewShelves(r *http.Request, shelves []personalShelf) []personalShelf {
	native, split := i.nativeHomeActivity(r), i.splitsMixedRows(r)
	if !native && !split {
		return shelves
	}
	views := make([]personalShelf, 0, len(shelves))
	for _, shelf := range shelves {
		switch {
		case native && personalActivityRow(shelf.row):
		case split && len(shelf.parts) > 0:
			views = append(views, personalParts(device(r).Language, shelf)...)
		default:
			views = append(views, shelf)
		}
	}
	return views
}

func (i *instance) configurationShelves(r *http.Request, v *frontend.Viewer) []personalShelf {
	return i.personalViewShelves(r, i.personalShelvesWithWait(r, v, personalConfigurationWait))
}

func personalCollectionCount(row frontend.Row) int {
	count := 0
	for _, entry := range row.Entries {
		if entry.Kind == frontend.RowEntryCollection && entry.Collection != nil {
			count++
		}
	}
	return count
}

func personalPlaylistCount(row frontend.Row) int {
	count := 0
	for _, entry := range row.Entries {
		if entry.Kind == frontend.RowEntryPlaylist && entry.Playlist != nil {
			count++
		}
	}
	return count
}

func (i *instance) writePersonalPlaylists(w http.ResponseWriter, r *http.Request, shelf personalShelf, q frontend.ItemQuery, latest bool) {
	allowed := len(q.Types) == 0 && len(q.UnservedTypes) == 0
	for _, typ := range q.UnservedTypes {
		allowed = allowed || strings.EqualFold(typ, "playlist")
	}
	var playlists []*frontend.Playlist
	if allowed {
		for _, entry := range shelf.row.Entries {
			if entry.Kind == frontend.RowEntryPlaylist && entry.Playlist != nil {
				playlists = append(playlists, entry.Playlist)
			}
		}
	}
	total := len(playlists)
	start, end := min(max(q.Offset, 0), total), total
	if q.Limit > 0 {
		end = start + min(q.Limit, total-start)
	}
	if !beginItemPage(w, r) {
		return
	}
	titles := make([]frontend.Title, 0, end-start)
	for _, playlist := range playlists[start:end] {
		titles = append(titles, frontend.Title{Key: playlist.Key})
	}
	images := i.gridImageRows(r, titles, nil, []string{frontend.ImagePoster})
	items := make([]any, 0, end-start)
	for _, playlist := range playlists[start:end] {
		item := i.playlistDTO(*playlist)
		for key, value := range images[playlist.Key] {
			item[key] = value
		}
		items = append(items, item)
	}
	if latest {
		i.replyItems(w, r, items)
		return
	}
	i.replyItems(w, r, i.queryResult(items, total, q.Offset))
}

func personalTitles(row frontend.Row) []frontend.Title {
	seen := map[frontend.RatingKey]bool{}
	var out []frontend.Title
	add := func(title frontend.Title) {
		if title.Key == 0 || seen[title.Key] {
			return
		}
		seen[title.Key] = true
		out = append(out, title)
	}
	if len(row.Entries) > 0 {
		for _, entry := range row.Entries {
			if entry.Kind == frontend.RowEntryTitle && entry.Title != nil {
				add(*entry.Title)
			}
		}
		return out
	}
	for _, title := range row.Items {
		add(title)
	}
	return out
}

func personalLibraryName(row frontend.Row) string {
	title := strings.TrimSpace(row.Title)
	if title != "" {
		return row.Title
	}
	switch row.Kind {
	case "top-10", "top-10-today":
		return "For You"
	case "trending", "trending-in-your-taste", "trending-with-fans":
		return "Trending"
	case "because-you-watched":
		return "Similar Picks"
	case "fans-also-loved":
		return "Fans Also Loved"
	case "new-releases", "new-this-week":
		return "New Releases"
	default:
		return "For You"
	}
}

func personalSeed(title string, prefixes ...string) (string, bool) {
	lower := strings.ToLower(title)
	for _, prefix := range prefixes {
		if strings.HasPrefix(lower, prefix) {
			seed := strings.Trim(strings.TrimSpace(title[len(prefix):]), " .…")
			if seed != "" {
				return seed, true
			}
		}
	}
	return "", false
}

func personalCollectionType(titles []frontend.Title) string {
	shows := 0
	for _, title := range titles {
		if title.Type == "show" || title.Type == "season" || title.Type == "episode" {
			shows++
		}
	}
	if len(titles) > 0 && shows == len(titles) {
		return "tvshows"
	}
	return "movies"
}

func findPersonalShelf(shelves []personalShelf, number int64) (personalShelf, bool) {
	for _, shelf := range shelves {
		if shelf.number == number {
			return shelf, true
		}
	}
	return personalShelf{}, false
}

// Saved folder metadata has no authorization revision. Viewers with restricted
// access need a folder derived from their current Home build.
func mayReuseStalePersonalFolders(v *frontend.Viewer) bool {
	return v != nil && v.IsOwner && !v.Delegated && !v.PlexRestricted && len(v.AllowedLibraries) == 0 && v.MaxContentRating == ""
}

// personalByNumber reads one folder with its titles. While a build runs it
// answers from the titles of the last one, and a folder without any waits for
// the build: an empty page would tell the client the folder has nothing in it.
// Clients remember folder ids, so a folder this client is not listed answers as
// a missing one.
func (i *instance) personalByNumber(r *http.Request, v *frontend.Viewer, number int64) (personalShelf, bool) {
	return i.personalByNumberUpTo(r, v, number, 0)
}

// personalByNumberUpTo is personalByNumber for a page that needs no more than the first most
// titles, nor how many there are. The folder may have more.
func (i *instance) personalByNumberUpTo(r *http.Request, v *frontend.Viewer, number int64, most int) (personalShelf, bool) {
	read := func(ctx context.Context, wait time.Duration) (shelf personalShelf, found, current bool) {
		shelves := i.loadedPersonalShelvesWithin(ctx, v, device(r), wait)
		current = shelves != nil
		if !current && mayReuseStalePersonalFolders(v) {
			shelves = i.heldPersonalShelves(ctx, v, device(r))
		}
		shelf, found = findPersonalShelf(i.personalViewShelves(r, shelves), number)
		return shelf, found, current
	}
	shelf, found, current := read(r.Context(), personalConfigurationWait)
	if !found {
		if left, ok := i.leftPersonalShelf(r.Context(), v, device(r), number, most); ok {
			return left, true
		}
	}
	// A Home build holds one of the few slots the shelf build needs too, so it
	// waits before it takes its slot (buildMediaHome).
	if found || current || frontend.FullHomeBuild(r.Context()) || i.unlistedPersonalFolder(r, v, number) {
		return shelf, found
	}
	ctx, cancel := context.WithTimeout(r.Context(), personalFolderWait)
	defer cancel()
	err := frontend.DuringPublicationWait(ctx, func() error {
		// The first build may have started before the change that made this
		// read miss. The next one starts after it.
		for range 2 {
			if shelf, found, current = read(ctx, 0); found || current {
				break
			}
		}
		return nil
	})
	if end, _ := ctx.Deadline(); err == nil && !found && !current && i.awaitUnfinishedShelves(ctx, v, device(r), end) {
		// It is in the list from before the start, and the viewer's own rows are on their way.
		if shelf, found, _ = read(ctx, 0); !found {
			shelf, found = i.leftPersonalShelf(ctx, v, device(r), number, most)
		}
	}
	return shelf, found && err == nil
}

// personalFolderByNumber reads a folder's identity. Clients keep folder ids,
// so one in the viewer's last list answers from it while a newer list builds.
func (i *instance) personalFolderByNumber(r *http.Request, v *frontend.Viewer, number int64) (personalShelf, bool) {
	if mayReuseStalePersonalFolders(v) {
		shelves, _ := i.previousPersonalShelves(r.Context(), v, device(r))
		if shelf, ok := findPersonalShelf(i.personalViewShelves(r, shelves), number); ok {
			return shelf, true
		}
	}
	return i.personalByNumber(r, v, number)
}

// unlistedPersonalFolder reports a folder in the viewer's last list that this
// client is not listed, so a read of it need not wait for a newer list. The
// last list decides only for a viewer who may be answered from it.
func (i *instance) unlistedPersonalFolder(r *http.Request, v *frontend.Viewer, number int64) bool {
	if !mayReuseStalePersonalFolders(v) {
		return false
	}
	shelves, _ := i.previousPersonalShelves(r.Context(), v, device(r))
	if _, known := findPersonalShelf(shelves, number); !known {
		return false
	}
	_, listed := findPersonalShelf(i.personalViewShelves(r, shelves), number)
	return !listed
}

// heldPersonalShelves are the shelves of this device's last build, finished or
// not, while the viewer's policy is still the one they were read under. They
// can be out of date or incomplete, so they never answer the folder list.
func (i *instance) heldPersonalShelves(ctx context.Context, v *frontend.Viewer, dev frontend.Device) []personalShelf {
	if v == nil {
		return nil
	}
	policy := i.policyGeneration(ctx)
	i.personal.mu.Lock()
	slot := i.personal.loaded[personalCacheKey(string(i.protocol), v, dev, i.personalConfig())]
	i.personal.mu.Unlock()
	if slot.gen.policy != policy {
		return nil
	}
	return cloneLoaded(slot.shelves)
}

// withHeldShelvesLocked adds to an incomplete load the listed folders it is
// missing, with the titles of the load before it.
func (i *instance) withHeldShelvesLocked(key string, gen personalHomeStamp, shelves []personalShelf) []personalShelf {
	held := cloneLoaded(shelves)
	last := i.personal.loaded[key]
	if last.gen.policy != gen.policy {
		return held
	}
	listed := i.personal.items[key].shelves
	for _, shelf := range last.shelves {
		_, read := findPersonalShelf(shelves, shelf.number)
		if _, ok := findPersonalShelf(listed, shelf.number); ok && !read {
			held = append(held, shelf)
		}
	}
	return held
}

// layoutPersonalShelves reads the shelves that define a client's Home layout:
// the folder list and Emby's HomeSections. Clients keep that list, so a
// viewer without one waits for the shared build to finish rather than
// answering without the owner's rows. A viewer with a list from an earlier
// build is answered with it while a newer build runs.
//
// When rows are missing from the finished build, it is asked again once they are
// ready, for as long as somebody can be expected to wait. Then the list has those
// that are ready, and whole is false: the app has to be told. It is never refused
// and never saved like that. A viewer waits for missing rows once, not at every
// question, and never for a source that has failed.
func (i *instance) layoutPersonalShelves(ctx context.Context, v *frontend.Viewer, dev frontend.Device) (shelves []personalShelf, whole bool) {
	if shelves, ok := i.previousPersonalShelves(ctx, v, dev); ok {
		return shelves, true
	}
	var ready []personalShelf
	for {
		wait := time.Duration(0)
		if end, ok := ctx.Deadline(); ok {
			wait = max(time.Until(end)-personalListSpare, time.Millisecond)
		}
		shelves, unfinished := i.loadPersonalShelvesWithin(ctx, v, dev, wait)
		if shelves != nil {
			return shelves, true
		}
		if len(unfinished) > len(ready) {
			ready = unfinished
		}
		until, awaited := i.lateShelvesUntil(ctx, v, dev)
		if !awaited || !i.awaitUnfinishedShelves(ctx, v, dev, until) {
			return cloneLoaded(ready), false
		}
	}
}

// lateShelvesUntil is how long this viewer is made to wait for rows that the last load
// lacked. awaited is false when nothing is on its way.
func (i *instance) lateShelvesUntil(ctx context.Context, v *frontend.Viewer, dev frontend.Device) (until time.Time, awaited bool) {
	cfg := i.personalConfig()
	key, gen := personalCacheKey(string(i.protocol), v, dev, cfg), i.personalHomeGeneration(ctx, v.ID)
	i.personal.mu.Lock()
	defer i.personal.mu.Unlock()
	if !i.personalLoadPendingLocked(key, gen) || !i.personal.loaded[key].awaited {
		return time.Time{}, false
	}
	now, viewer := time.Now(), personalSavedKey(string(i.protocol), v.ID, cfg)
	since, waited := i.personal.listWaits[viewer]
	if !waited || now.Sub(since) > personalListWaitKept {
		for other, at := range i.personal.listWaits {
			if now.Sub(at) > personalListWaitKept {
				delete(i.personal.listWaits, other)
			}
		}
		if i.personal.listWaits == nil {
			i.personal.listWaits = map[string]time.Time{}
		}
		since = now
		i.personal.listWaits[viewer] = since
	}
	return since.Add(personalListWait), true
}

// awaitUnfinishedShelves waits until something that the last build lacked is ready. It
// reports false when that takes too long.
func (i *instance) awaitUnfinishedShelves(ctx context.Context, v *frontend.Viewer, dev frontend.Device, until time.Time) (ready bool) {
	key := personalCacheKey(string(i.protocol), v, dev, i.personalConfig())
	late := func(wait func() error) (err error) {
		frontend.DuringLateRows(ctx, func() { err = frontend.DuringPublicationWait(ctx, wait) })
		return err
	}
	_ = late(func() error {
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for time.Now().Before(until) {
			gen := i.personalHomeGeneration(ctx, v.ID)
			i.personal.mu.Lock()
			ready = !i.personalLoadPendingLocked(key, gen)
			i.personal.mu.Unlock()
			if ready {
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-tick.C:
			}
		}
		return nil
	})
	return ready
}

// previousPersonalShelves is the viewer's last shelf list, current or from
// an earlier build in this process or on disk. When it is not current it
// starts a build and reports the answer partial, so a cached page that used
// it is built again once that build is published.
func (i *instance) previousPersonalShelves(ctx context.Context, v *frontend.Viewer, dev frontend.Device) ([]personalShelf, bool) {
	cfg := i.personalConfig()
	if v == nil || i.host.Experience == nil || dev.ID == "" {
		return nil, false
	}
	key := personalCacheKey(string(i.protocol), v, dev, cfg)
	gen := i.personalHomeGeneration(ctx, v.ID)
	savedKey := personalSavedKey(string(i.protocol), v.ID, cfg)
	i.personal.mu.Lock()
	slot, ok := i.personal.items[key]
	if ok && slot.gen == gen && time.Since(slot.at) < personalIdentityTTL {
		i.personal.mu.Unlock()
		return cloneShelves(slot.shelves), true
	}
	saved := i.personal.saved[savedKey]
	i.personal.mu.Unlock()
	if !ok && len(saved) == 0 {
		if saved = i.readPersonalIdentities(ctx, v.ID, cfg); len(saved) == 0 {
			return nil, false
		}
	}
	i.personal.mu.Lock()
	if !i.personalLoadPendingLocked(key, gen) {
		i.fillPersonalShelvesLocked(key, gen, cfg, v, dev)
	}
	if i.personal.inflight[key] != nil {
		if i.personal.abandoned == nil {
			i.personal.abandoned = map[string]bool{}
		}
		i.personal.abandoned[key] = true
	}
	i.personal.mu.Unlock()
	frontend.ReportHomeWorkPending(ctx)
	if ok {
		saved = slot.shelves
	}
	return i.withoutEmptied(ctx, v, cloneShelves(saved)), true
}

// loadedPersonalShelvesWithin shares one detached build between Home and
// shelf reads, and returns nil when it has no current one. It waits up to wait
// for an unfinished build, or until it finishes when wait is zero.
func (i *instance) loadedPersonalShelvesWithin(ctx context.Context, v *frontend.Viewer, dev frontend.Device, wait time.Duration) []personalShelf {
	shelves, _ := i.loadPersonalShelvesWithin(ctx, v, dev, wait)
	return shelves
}

// loadPersonalShelvesWithin returns also what an unfinished build has: the one that this
// call waited for, or the last one while nothing it lacked is ready.
func (i *instance) loadPersonalShelvesWithin(ctx context.Context, v *frontend.Viewer, dev frontend.Device, wait time.Duration) (shelves, unfinished []personalShelf) {
	cfg := i.personalConfig()
	if v == nil || i.host.Experience == nil || dev.ID == "" {
		return nil, nil
	}
	key := personalCacheKey(string(i.protocol), v, dev, cfg)
	gen := i.personalHomeGeneration(ctx, v.ID)
	i.personal.mu.Lock()
	if i.personalLoadPendingLocked(key, gen) {
		unfinished = i.personal.loaded[key].unfinished
		i.personal.mu.Unlock()
		frontend.ReportHomeWorkPending(ctx)
		return nil, unfinished
	}
	slot, ok := i.personal.loaded[key]
	ok = ok && !slot.pending
	if ok && slot.gen == gen && time.Since(slot.at) < personalIdentityTTL {
		i.personal.mu.Unlock()
		return cloneLoaded(slot.shelves), nil
	}
	load := i.fillPersonalShelvesLocked(key, gen, cfg, v, dev)
	done := load.done
	i.personal.mu.Unlock()
	if ok && slot.gen == gen {
		return cloneLoaded(slot.shelves), nil
	}
	waitCtx, cancel := ctx, context.CancelFunc(func() {})
	if wait > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, wait)
	}
	defer cancel()
	// A person's apps ask for all folders at once. Each that waits gives its place among the
	// readers back, or they would keep out everybody else and the build they wait for.
	_ = frontend.DuringPublicationWait(ctx, func() error {
		frontend.WaitForHomeBuild(ctx, &load.turn, func() {
			select {
			case <-done:
			case <-waitCtx.Done():
			}
		})
		return nil
	})
	select {
	case <-done:
		i.personal.mu.Lock()
		slot = i.personal.loaded[key]
		i.personal.mu.Unlock()
		// It was held against the viewer's limits when it ended.
		if slot.load == done && !slot.pending {
			return cloneLoaded(slot.shelves), nil
		}
		if slot.load == done {
			unfinished = slot.unfinished
		}
	default:
		i.personal.mu.Lock()
		if i.personal.inflight[key] == load {
			if i.personal.abandoned == nil {
				i.personal.abandoned = map[string]bool{}
			}
			i.personal.abandoned[key] = true
		}
		i.personal.mu.Unlock()
	}
	frontend.ReportHomeWorkPending(ctx)
	return nil, unfinished
}

func (i *instance) rememberLoaded(key string, gen personalHomeStamp, load <-chan struct{}, cfg personalHomeConfig, v *frontend.Viewer, loaded []personalShelf) *personalHomeSave {
	identities := make([]personalShelf, len(loaded))
	for n, shelf := range loaded {
		shelf.titles = nil
		shelf.row.Entries = nil
		shelf.row.Items = nil
		shelf.row.Handle = ""
		identities[n] = shelf
	}
	// The folders and the list of them change together. In between, a folder that the
	// new Home no longer has could still be opened from the old list.
	i.personal.mu.Lock()
	defer i.personal.mu.Unlock()
	i.personal.putLoadedLocked(key, personalIdentitySlot{at: time.Now(), gen: gen, load: load, shelves: cloneLoaded(loaded)})
	return i.cachePersonalIdentitiesLocked(key, gen, cfg, v, identities)
}

func (i *instance) personalFolder(r *http.Request, v *frontend.Viewer, shelf personalShelf) map[string]any {
	name := shelf.row.TitleMessage.Render(rowtext.Locale(device(r).Language), shelf.name)
	item := map[string]any{
		"Id": shelf.wireID, "Name": name, "Type": "CollectionFolder", "CollectionType": i.collectionTypeDTO(shelf.kind),
		"IsFolder": true, "ServerId": i.info.ID, "SortName": name, "DisplayPreferencesId": shelf.wireID,
		"CanDelete": false, "CanDownload": false, "ProviderIds": map[string]string{}, "ChildCount": shelf.count,
	}
	if i.protocol == "emby" {
		i.embyViewDTO(item)
	}
	if i.protocol == "jellyfin" {
		i.jellyfinCollectionFolder(item, shelf.wireID)
		item["ParentId"] = jellyfinRootID()
		item["ChildCount"] = shelf.count
		if shelf.row.Purpose == frontend.RowEvents && showsJellyfinWebPages(device(r).Product) {
			// It opens a folder of films as a film library, under "Recently Added
			// Movies". A channel is a plain list under its own name, with upright
			// cards on Home as well and no button to play all.
			item["Type"] = "Channel"
			delete(item, "CollectionType")
		}
	}
	return item
}

// prependPersonalViews reports as well whether these are all the viewer's shelves.
func (i *instance) prependPersonalViews(r *http.Request, v *frontend.Viewer, items []any) (all []any, whole bool) {
	ctx, dev := r.Context(), device(r)
	key := personalCacheKey(string(i.protocol), v, dev, i.personalConfig())
	gen := i.personalHomeGeneration(ctx, v.ID)
	i.personal.mu.Lock()
	slot, ok := i.personal.items[key]
	i.personal.mu.Unlock()
	// The view list needs folder names and counts, which the identity cache
	// already holds. A first request without fresh identities still loads Home.
	shelves := slot.shelves
	whole = true
	if !ok || slot.gen != gen || time.Since(slot.at) >= personalIdentityTTL {
		shelves, whole = i.layoutPersonalShelves(ctx, v, dev)
	}
	shelves = i.personalViewShelves(r, shelves)
	if len(shelves) == 0 {
		return items, whole
	}
	head := make([]any, 0, len(shelves)+len(items))
	for _, shelf := range shelves {
		head = append(head, i.personalFolder(r, v, shelf))
	}
	return append(head, items...), whole
}

// tellPartialHome marks an answer that lacks rows which are still being read: nobody may
// keep it.
func tellPartialHome(w http.ResponseWriter) {
	w.Header().Set("X-Ether-Home-Partial", "1")
	w.Header().Set("Cache-Control", "no-store")
}

func (i *instance) writePersonalFolder(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, number int64) {
	shelf, ok := i.personalFolderByNumber(r, v, number)
	if !ok {
		http.NotFound(w, r)
		return
	}
	i.replyItems(w, r, i.personalFolder(r, v, shelf))
}

func personalShelfKeys(shelf personalShelf) []frontend.RatingKey {
	keys := make([]frontend.RatingKey, 0, len(shelf.titles))
	for _, title := range shelf.titles {
		keys = append(keys, title.Key)
	}
	return keys
}

// personalSetFilter reports a filter answered by MatchTitleSet.
func personalSetFilter(f frontend.Filter) bool {
	return f.Person != 0 || len(f.Credits) > 0 || len(f.Genres) > 0 || f.Studio != "" || len(f.Studios) > 0 || len(f.Tags) > 0 || len(f.TagNames) > 0 || f.YearFrom != 0 || f.YearTo != 0 || len(f.Years) > 0 || len(f.ContentRatings) > 0
}

// personalRowPage pages the titles the row itself shows.
func (i *instance) personalRowPage(r *http.Request, v *frontend.Viewer, shelf personalShelf, q frontend.ItemQuery) ([]frontend.Title, int, error) {
	titles := append([]frontend.Title(nil), shelf.titles...)
	f := q.Filter
	if personalSetFilter(f) {
		reader, ok := i.host.Experience.(frontend.TitleSetFilterReader)
		if !ok {
			return nil, 0, nil
		}
		// Keep the existing order and paginate after intersecting the indexed
		// matches with the row.
		matched, err := reader.MatchTitleSet(r.Context(), v, personalShelfKeys(shelf), f)
		if err != nil {
			return nil, 0, err
		}
		titles = slices.DeleteFunc(titles, func(title frontend.Title) bool { return !matched[title.Key] })
	}

	if len(q.Types) > 0 || q.Watched != nil || q.Favorite != nil || q.FilterByProviderIDs {
		keys := make([]frontend.RatingKey, 0, len(titles))
		for _, title := range titles {
			keys = append(keys, title.Key)
		}
		states, err := i.host.Experience.UserData(r.Context(), v, keys)
		if err != nil {
			return nil, 0, err
		}
		kept := titles[:0]
		for _, title := range titles {
			if q.FilterByProviderIDs && !titleMatchesProviderIDs(title, q.ProviderIDs) {
				continue
			}
			state := states[title.Key]
			watched := state.ViewCount > 0
			if q.Watched != nil && watched != *q.Watched {
				continue
			}
			if q.Favorite != nil && state.IsFavorite != *q.Favorite {
				continue
			}
			if len(q.Types) > 0 && !titleTypeMatches(title.Type, q.Types) {
				continue
			}
			kept = append(kept, title)
		}
		titles = kept
	}
	total := len(titles)
	offset, limit := q.Offset, q.Limit
	if limit <= 0 {
		limit = total
	}
	return paging.Slice(titles, offset, limit), total, nil
}

func titleTypeMatches(typ frontend.MediaType, types []frontend.MediaType) bool {
	for _, want := range types {
		if typ == want {
			return true
		}
	}
	return false
}

func (i *instance) personalHomeRows(ctx context.Context, v *frontend.Viewer, dev frontend.Device) ([]frontend.Row, error) {
	ctx = frontend.WithPublishedAvailability(i.host.Experience.NoProviderWait(ctx))
	req := frontend.RowRequest{Viewer: v, Device: dev, Placement: frontend.PlacementHome, Limit: personalRowFetch}
	return frontend.ReadRowSnapshot(ctx, i.host.Experience, req)
}

func (i *instance) personalLibraryRows(ctx context.Context, v *frontend.Viewer, dev frontend.Device, viewID string, window *recommendationWindow) (rows []frontend.Row, plugin bool, err error) {
	if reader, ok := i.host.Experience.(frontend.PluginLibraryRowsReader); ok {
		result, err := reader.PluginLibraryRows(ctx, v, dev, viewID, "")
		if !errors.Is(err, frontend.ErrNotFound) {
			return result.Rows, true, err
		}
	}
	req := frontend.RowRequest{Viewer: v, Device: dev, Placement: frontend.PlacementLibrary, ViewID: viewID, Limit: personalRowFetch}
	if window != nil {
		projection := *window
		ctx = frontend.WithRowSnapshotProjection(ctx, fmt.Sprintf("%s/%d/%d", projection.media, projection.categories, projection.items), func(rows []frontend.Row) []frontend.Row {
			return projection.project(v, viewID, rows)
		})
	}
	rows, err = frontend.ReadRowSnapshot(ctx, i.host.Experience, req)
	return rows, false, err
}

// parseLibraryParentView extracts a library ViewID from a ParentId query
// parameter when present. scoped is false when ParentId is absent or names the
// root folder; valid is false when duplicate ParentId parameters are supplied.
func parseLibraryParentView(r *http.Request) (viewID string, scoped bool, valid bool) {
	values := libraryParents(r)
	if len(values) == 0 {
		return "", false, true
	}
	if len(values) > 1 {
		return "", true, false
	}
	raw := strings.TrimSpace(values[0])
	if raw == "" || strings.EqualFold(raw, jellyfinRootID()) {
		return "", false, true
	}
	n, err := ids.ParseGUID(ids.View, raw)
	if err != nil || n <= 0 || ids.PersonalView(n) || n == collectionsViewNumber || n == liveTVViewNumber || n == catchUpViewNumber {
		return "", true, true
	}
	return ids.Decimal(n), true, true
}

func (i *instance) notePersonalDelivery(r *http.Request, v *frontend.Viewer, shelf personalShelf, titles []frontend.Title) {
	if deliver, ok := r.Context().Value(mediaHomeDeliveryKey{}).(*func(*http.Request)); ok {
		titles := slices.Clone(titles)
		*deliver = func(served *http.Request) {
			i.notePersonalDelivery(served, v, shelf, titles)
		}
		return
	}
	if len(titles) == 0 {
		return
	}
	if shelf.placement == "" || shelf.placement == frontend.PlacementHome {
		if recorder, ok := i.host.Experience.(frontend.DeliveredRowRecorder); ok {
			row := shelf.row
			imp := frontend.NeutralImpression{
				RowID: row.ID, Kind: row.Kind, Title: row.Title, Rank: row.Rank,
				Purpose: row.Purpose, Placement: string(frontend.PlacementHome), Situation: row.Situation,
				Items: make([]frontend.RatingKey, 0, len(titles)),
			}
			for _, title := range titles {
				imp.Items = append(imp.Items, title.Key)
			}
			recorder.RecordDeliveredRows(v, []frontend.NeutralImpression{imp})
			return
		}
	}
	dev := device(r)
	if shelf.row.Handle == "" {
		i.queuePersonalCredits(r, v, dev, []personalDelivery{{shelf, titles}}, false)
		return
	}
	i.queuePersonalImpressions(r.Context(), v, dev, []string{shelf.row.Handle})
	for _, title := range titles {
		i.credits.remember(v.ID, dev.ID, ids.RatingKeyGUID(title.Key), shelf.row.Handle)
	}
}

// MediaBrowser clients do not report delivery themselves. Claim impressions
// off the browse request so the shared receipt write never blocks the read.
func (i *instance) queuePersonalImpressions(request context.Context, v *frontend.Viewer, dev frontend.Device, handles []string) {
	if v == nil || len(handles) == 0 {
		return
	}
	if _, ok := i.host.Experience.(frontend.RowInteractionReporter); !ok {
		return
	}
	viewer := *v
	done := perftrace.BeginBackgroundWork(request)
	if !i.startBackground(func(ctx context.Context) {
		defer done()
		ctx, cancel := context.WithTimeout(frontend.CarryQueryStats(ctx, request), 15*time.Second)
		defer cancel()
		for _, handle := range handles {
			if ctx.Err() != nil {
				return
			}
			i.reportPersonalImpression(ctx, &viewer, dev, handle)
		}
	}) {
		done()
	}
}

func (i *instance) reportPersonalImpression(ctx context.Context, v *frontend.Viewer, dev frontend.Device, handle string) {
	reporter, ok := i.host.Experience.(frontend.RowInteractionReporter)
	if !ok || handle == "" {
		return
	}
	err := reporter.ReportRowInteraction(ctx, frontend.RowInteraction{Viewer: v, Device: dev, Protocol: i.protocol, Handle: handle, Kind: frontend.RowImpression})
	if err != nil && i.host.Log != nil {
		i.host.Log.Warn("row impression failed", "error", err)
	}
}

func (i *instance) queuePersonalCredits(r *http.Request, v *frontend.Viewer, dev frontend.Device, deliveries []personalDelivery, recommendations bool) {
	if v == nil || dev.ID == "" || len(deliveries) == 0 || i.host.Experience == nil {
		return
	}
	credits := make([]personalCredit, 0, len(deliveries))
	for _, delivery := range deliveries {
		shelf, titles := delivery.shelf, delivery.titles
		row := shelf.row
		if row.ID == "" || len(titles) == 0 {
			continue
		}
		placement := shelf.placement
		if placement == "" {
			placement = frontend.PlacementHome
		}
		// Keep only the title entries actually sent in this response.
		row.Entries = make([]frontend.RowEntry, 0, min(len(titles), personalRowFetch))
		for n := range titles[:min(len(titles), personalRowFetch)] {
			title := titles[n]
			row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title})
		}
		credits = append(credits, personalCredit{request: r, viewer: *v, device: dev, placement: placement, viewID: shelf.viewID, rowID: row.ID, row: row, recommendations: recommendations})
	}
	if len(credits) == 0 {
		return
	}
	i.personal.mu.Lock()
	defer i.personal.mu.Unlock()
	if i.life.Err() != nil {
		return
	}
	added := false
	for _, credit := range credits {
		credit.done = perftrace.BeginBackgroundWork(r.Context())
		if i.enqueuePersonalCreditLocked(credit) {
			added = true
		}
	}
	// A Recommendations response can deliver several shelves at once. Arm the
	// existing burst timer once for the response.
	if added {
		if i.personal.issueTimer != nil {
			i.personal.issueTimer.Stop()
		}
		i.personal.issueTimer = time.AfterFunc(personalHandleDelay, func() {
			i.startBackground(func(context.Context) { i.flushPersonalCredits() })
		})
	}
}

func (i *instance) enqueuePersonalCreditLocked(credit personalCredit) bool {
	// Repeated Latest requests for the same shelf share one pending receipt.
	for n, pending := range i.personal.pending {
		if pending.viewer.ID == credit.viewer.ID && pending.device.ID == credit.device.ID && pending.placement == credit.placement && pending.viewID == credit.viewID && pending.rowID == credit.rowID {
			i.personal.pending[n] = credit
			pending.done()
			return false
		}
	}
	if len(i.personal.pending) >= 128 {
		i.personal.pending[0].done()
		i.personal.pending[0] = personalCredit{}
		i.personal.pending = i.personal.pending[1:]
	}
	if len(i.personal.pending) == 0 {
		i.personal.creditsReady = make(chan struct{})
	}
	i.personal.pending = append(i.personal.pending, credit)
	return true
}

func (i *instance) flushPersonalCredits() {
	i.personal.mu.Lock()
	pending := i.takePersonalCreditsLocked()
	i.personal.mu.Unlock()
	defer func() {
		for _, credit := range pending {
			credit.done()
		}
	}()
	if len(pending) == 0 || i.life.Err() != nil {
		return
	}
	type creditGroup struct {
		request *http.Request
		scope   string
	}
	groups := map[creditGroup][]personalCredit{}
	for _, credit := range pending {
		scope := personalCacheKey(string(i.protocol), &credit.viewer, credit.device, i.personalConfig()) + "\n" + string(credit.placement) + "\n" + credit.viewID
		key := creditGroup{credit.request, scope}
		groups[key] = append(groups[key], credit)
	}
	for group, credits := range groups {
		viewer := credits[0].viewer
		placement := credits[0].placement
		if placement == "" {
			placement = frontend.PlacementHome
		}
		// Reauthorize against current policy on the instance lifetime, carrying
		// only the SQL accounting of the request that sent these rows.
		base := frontend.CarryQueryStats(i.life, group.request.Context())
		ctx, cancel := context.WithTimeout(base, 15*time.Second)
		req := frontend.RowRequest{Viewer: &viewer, Device: credits[0].device, Placement: placement, ViewID: credits[0].viewID, Limit: personalRowFetch}
		var rows []frontend.Row
		var err error
		var serverDelivery bool
		if issuer, ok := i.host.Experience.(frontend.RowReceiptIssuer); ok {
			// Coalesce the burst by row before issuing a small batch. No Home
			// rebuild, no receipts for undelivered entries.
			seen := map[string]bool{}
			for _, credit := range credits {
				if !seen[credit.rowID] && len(rows) < personalRowFetch {
					seen[credit.rowID] = true
					rows = append(rows, credit.row)
				}
			}
			if deliveryIssuer, ok := i.host.Experience.(frontend.DeliveredRowReceiptIssuer); ok && credits[0].recommendations {
				var delivered []frontend.Row
				delivered, err = deliveryIssuer.IssueDeliveredRowReceipts(ctx, req, rows)
				if len(delivered) > 0 || !errors.Is(err, frontend.ErrNotAvailable) {
					rows, serverDelivery = delivered, true
				}
			}
			if !serverDelivery {
				rows, err = issuer.IssueRowReceipts(ctx, req, rows)
			}
		} else {
			rows, err = i.host.Experience.Rows(ctx, req)
		}
		cancel()
		if err != nil {
			if i.host.Log != nil {
				i.host.Log.Warn("personal home receipts", "err", err)
			}
			if !serverDelivery || len(rows) == 0 {
				continue
			}
		}
		for _, row := range rows {
			if row.Handle == "" {
				continue
			}
			if !serverDelivery {
				i.reportPersonalImpression(base, &viewer, credits[0].device, row.Handle)
			}
			for _, entry := range row.Entries {
				if entry.Kind == frontend.RowEntryTitle && entry.Title != nil {
					i.credits.remember(viewer.ID, credits[0].device.ID, ids.RatingKeyGUID(entry.Title.Key), row.Handle)
				}
			}
		}
	}
}

func (i *instance) takePersonalCreditsLocked() []personalCredit {
	pending := i.personal.pending
	i.personal.pending = nil
	if i.personal.creditsReady != nil {
		close(i.personal.creditsReady)
		i.personal.creditsReady = nil
	}
	return pending
}

func (i *instance) writePersonalItems(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, number int64, q frontend.ItemQuery) {
	shelf, ok := i.personalByNumber(r, v, number)
	if !ok {
		// A personalised view id read from an earlier /UserViews can rotate out
		// before a client opens it (Swiftfin, Findroid and Streamyfin browse a
		// view folder with SortBy=SortName). Real Jellyfin answers an unknown
		// parent with an empty page, never 404, and the Latest/Resume paths
		// below already do this; do the same here so the folder still opens.
		w.Header().Set("Cache-Control", "no-store")
		offset := queryInt(r, "StartIndex", 0)
		i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
		return
	}
	if err := i.resolveItemFacetFilters(r, &q, true, func(kind, id string) (frontend.FacetValue, error) {
		return i.resolvePersonalFacet(r, v, shelf, kind, id)
	}); err != nil {
		i.replyItems(w, r, i.queryResult([]any{}, 0, q.Offset))
		return
	}
	if personalCollectionCount(shelf.row) > 0 {
		i.writePersonalCollections(w, r, v, shelf, q, false)
		return
	}
	if personalPlaylistCount(shelf.row) > 0 {
		i.writePersonalPlaylists(w, r, shelf, q, false)
		return
	}
	page, total, err := i.personalTitlePage(r, v, shelf, q)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	if !beginItemPage(w, r) {
		return
	}
	i.notePersonalDelivery(r, v, shelf, page)
	r = i.withLibraryCardArtwork(withRowCardArtwork(r, shelf.row), v, shelf.viewID)
	r = withRowCounts(r, shelf.row)
	i.page(w, withRankedRow(r, shelf.row.RankedTop10, page, q.Offset), v, frontend.Page{Items: page, Total: total}, q.Offset)
}

func (i *instance) writePersonalActivity(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, number int64, latest bool, offset, limit int) {
	most := 0
	if latest {
		most = offset + limit // it says nothing of a total, and asks for no kind of title
	}
	if !frontend.FullHomeBuild(r.Context()) { // a Home is kept, and has them
		r = r.WithContext(frontend.WithCardCounts(r.Context(), rowCountsPatience))
	}
	shelf, ok := i.personalByNumberUpTo(r, v, number, most)
	if !ok {
		// Personal shelves follow this viewer's rows, so a view id from an
		// earlier /UserViews can be gone by the time a client asks for its
		// latest items. Home screens (Swiftfin) block on a failed shelf; an
		// empty one lets them render.
		if latest {
			i.replyItems(w, r, []any{})
		} else {
			i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
		}
		return
	}
	if !latest && shelf.row.Purpose == frontend.RowEvents {
		// Nothing can be under way in events that have not started.
		i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
		return
	}
	q := frontend.ItemQuery{Offset: offset, Limit: limit}
	if !latest {
		for _, value := range route.Query(r.URL.Query(), "MediaTypes") {
			for _, typ := range strings.Split(value, ",") {
				if !strings.EqualFold(strings.TrimSpace(typ), "Video") {
					http.Error(w, "Unsupported media type", http.StatusBadRequest)
					return
				}
				q.Types = []frontend.MediaType{"movie", "episode"}
			}
		}
	}
	if personalCollectionCount(shelf.row) > 0 {
		if latest {
			i.writePersonalCollections(w, r, v, shelf, q, true)
		} else {
			i.replyItems(w, r, i.queryResult([]any{}, 0, offset))
		}
		return
	}
	if latest && personalPlaylistCount(shelf.row) > 0 {
		i.writePersonalPlaylists(w, r, shelf, q, true)
		return
	}
	page, total, err := i.personalRowPage(r, v, shelf, q)
	if err == nil && latest && len(shelf.titles) == 0 && shelf.only != "" {
		// The row shows titles of the other kind only.
		page, total, err = i.personalTitlePage(r, v, shelf, q)
	}
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	i.notePersonalDelivery(r, v, shelf, page)
	r = i.withLibraryCardArtwork(withRowCardArtwork(r, shelf.row), v, shelf.viewID)
	r = withRowCounts(r, shelf.row)
	i.writeListedTitles(w, withRankedRow(r, shelf.row.RankedTop10, page, offset), v, page, nil, total, true, offset, latest)
}

func personalViewOrder(shelves []personalShelf, libraries []string) []string {
	order := make([]string, 0, len(shelves)+len(libraries))
	for _, shelf := range shelves {
		order = append(order, shelf.wireID)
	}
	return append(order, libraries...)
}

func libraryViewIDs(views []frontend.View) []string {
	out := make([]string, 0, len(views))
	for _, view := range views {
		n, err := ids.ParseDecimal(view.ID)
		if err != nil || ids.PersonalView(n) {
			continue
		}
		if wire, err := ids.GUID(ids.View, n); err == nil {
			out = append(out, wire)
		}
	}
	return out
}

const subsetLatestCompareLimit = 12

func latestTitleIdentity(t frontend.Title) frontend.RatingKey {
	if (t.Type == frontend.TypeEpisode || t.Type == frontend.TypeSeason) && t.ShowKey != 0 {
		return t.ShowKey
	}
	return t.Key
}

// redundantSubsetViews reports which rule/catalogue subset views repeat their
// parent library's Latest Home row without differing meaningfully.
func (i *instance) redundantSubsetViews(r *http.Request, v *frontend.Viewer, views []frontend.View, hidePlayed bool) map[string]bool {
	if v == nil || i.host.Experience == nil || len(views) < 2 {
		return nil
	}
	parents := frontend.SubsetParents(views)
	if len(parents) == 0 {
		return nil
	}
	activity, ok := i.host.Experience.(frontend.LibraryActivity)
	if !ok {
		return nil
	}
	ctx := frontend.WithLatestPlayed(r.Context(), !hidePlayed)
	dev := device(r)
	loadLatest := func(viewID string) ([]frontend.LatestItem, error) {
		if grouped, ok := i.host.Experience.(frontend.LibraryActivityGrouping); ok {
			return grouped.LatestAddedGrouped(ctx, v, dev, viewID, subsetLatestCompareLimit, true)
		}
		return activity.LatestAdded(ctx, v, dev, viewID, subsetLatestCompareLimit)
	}
	parentCache := map[string]map[frontend.RatingKey]bool{}
	var redundant map[string]bool
	for _, view := range views {
		parentID, isSubset := parents[view.ID]
		if !isSubset {
			continue
		}
		parentKeys, cached := parentCache[parentID]
		if !cached {
			pItems, err := loadLatest(parentID)
			if err != nil {
				parentCache[parentID] = nil
				continue
			}
			parentKeys = make(map[frontend.RatingKey]bool, len(pItems))
			for _, it := range pItems {
				if k := latestTitleIdentity(it.Title); k != 0 {
					parentKeys[k] = true
				}
			}
			parentCache[parentID] = parentKeys
		}
		if parentKeys == nil {
			continue
		}
		cItems, err := loadLatest(view.ID)
		if err != nil {
			continue
		}
		cKeys := make([]frontend.RatingKey, 0, len(cItems))
		for _, it := range cItems {
			if k := latestTitleIdentity(it.Title); k != 0 {
				cKeys = append(cKeys, k)
			}
		}
		if !frontend.SubsetRowDistinct(cKeys, parentKeys, nil) {
			if redundant == nil {
				redundant = map[string]bool{}
			}
			redundant[view.ID] = true
		}
	}
	return redundant
}

func (i *instance) redundantSubsetLatestExcludes(r *http.Request, v *frontend.Viewer, views []frontend.View, hidePlayed bool) []string {
	if v == nil || i.host.Experience == nil {
		return nil
	}
	redundant := i.redundantSubsetViews(r, v, views, hidePlayed)
	if len(redundant) == 0 {
		return nil
	}
	out := make([]string, 0, len(redundant))
	for _, view := range views {
		if !redundant[view.ID] {
			continue
		}
		n, err := ids.ParseDecimal(view.ID)
		if err != nil || ids.PersonalView(n) {
			continue
		}
		if wire, err := ids.GUID(ids.View, n); err == nil {
			out = append(out, wire)
		}
	}
	return out
}

const (
	userConfigClient = "mediabrowser"
	userConfigKey    = "user-configuration"
)

type userConfigPageKey struct{}

func (i *instance) storedUserConfig(r *http.Request, v *frontend.Viewer) (map[string]any, bool) {
	if i.host.Preferences == nil || v == nil {
		return nil, false
	}
	var body json.RawMessage
	if configs, ok := r.Context().Value(userConfigPageKey{}).(map[int64]json.RawMessage); ok {
		body = configs[v.ID]
	} else {
		var err error
		body, err = i.host.Preferences.Get(r.Context(), v, userConfigClient, userConfigKey)
		if err != nil {
			return nil, false
		}
	}
	if len(body) == 0 {
		return nil, false
	}
	var object map[string]any
	if json.Unmarshal(body, &object) != nil || object == nil {
		return nil, false
	}
	return object, true
}

// effectiveViewOrder preserves an explicit order (including an empty one),
// while absent order uses the current personal shelves and library defaults.
func (i *instance) effectiveViewOrder(shelves []personalShelf, libraries []string, saved []any, designer bool) []string {
	if designer || saved == nil {
		if !designer && (len(shelves) == 0 || i.host.Experience == nil) {
			return []string{}
		}
		return personalViewOrder(shelves, libraries)
	}
	order := personalViewOrder(shelves, nil)
	for _, value := range saved {
		id, ok := value.(string)
		if !ok {
			continue
		}
		n, err := ids.ParseGUID(ids.View, id)
		if err == nil && ids.PersonalView(n) {
			continue
		}
		if i.protocol == "jellyfin" && len(uuidStrings([]any{id})) == 0 {
			continue
		}
		order = append(order, id)
	}
	return order
}

func (i *instance) applyOrderedViews(r *http.Request, v *frontend.Viewer, configuration map[string]any) {
	stored, _ := i.storedUserConfig(r, v)
	for _, key := range []string{"LatestItemsExcludes", "MyMediaExcludes", "HidePlayedInLatest"} {
		value, exists := stored[key]
		if !exists {
			continue
		}
		if list, ok := value.([]any); ok && i.protocol == "jellyfin" {
			// jellyfin-sdk-kotlin rejects the entire response on an invalid UUID.
			value = uuidStrings(list)
		}
		configuration[key] = value
	}

	designer := i.hasDesignerHome() && v != nil && i.host.Experience != nil
	var shelves []personalShelf
	if designer {
		shelves = i.personalShelvesWithWait(r, v, personalConfigurationWait)
	} else {
		shelves = i.personalShelves(r, v)
	}
	viewShelves := i.personalViewShelves(r, shelves)
	saved, _ := stored["OrderedViews"].([]any)
	_, hasExcludes := stored["LatestItemsExcludes"]
	var views []frontend.View
	if v != nil && i.host.Experience != nil && (designer || (saved == nil && len(viewShelves) > 0) || !hasExcludes) {
		views, _ = i.host.Experience.Views(r.Context(), v)
	}
	libraries := libraryViewIDs(views)
	configuration["OrderedViews"] = i.effectiveViewOrder(viewShelves, libraries, saved, designer)
	if designer {
		// Latest still needs these IDs for clients that discover Home rows
		// through folders. My Media can omit them independently.
		if len(viewShelves) > 0 {
			excludes := slices.Clone(func() []string {
				if list, ok := configuration["MyMediaExcludes"].([]string); ok {
					return list
				}
				return nil
			}())
			if values, ok := configuration["MyMediaExcludes"].([]any); ok {
				for _, value := range values {
					if id, ok := value.(string); ok {
						excludes = append(excludes, id)
					}
				}
			}
			for _, shelf := range viewShelves {
				if !slices.Contains(excludes, shelf.wireID) {
					excludes = append(excludes, shelf.wireID)
				}
			}
			configuration["MyMediaExcludes"] = excludes
		}
		// Native activity rows have no personal folders, but still belong to Home.
		if len(shelves) > 0 {
			configuration["LatestItemsExcludes"] = libraries
		}
	} else if !hasExcludes {
		hidePlayed, ok := stored["HidePlayedInLatest"].(bool)
		if excludes := i.redundantSubsetLatestExcludes(r, v, views, !ok || hidePlayed); len(excludes) > 0 {
			configuration["LatestItemsExcludes"] = excludes
		}
	}
}

func (i *instance) applyHomeSectionDefaults(r *http.Request, v *frontend.Viewer, id string, object map[string]any) {
	if !strings.EqualFold(id, "usersettings") || v == nil {
		return
	}
	prefs, _ := object["CustomPrefs"].(map[string]any)
	if prefs == nil {
		prefs = map[string]any{}
		object["CustomPrefs"] = prefs
	}
	for key := range prefs {
		if strings.HasPrefix(strings.ToLower(key), "homesection") {
			return
		}
	}
	defaults := []string{"latestmedia", "resume", "nextup"}
	if i.hasDesignerHome() {
		shelves := i.personalShelvesWithWait(r, v, personalConfigurationWait)
		if i.nativeHomeActivity(r) {
			// Jellyfin Web exposes all Latest shelves as one block. Use
			// the first discovery shelf to place that block relative to
			// the native sections, while keeping saved preferences above.
			defaults = nil
			for _, shelf := range shelves {
				section := "latestmedia"
				switch shelf.row.Purpose {
				case frontend.RowContinue:
					section = "resume"
				case frontend.RowNextUp:
					section = "nextup"
				}
				if !slices.Contains(defaults, section) {
					defaults = append(defaults, section)
				}
			}
			for _, section := range []string{"latestmedia", "resume", "nextup"} {
				if !slices.Contains(defaults, section) {
					defaults = append(defaults, section)
				}
			}
		} else if len(shelves) > 0 {
			defaults = []string{"latestmedia"}
		}
	} else if len(i.personalViewShelves(r, i.personalShelves(r, v))) == 0 {
		return
	}
	defaults = append(defaults, "smalllibrarytiles")
	for index := range 10 {
		value := "none"
		if index < len(defaults) {
			value = defaults[index]
		}
		prefs["homesection"+strconv.Itoa(index)] = value
	}
}

type recommendationWindow struct {
	media             frontend.MediaType
	categories, items int
}

type personalDelivery struct {
	shelf  personalShelf
	titles []frontend.Title
}

func (window recommendationWindow) selectCategories(v *frontend.Viewer, viewID string, rows []frontend.Row, plugin bool) []personalDelivery {
	shelves := shelvesFromRows(v, rows, frontend.PlacementLibrary, viewID)
	selected := make([]personalDelivery, 0, min(max(window.categories, 0), len(shelves)))
	for _, shelf := range shelves {
		if len(selected) >= window.categories {
			break
		}
		var titles []frontend.Title
		for _, title := range shelf.titles {
			if plugin || recommendationTypeMatches(window.media, title.Type) {
				titles = append(titles, title)
			}
		}
		if len(titles) == 0 {
			continue
		}
		if window.items >= 0 && len(titles) > window.items {
			titles = titles[:window.items]
		}
		selected = append(selected, personalDelivery{shelf, titles})
	}
	return selected
}

func (window recommendationWindow) project(v *frontend.Viewer, viewID string, rows []frontend.Row) []frontend.Row {
	// A zero-item category still needs one eligible title to establish its
	// identity. The wire projection removes the titles from those categories.
	if window.items == 0 {
		window.items = 1
	}
	selected := window.selectCategories(v, viewID, rows, false)
	out := make([]frontend.Row, 0, len(selected))
	for _, category := range selected {
		row := category.shelf.row
		keep := make(map[frontend.RatingKey]bool, len(category.titles))
		for _, title := range category.titles {
			keep[title.Key] = true
		}
		row.Entries = slices.DeleteFunc(slices.Clone(row.Entries), func(entry frontend.RowEntry) bool {
			return entry.Kind != frontend.RowEntryTitle || entry.Title == nil || !keep[entry.Title.Key]
		})
		row.Items = category.titles
		out = append(out, row)
	}
	return out
}

func (i *instance) recommendations(w http.ResponseWriter, r *http.Request, want frontend.MediaType) {
	r = withJellyfinListFiles(withBrowseMemo(withListMediaEstimate(withSeriesStudioCache(r))))
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	viewID, scoped, valid := parseLibraryParentView(r)
	if !valid {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	// Jellyfin and Emby answer five categories of eight items unless asked
	// otherwise (categoryLimit = 5, itemLimit = 8 on both servers).
	window := recommendationWindow{
		media:      want,
		categories: queryInt(r, "CategoryLimit", 5),
		items:      queryInt(r, "ItemLimit", queryInt(r, "Limit", 8)),
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	if !scoped {
		viewID, err = i.defaultRecommendationView(r.Context(), v, want)
		if err != nil {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	if viewID == "" {
		jsonReply(w, []any{})
		return
	}
	// Recommendation ranking consumes the published gate. Feed reconciliation
	// belongs to the availability worker, even on the first read for a viewer.
	r = r.WithContext(frontend.WithPublishedAvailability(i.host.Experience.NoProviderWait(r.Context())))
	ctx := r.Context()
	if scoped {
		ctx = frontend.WithPluginLibraryOpen(ctx)
	}
	dev := device(r)
	rows, plugin, err := i.personalLibraryRows(ctx, v, dev, viewID, &window)
	if errors.Is(err, frontend.ErrNotFound) {
		jsonReply(w, []any{})
		return
	}
	if !plugin && errors.Is(err, frontend.ErrRowViewStale) {
		i.writePendingMediaHome(w, r, nil, true)
		return
	}
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	selected := window.selectCategories(v, viewID, rows, plugin)
	var allTitles, plain, wide []frontend.Title
	var keys, genreKeys []frontend.RatingKey
	var pendingCredits []personalDelivery
	seen := map[frontend.RatingKey]bool{}
	for _, category := range selected {
		shelf, titles := category.shelf, category.titles
		if shelf.row.Handle == "" && len(titles) > 0 {
			pendingCredits = append(pendingCredits, category)
		}
		isWide := shelf.row.Layout.Present.Layout == frontend.RowStyleWide && !shelf.row.Layout.Present.CleanBackdrop && !shelf.row.RankedTop10 && supportsCardArtwork(r)
		switch {
		case isWide:
			wide = append(wide, titles...)
		case !shelf.row.RankedTop10 || isInfuseRequest(r):
			plain = append(plain, titles...)
		}
		for _, title := range titles {
			if seen[title.Key] {
				continue
			}
			seen[title.Key] = true
			keys = append(keys, title.Key)
			allTitles = append(allTitles, title)
			if len(title.Genres) > 0 {
				genreKeys = append(genreKeys, title.Key)
			}
		}
	}
	if len(selected) == 0 {
		jsonReply(w, []any{})
		return
	}
	r = r.WithContext(i.host.WithReleaseSummaryPage(r.Context(), allTitles, i.host.BrowseClock()))
	states, err := i.host.Experience.UserData(r.Context(), v, keys)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	if facets, ok := i.host.Experience.(interface {
		PrefetchNamedFacetIDs(context.Context, *frontend.Viewer, []frontend.RatingKey, string) error
	}); ok && len(genreKeys) > 0 && (fieldSet(r)["genres"] || !jellyfinListFile(r)) {
		_ = facets.PrefetchNamedFacetIDs(r.Context(), v, genreKeys, "genre")
	}
	r = i.noteLocalUnplayedCounts(r, v, allTitles)
	if i.protocol == "jellyfin" {
		i.prefetchSeriesFacts(r, v, allTitles)
	}
	i.prefetchParentArtwork(r, allTitles)
	ratingFacts := i.pageRatingFacts(r, v, allTitles)
	r = i.primeTitleLibraries(r, v, allTitles)
	plainImages := i.gridImagesFor(r, plain)
	var wideImages map[frontend.RatingKey]map[string]any
	if len(wide) > 0 {
		wideImages = i.gridImagesFor(withRowCardArtwork(r, frontend.Row{
			Layout: frontend.RowLayout{Present: frontend.RowPresentation{Layout: frontend.RowStyleWide}},
		}), wide)
	}
	r = i.withLibraryCardArtwork(r, v, viewID)
	i.queuePersonalCredits(r, v, dev, pendingCredits, true)
	shown := make(map[frontend.RatingKey]frontend.Title, len(allTitles))
	for _, title := range i.viewerTitles(r, v, allTitles) {
		shown[title.Key] = title
	}
	categories := make([]any, 0, len(selected))
	for _, category := range selected {
		shelf, titles := category.shelf, category.titles
		if shelf.row.Handle != "" {
			i.notePersonalDelivery(r, v, shelf, titles)
		}
		items := make([]any, 0, len(titles))
		cardRequest := withRowCardArtwork(r, shelf.row)
		images := plainImages
		if shelf.row.RankedTop10 && !isInfuseRequest(r) {
			images = i.gridImagesFor(withRankedRow(r, true, titles, 0), titles)
		} else if wideCardRow(cardRequest) {
			images = wideImages
		}
		rowRequest := withRowCounts(r, shelf.row)
		for _, title := range titles {
			title = shown[title.Key]
			item := i.itemDTO(r, title, states[title.Key])
			for key, value := range images[title.Key] {
				item[key] = value
			}
			applyCardArtwork(cardRequest, item)
			i.shapeJellyfinItem(r, v, item, title)
			i.applyListedRatings(item, ratingFacts, title.Key)
			applyRowCounts(rowRequest, item, title)
			items = append(items, item)
		}
		kind, baseline := recommendationWire(shelf.row)
		if baseline == strings.TrimSpace(shelf.row.Title) {
			baseline = shelf.row.TitleMessage.Render(rowtext.Locale(device(r).Language), baseline)
		}
		categories = append(categories, map[string]any{
			"BaselineItemName": baseline, "CategoryId": shelf.wireID, "Items": items, "RecommendationType": kind,
		})
	}
	jsonReply(w, categories)
}

// Prefer the built-in Movies or TV view. A viewer who only has a custom
// library of that type still gets its recommendations.
func (i *instance) defaultRecommendationView(ctx context.Context, v *frontend.Viewer, want frontend.MediaType) (string, error) {
	views, err := i.host.Experience.Views(ctx, v)
	if err != nil {
		return "", err
	}
	builtin := frontend.LibraryMovies
	if want == frontend.TypeShow {
		builtin = frontend.LibraryShows
	}
	var first string
	for _, view := range views {
		if view.Type != want {
			continue
		}
		if view.LibraryID == builtin || view.GeneratedCatalogue {
			return view.ID, nil
		}
		if first == "" {
			first = view.ID
		}
	}
	return first, nil
}

func recommendationTypeMatches(want, got frontend.MediaType) bool {
	if want == "movie" {
		return got == "movie"
	}
	return got == "show" || got == "season" || got == "episode"
}

func recommendationWire(row frontend.Row) (string, string) {
	title := strings.TrimSpace(row.Title)
	baseline := func(key string, prefixes ...string) string {
		if row.TitleMessage != nil {
			if value := strings.TrimSpace(row.TitleMessage.Args[key]); value != "" {
				return value
			}
		}
		return recommendationBaseline(title, prefixes...)
	}
	switch row.Kind {
	case "because-you-watched":
		return "SimilarToRecentlyPlayed", baseline("title", "because you watched ", "because you've watched ")
	case "favorites":
		return "SimilarToLikedItem", baseline("title", "because you liked ", "because you like ")
	case "more-from-person":
		if strings.Contains(strings.ToLower(title), "director") {
			return "HasDirectorFromRecentlyPlayed", baseline("name", "more from ")
		}
		return "HasActorFromRecentlyPlayed", baseline("name", "more from ")
	default:
		if strings.Contains(strings.ToLower(title), "director") {
			return "HasDirectorFromRecentlyPlayed", title
		}
		if title == "" {
			title = personalLibraryName(row)
		}
		return "SimilarToLikedItem", title
	}
}

func recommendationBaseline(title string, prefixes ...string) string {
	if seed, ok := personalSeed(title, prefixes...); ok {
		seed = strings.TrimSuffix(seed, " and Similar")
		if seed != "" {
			return seed
		}
	}
	if title == "" {
		return "For You"
	}
	return title
}

type playCredits struct {
	mu    sync.Mutex
	items map[string]string
}

func playCreditKey(viewer int64, device, item string) string {
	return strconv.FormatInt(viewer, 10) + "\n" + device + "\n" + item
}

func (c *playCredits) remember(viewer int64, device, item, handle string) {
	if handle == "" || item == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = map[string]string{}
	}
	if len(c.items) >= playCreditCap {
		c.items = map[string]string{}
	}
	c.items[playCreditKey(viewer, device, item)] = handle
}

func (c *playCredits) receipt(viewer int64, device, item string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.items[playCreditKey(viewer, device, item)]
}

func (c *playCredits) forget(viewer int64, device, item, handle string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := playCreditKey(viewer, device, item)
	if c.items[key] == handle {
		delete(c.items, key)
	}
}

func (i *instance) creditPlay(r *http.Request, v *frontend.Viewer, itemID string) {
	if v == nil || itemID == "" {
		return
	}
	key, err := ids.ParseRatingKeyGUID(itemID)
	if err != nil {
		return
	}
	itemID = ids.RatingKeyGUID(key)
	dev := device(r)
	handle := i.credits.receipt(v.ID, dev.ID, itemID)
	if handle == "" {
		return
	}
	reporter, ok := i.host.Experience.(frontend.RowInteractionReporter)
	if !ok {
		return
	}
	// The receipt service claims actions atomically. Keep the association
	// across retries, and discard it once the authority rejects the receipt.
	err = reporter.ReportRowInteraction(r.Context(), frontend.RowInteraction{Viewer: v, Device: dev, Protocol: i.protocol, Handle: handle, Kind: frontend.RowPlay})
	if errors.Is(err, frontend.ErrInteractionReceipt) {
		i.credits.forget(v.ID, dev.ID, itemID, handle)
		return
	}
	if err != nil && i.host.Log != nil {
		i.host.Log.Warn("row play failed", "error", err)
	}
}

// uuidStrings keeps the entries a Jellyfin client can read as UUIDs: 32 hex
// digits, optionally in the dashed 8-4-4-4-12 form.
func uuidStrings(list []any) []string {
	out := make([]string, 0, len(list))
	for _, item := range list {
		text, _ := item.(string)
		plain := text
		if len(text) == 36 && text[8] == '-' && text[13] == '-' && text[18] == '-' && text[23] == '-' {
			plain = text[:8] + text[9:13] + text[14:18] + text[19:23] + text[24:]
		}
		if len(plain) != 32 {
			continue
		}
		if _, err := hex.DecodeString(plain); err == nil {
			out = append(out, text)
		}
	}
	return out
}
