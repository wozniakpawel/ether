package adapters

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

const (
	defaultKindRefresh       = time.Hour
	defaultLiveSearchTimeout = 2 * time.Second
	maxLiveSearchPerPlugin   = 2
	liveSearchBackgroundWait = 10 * time.Second
	// liveSearchMemoTTL is how long a finished live search answers the same
	// query again without calling the plugin; liveSearchMemoMax bounds the
	// memo.
	liveSearchMemoTTL = 10 * time.Minute
	liveSearchMemoMax = 512
	// liveSearchFailTTL keeps a failed or timed-out live search from being
	// retried by every search (and keeping each one pending) for a while.
	liveSearchFailTTL = 2 * time.Minute
	// liveSearchPendingWindow is how long a search that does not wait still
	// reports a running live search as pending: a plugin slower than this
	// answers a later search instead of holding the client's retries.
	liveSearchPendingWindow = 4 * time.Second
)

// KindCatalogDeps configures a KindCatalog adapter.
type KindCatalogDeps struct {
	Background        *lifecycle.Group
	ScheduleNow       func() time.Time
	CachedAudioProbe  func(core.RatingKey) (core.MediaInfo, bool)
	CachedAudioProbes func(context.Context, []core.RatingKey) map[core.RatingKey]core.MediaInfo
	TitleInLibrary    func(context.Context, core.Library, core.RatingKey) (bool, error)
	TitlesInLibrary   func(context.Context, core.Library, []core.RatingKey) (map[core.RatingKey]bool, error)
	OnKindPublished   func(context.Context, *KindCatalog, core.Library)

	Manager           *plugins.Manager
	Libraries         *libraries.Service
	Items             *pluginitems.Service
	Blobs             *blobcache.Cache
	BlobDir           string
	Logger            *slog.Logger
	LiveSearchTimeout time.Duration
}

type liveSearchKey struct {
	pluginID, kindKey, query, level string
	generation                      uint64
	viewerID                        int64
	limit                           int
}

type liveSearchCall struct {
	done    chan struct{}
	running chan struct{}
	refs    []core.ItemRef
	ok      bool // the plugin answered (possibly with no items)
	started time.Time
	// ctx bounds the detached call; cancel drops it. wants counts the
	// searches that may still be superseded (core.SearchSuperseded) and
	// want the answer; pinned marks one that cannot be, so it is never
	// dropped. dropped: every search that wanted it was superseded. All
	// three are guarded by KindCatalog.liveMu.
	ctx     context.Context
	cancel  context.CancelFunc
	wants   int
	pinned  bool
	dropped bool
}

type liveSearchMemo struct {
	refs []core.ItemRef
	at   time.Time
	ttl  time.Duration
}

// KindCatalog bridges plugin media-kind declarations and lifecycle events to
// the libraries, pluginitems and blobcache stores, and implements
// experience.PluginLibraries so client surfaces read exclusively from the
// local store on browse, detail, children and facet paths.
type KindCatalog struct {
	background        *lifecycle.Group
	scheduleNow       func() time.Time
	cachedAudioProbe  func(core.RatingKey) (core.MediaInfo, bool)
	cachedAudioProbes func(context.Context, []core.RatingKey) map[core.RatingKey]core.MediaInfo
	hostKindsMu       sync.RWMutex
	hostKinds         map[string]*HostKind
	titleInLibrary    func(context.Context, core.Library, core.RatingKey) (bool, error)
	titlesInLibrary   func(context.Context, core.Library, []core.RatingKey) (map[core.RatingKey]bool, error)
	onKindPublished   func(context.Context, *KindCatalog, core.Library)

	syncCtx           context.Context
	mgr               *plugins.Manager
	libs              *libraries.Service
	items             *pluginitems.Service
	blobs             *blobcache.Cache
	blobDir           string
	log               *slog.Logger
	liveSearchTimeout time.Duration
	lyricsMemos       lyricsMemos
	relatedMemos      relatedMemos

	quotaMu sync.RWMutex
	quotas  map[string]blobcache.Quota

	liveMu    sync.Mutex
	liveCalls map[liveSearchKey]*liveSearchCall
	liveSems  map[string]chan struct{}
	liveMemo  map[liveSearchKey]liveSearchMemo
}

var (
	_ experience.PluginLibraries             = (*KindCatalog)(nil)
	_ experience.PluginPeopleLibraries       = (*KindCatalog)(nil)
	_ experience.PluginPresentationLibraries = (*KindCatalog)(nil)
	_ experience.PluginLevelFacetLibraries   = (*KindCatalog)(nil)
	_ experience.PluginBatchBrowseLibraries  = (*KindCatalog)(nil)
)

// AttachKindCatalog constructs a KindCatalog and registers its OnSync and
// OnRemove lifecycle hooks on deps.Manager. Call before Manager.Start so
// already-installed kind plugins are reconciled on startup.
func AttachKindCatalog(syncCtx context.Context, deps KindCatalogDeps) *KindCatalog {
	if syncCtx == nil {
		syncCtx = context.Background()
	}
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	timeout := deps.LiveSearchTimeout
	if timeout <= 0 {
		timeout = defaultLiveSearchTimeout
	}
	c := &KindCatalog{
		background:        deps.Background,
		scheduleNow:       deps.ScheduleNow,
		cachedAudioProbe:  deps.CachedAudioProbe,
		cachedAudioProbes: deps.CachedAudioProbes,
		syncCtx:           syncCtx,
		titleInLibrary:    deps.TitleInLibrary,
		titlesInLibrary:   deps.TitlesInLibrary,
		onKindPublished:   deps.OnKindPublished,
		mgr:               deps.Manager,
		libs:              deps.Libraries,
		items:             deps.Items,
		blobs:             deps.Blobs,
		blobDir:           deps.BlobDir,
		log:               log.With("component", "kindcatalog"),
		liveSearchTimeout: timeout,
		quotas:            make(map[string]blobcache.Quota),
		liveCalls:         make(map[liveSearchKey]*liveSearchCall),
		liveSems:          make(map[string]chan struct{}),
		liveMemo:          make(map[liveSearchKey]liveSearchMemo),
	}
	if deps.Manager != nil {
		deps.Manager.OnSync(c.syncPlugin)
		deps.Manager.OnUninstall(c.removePlugin)
		deps.Manager.OnRemove(func(_ context.Context, pluginID string) {
			c.items.StopPluginSync(pluginID)
		})
	}
	return c
}

// QuotaFor returns the declared blobcache quota for (pluginID, libraryKey),
// used by blobcache.Cache.HostBackends and KindResolver.
func (c *KindCatalog) QuotaFor(pluginID, libraryKey string) blobcache.Quota {
	if c == nil {
		return blobcache.Quota{}
	}
	c.quotaMu.RLock()
	q, ok := c.quotas[pluginID+"\x00"+libraryKey]
	c.quotaMu.RUnlock()
	if ok {
		return q
	}
	return blobcache.Quota{}
}

// OwnsCacheLibrary checks the exact owner registered by library reconciliation.
func (c *KindCatalog) OwnsCacheLibrary(pluginID, libraryKey string) bool {
	c.quotaMu.RLock()
	defer c.quotaMu.RUnlock()
	_, ok := c.quotas[pluginID+"\x00"+libraryKey]
	return ok
}

func (c *KindCatalog) setQuota(pluginID, libraryKey string, decl plugins.KindCacheDecl) blobcache.Quota {
	q := blobcache.Quota{
		MaxBytes: decl.MaxBytes,
		TTL:      parseKindDuration(decl.TTL, 0),
	}
	c.quotaMu.Lock()
	c.quotas[pluginID+"\x00"+libraryKey] = q
	c.quotaMu.Unlock()
	return q
}

func (c *KindCatalog) deleteQuota(pluginID, libraryKey string) {
	c.quotaMu.Lock()
	delete(c.quotas, pluginID+"\x00"+libraryKey)
	c.quotaMu.Unlock()
}

// RefreshPlugin reconciles an explicitly restored library with current setup
// and enabled state, including restarting its background synchronization.
func (c *KindCatalog) RefreshPlugin(ctx context.Context, r plugins.Record) { c.syncPlugin(ctx, r) }

func (c *KindCatalog) syncPlugin(ctx context.Context, r plugins.Record) {
	if c == nil || c.items == nil || c.libs == nil || r.Removed {
		return
	}
	var declared []plugins.MediaKindMeta
	if e := r.Manifest.EffectiveEther(); e != nil {
		for _, k := range e.Contributes.MediaKinds {
			if k.HasLibrary() {
				declared = append(declared, k)
			}
		}
	}
	existing, err := c.items.ListKinds(ctx, r.ID)
	if err != nil {
		c.log.Warn("list plugin kinds failed", "plugin", r.ID, "err", err)
		return
	}
	// Binding owner rule: plugins without any library-declaring mediaKinds
	// never touch the libraries store or create blobcache namespaces.
	if len(declared) == 0 && len(existing) == 0 {
		return
	}

	active := c.recordAllowsCatalogSync(ctx, r)
	// The owner confirmed a non-additive kind change at install: kinds whose
	// shape changed are rebuilt (their items purged); others are untouched.
	queued := true
	keep := make(map[string]bool, len(declared))
	for _, k := range declared {
		keep[k.Key] = true
		libName := c.resolvePluginTextFallback(ctx, r.ID, k.Library.Name, k.Key)
		presInput := kindPresentationInput(k)
		initial := libraries.ResolveKindPresentations(presInput, core.PresentationOverrides{})
		lib, err := c.libs.UpsertPluginLibrary(ctx, r.ID, k.Key, libraries.PluginLibraryDecl{
			Name:    libName,
			Present: initial.Effective,
		})
		if errors.Is(err, libraries.ErrDeleted) {
			c.items.CancelKindSync(r.ID, k.Key)
			continue
		}
		if err != nil {
			queued = false
			c.log.Warn("upsert plugin library failed", "plugin", r.ID, "kind", k.Key, "err", err)
			continue
		}
		if k.Library.CatalogueField != "" &&
			(len(lib.Sources) == 0 || len(lib.Sources) == 1 && lib.Sources[0] == "plugin:"+r.ID+":"+k.Key) {
			var sources []string
			for _, integration := range r.Manifest.EffectiveEther().Contributes.Integrations {
				if integration.Role == "catalog" && integration.DefaultEnabled && slices.Contains(integration.MediaKinds, k.Key) {
					sources = append(sources, core.PluginCatalogueSourceID(r.ID, k.Key, integration.Key))
				}
			}
			if len(sources) > 0 {
				if err := c.libs.SetSources(ctx, lib.ID, sources); err != nil {
					c.log.Warn("attach plugin catalogue sources failed", "plugin", r.ID, "kind", k.Key, "err", err)
				}
			}
		}
		// Reconcile HOW each app sees the library from the current manifest
		// and kind shape while honoring the owner's sticky on/off switches
		// (lib.PresentOverrides). This heals pre-W170 stale rows on startup
		// and applies updated itemTypes/bases on plugin updates without ever
		// clobbering an owner toggle.
		reconciled := libraries.ResolveKindPresentations(presInput, lib.PresentOverrides)
		if !presentationsEqual(lib.Present, reconciled.Effective) {
			if err := c.libs.SetPresent(ctx, lib.ID, reconciled.Effective); err != nil {
				c.log.Warn("reconcile plugin library presentation failed", "plugin", r.ID, "kind", k.Key, "err", err)
			} else {
				lib.Present = reconciled.Effective
			}
		}
		q := c.setQuota(r.ID, lib.Key, k.Cache)
		if c.blobs != nil {
			c.blobs.BindPluginLibrary(r.ID, lib.Key)
			if c.blobNamespaceExistsOnDisk(lib.Key) {
				c.blobs.Namespace(lib.Key, q).SetQuota(q)
			}
		}
		// Cancel any in-flight pull sync BEFORE UpsertKind so a running
		// sync pass releases kindLock after at most one chunk rather than
		// blocking plugin install/upgrade/disable.
		c.items.CancelKindSync(r.ID, k.Key)
		registered, err := c.items.UpsertKind(ctx, r.ID, lib.ID, k, r.ReplaceLibraries)
		if err != nil {
			queued = false
			c.log.Warn("upsert plugin kind failed", "plugin", r.ID, "kind", k.Key, "err", err)
			if c.mgr != nil {
				c.mgr.RecordFailure(ctx, r.ID, err.Error())
			}
			continue
		}
		if active && c.onKindPublished != nil {
			prior := slices.IndexFunc(existing, func(rec pluginitems.KindRecord) bool { return rec.KindKey == k.Key })
			if prior < 0 || existing[prior].LibraryID != registered.LibraryID || existing[prior].DeclHash != registered.DeclHash {
				c.onKindPublished(ctx, c, lib)
			}
		}
		if active && k.Sync.Mode == plugins.KindSyncPull && (k.Sync.OnOpen == nil || strings.TrimSpace(k.Sync.Refresh) != "") {
			interval := parseKindDuration(k.Sync.Refresh, defaultKindRefresh)
			c.items.StartKindSync(c.syncCtx, r.ID, k.Key, interval)
		}
	}

	if queued && r.ReplaceLibraries && c.mgr != nil {
		if err := c.mgr.CompleteLibraryRebuildApproval(ctx, r); err != nil {
			c.log.Warn("clear library rebuild approval failed", "plugin", r.ID, "err", err)
		}
	}

	// Purge any previously installed kind whose declaration or library block
	// was removed on update (pluginitems -> libraries -> blobcache).
	for _, old := range existing {
		if keep[old.KindKey] {
			continue
		}
		c.items.StopKindSync(r.ID, old.KindKey)
		var oldKey string
		if oldLib, err := c.libs.Retained(ctx, old.LibraryID); err == nil {
			oldKey = oldLib.Key
		}
		if err := c.items.PurgeKind(ctx, r.ID, old.KindKey); err != nil {
			c.log.Warn("purge removed kind failed", "plugin", r.ID, "kind", old.KindKey, "err", err)
		}
		if err := c.libs.Purge(ctx, old.LibraryID); err != nil && !errors.Is(err, core.ErrNotFound) {
			c.log.Warn("delete removed kind library failed", "plugin", r.ID, "kind", old.KindKey, "err", err)
		}
		if oldKey != "" {
			c.deleteQuota(r.ID, oldKey)
			c.purgeBlobNamespace(oldKey)
		}
	}
}

// presentationsEqual compares two declared presentations by their JSON
// shape, the form both the manifest and the library store use.
func presentationsEqual(a, b core.Presentations) bool {
	aj, err1 := json.Marshal(a)
	bj, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(aj) == string(bj)
}

func kindPresentationInput(k plugins.MediaKindMeta) libraries.KindPresentationInput {
	levels := make([]libraries.KindPresentationLevel, len(k.Levels))
	for i, lv := range k.Levels {
		levels[i] = libraries.KindPresentationLevel{
			Key:       lv.Key,
			Parent:    lv.Parent,
			Media:     lv.Media,
			Role:      lv.Role,
			Playable:  lv.Playable,
			Container: lv.Container,
			Members:   lv.Members,
		}
	}
	return libraries.KindPresentationInput{
		Media:        k.Media,
		Levels:       levels,
		Present:      k.Present,
		MetadataOnly: k.MetadataOnly,
	}
}

func (c *KindCatalog) removePlugin(ctx context.Context, pluginID string) {
	if c == nil || c.items == nil {
		return
	}
	c.items.StopPluginSync(pluginID)
	existing, err := c.items.ListKinds(ctx, pluginID)
	if err != nil {
		c.log.Warn("list kinds on remove failed", "plugin", pluginID, "err", err)
	}
	// Non-kind plugins (or kinds that never declared a library) leave
	// libraries and blobcache completely untouched.
	if len(existing) == 0 {
		return
	}

	var libIDs []core.LibraryID
	var libKeys []string
	seenID := make(map[core.LibraryID]bool, len(existing))
	if c.libs != nil {
		for _, rec := range existing {
			if rec.LibraryID > 0 && !seenID[rec.LibraryID] {
				seenID[rec.LibraryID] = true
				libIDs = append(libIDs, rec.LibraryID)
				if lib, err := c.libs.Retained(ctx, rec.LibraryID); err == nil && lib.Key != "" {
					libKeys = append(libKeys, lib.Key)
				}
			}
		}
	}

	// Spec §2.5 removal order: pluginitems -> libraries -> blobcache.
	if err := c.items.PurgePlugin(ctx, pluginID); err != nil {
		c.log.Warn("purge plugin items failed", "plugin", pluginID, "err", err)
	}
	if c.libs != nil {
		for _, id := range libIDs {
			if err := c.libs.Purge(ctx, id); err != nil && !errors.Is(err, core.ErrNotFound) {
				c.log.Warn("delete plugin library failed", "plugin", pluginID, "library", id, "err", err)
			}
		}
	}
	for _, key := range libKeys {
		c.deleteQuota(pluginID, key)
		c.purgeBlobNamespace(key)
	}
}

func (c *KindCatalog) blobNamespaceExistsOnDisk(libKey string) bool {
	if c.blobDir == "" || libKey == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(c.blobDir, libKey))
	return err == nil && info.IsDir()
}

func (c *KindCatalog) purgeBlobNamespace(libKey string) {
	if c.blobs == nil || libKey == "" {
		return
	}
	if c.blobDir != "" && !c.blobNamespaceExistsOnDisk(libKey) {
		return
	}
	c.blobs.Namespace(libKey, blobcache.Quota{}).Purge()
}

func (c *KindCatalog) resolvePluginTextFallback(ctx context.Context, pluginID, val, fallback string) string {
	var resolve func(string) (string, bool)
	if c != nil && c.mgr != nil {
		resolve = c.mgr.ResolveTextFunc(ctx, pluginID, "")
	}
	return plugins.ResolveTextValue(val, fallback, resolve)
}

func (c *KindCatalog) recordAllowsCatalogSync(ctx context.Context, r plugins.Record) bool {
	if !r.Enabled || !r.Manifest.HasCapability(plugins.CapCatalogProvider) {
		return false
	}
	if c.mgr != nil {
		blockers, err := c.mgr.SetupBlockers(ctx, r.ID)
		if err != nil || len(blockers) > 0 {
			return false
		}
	}
	return true
}

// PluginInGlobalSearch reports whether the plugin contributes to global search.
func (c *KindCatalog) PluginInGlobalSearch(ctx context.Context, id string) bool {
	return c.mgr == nil || c.mgr.PluginInGlobalSearch(ctx, id)
}

// Libraries implements experience.PluginLibraries.
func (c *KindCatalog) Libraries(ctx context.Context) ([]core.Library, error) {
	if c == nil || c.libs == nil {
		return nil, nil
	}
	libs, err := reqmemo.Do(ctx, fmt.Sprintf("plugin-catalog-libraries:%p", c), func() ([]core.Library, error) {
		return c.libs.List(ctx)
	})
	return slices.Clone(libs), err
}

// Library implements experience.PluginLibraries.
func (c *KindCatalog) Library(ctx context.Context, id core.LibraryID) (core.Library, error) {
	if c == nil || c.libs == nil {
		return core.Library{}, core.ErrNotFound
	}
	return c.libs.Get(ctx, id)
}

func (c *KindCatalog) scheduleTime() time.Time {
	if c.scheduleNow != nil {
		return c.scheduleNow()
	}
	return time.Now()
}

// PluginLibraryScheduleOpen applies the manifest's time gate to callers that
// already check the plugin's other access rules, such as frontend adapters.
func (c *KindCatalog) PluginLibraryScheduleOpen(ctx context.Context, lib core.Library) bool {
	if c == nil || c.mgr == nil || !lib.IsPluginBacked() {
		return true
	}
	record, err := c.mgr.Get(ctx, lib.PluginID)
	if err != nil {
		return errors.Is(err, plugins.ErrNotFound)
	}
	kind, ok := record.Manifest.MediaKindByKey(lib.KindKey)
	return !ok || kind.Library.When.IsZero() || kind.Library.OpenAt(c.scheduleTime())
}

// IsPluginLibraryActive reports whether lib's owning plugin is installed,
// enabled, has catalog_provider active (not disabled via RolesOff), declares a
// library for KindKey whose schedule (library.when) is open now, and has no
// required setup blockers. Runtime crash state
// intentionally does NOT hide the library so synced items remain browsable
// offline when a plugin fails at runtime.
func (c *KindCatalog) IsPluginLibraryActive(ctx context.Context, lib core.Library) bool {
	if c != nil && lib.IsPluginBacked() {
		if host := c.lookupHostKind(lib.PluginID, lib.KindKey); host != nil {
			return lib.Source != core.LibraryCollection || !host.Kind.MetadataOnly
		}
	}
	if c == nil || c.mgr == nil || !lib.IsPluginBacked() || lib.PluginID == "" || lib.KindKey == "" {
		return false
	}
	// A page may check many items from the same plugin library. Remember
	// missing/disabled providers too: a missing plugin must not cost one SQL
	// lookup per candidate. The read-request memo expires after two seconds;
	// background and write contexts still recheck the current record each time.
	library, _ := reqmemo.Do(ctx, fmt.Sprintf("plugin-library-active:%p:%v:%s:%s", c, lib.ID, lib.PluginID, lib.KindKey), func() (*plugins.KindLibraryDecl, error) {
		r, err := c.mgr.Get(ctx, lib.PluginID)
		if errors.Is(err, plugins.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !c.recordAllowsCatalogSync(ctx, r) {
			return nil, nil
		}
		e := r.Manifest.EffectiveEther()
		if e != nil {
			for _, k := range e.Contributes.MediaKinds {
				if k.Key == lib.KindKey && k.HasLibrary() {
					if k.MetadataOnly && lib.Source == core.LibraryCollection {
						return nil, nil
					}
					return &k.Library, nil
				}
			}
		}
		return nil, nil
	})
	// The manifest is stable for this request. Time can cross a boundary
	// while the request is still using the memo.
	return library != nil && (library.When.IsZero() || library.OpenAt(c.scheduleTime()))
}

// kindForLibrary resolves a collection view to the registered plugin kind.
func (c *KindCatalog) kindForLibrary(ctx context.Context, lib core.Library) (pluginitems.KindRecord, error) {
	if reqmemo.Active(ctx) {
		if libs, err := c.Libraries(ctx); err == nil {
			if snapshot, err := c.items.WithLibraryKinds(ctx, libs); err == nil {
				ctx = snapshot
			}
		}
	}
	if lib.Source == core.LibraryCollection {
		return c.items.GetKind(ctx, lib.PluginID, lib.KindKey)
	}
	return c.items.GetKindByLibrary(ctx, lib.ID)
}

func (c *KindCatalog) collectionSourceLibrary(ctx context.Context, lib core.Library, rec pluginitems.KindRecord) (core.Library, error) {
	if lib.Source != core.LibraryCollection {
		return lib, nil
	}
	source, err := c.libs.Get(ctx, rec.LibraryID)
	if err != nil {
		return core.Library{}, err
	}
	if source.Hidden || !c.IsPluginLibraryActive(ctx, source) {
		return core.Library{}, core.ErrNotFound
	}
	return source, nil
}

// CollectionBrowseRevision binds offset checkpoints to this collection's
// exact, committed list of picks. The adapter also checks catalogue revision.
func (c *KindCatalog) CollectionBrowseRevision(ctx context.Context, lib core.Library) (string, error) {
	revision, err := c.items.CollectionRevision(ctx, lib.CollectionID)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(struct {
		Revision int64
		Rules    []core.LibraryExclusion
		Fallback string
	}{Revision: revision, Rules: lib.Rules, Fallback: lib.VisibilityDefault})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum[:]), nil
}

// RootMediaType implements experience.PluginLibraries.
func (c *KindCatalog) RootMediaType(ctx context.Context, lib core.Library) core.MediaType {
	if c == nil || c.items == nil {
		return core.TypeMovie
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil || len(rec.Decl.Levels) == 0 {
		return core.TypeMovie
	}
	proj := pluginitems.Project(core.KindItem{Level: rec.Decl.Levels[0].Key}, rec.Decl, lib.Present, lib.CardShape)
	if proj.Type == "" {
		return core.TypeMovie
	}
	return proj.Type
}

// BrowseMediaTypes implements experience.PluginQueryTypes: the core media
// types of the levels Browse reads for q (the same levels it picks). ok is
// false when the library, the level or the match is unknown.
func (c *KindCatalog) BrowseMediaTypes(ctx context.Context, lib core.Library, q frontend.ItemQuery) ([]core.MediaType, bool) {
	if c == nil || c.items == nil {
		return nil, false
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil || len(rec.Decl.Levels) == 0 {
		return nil, false
	}
	level, levels, anyLevel, matched := browseLevelsForLibrary(rec.Decl, lib, q)
	if !matched {
		return nil, false
	}
	switch {
	case anyLevel:
		levels = nil
		for _, lv := range rec.Decl.Levels {
			levels = append(levels, lv.Key)
		}
	case level != "":
		levels = []string{level}
	}
	out := make([]core.MediaType, 0, len(levels))
	for _, key := range levels {
		out = append(out, pluginitems.Project(core.KindItem{Level: key}, rec.Decl, lib.Present).Type)
	}
	return out, len(out) > 0
}

// HasRatedItems reports whether any stored item passes the library rules and cap.
func (c *KindCatalog) HasRatedItems(ctx context.Context, lib core.Library, rating string) (bool, error) {
	if c == nil || c.items == nil {
		return false, nil
	}
	if lib.Source == core.LibraryCollection {
		_, q, ok, err := c.browseQuery(ctx, lib, frontend.ItemQuery{}, "", 1)
		if err != nil || !ok {
			return false, err
		}
		q.MaxContentRating = rating
		return c.items.HasRatedItems(ctx, q)
	}
	policy, err := c.items.DiscoveryPolicy(ctx, lib)
	if err != nil {
		return false, err
	}
	return c.items.HasRatedItems(ctx, pluginitems.BrowseQuery{
		LibraryID: lib.ID, Policy: policy, MaxContentRating: rating,
	})
}

// Count implements experience.PluginLibraries.
func (c *KindCatalog) Count(ctx context.Context, lib core.Library) (int, error) {
	if c == nil || c.items == nil {
		return 0, nil
	}
	if lib.Source == core.LibraryCollection {
		_, q, ok, err := c.browseQuery(ctx, lib, frontend.ItemQuery{}, "", 1)
		if err != nil || !ok {
			return 0, err
		}
		page, err := c.items.Browse(ctx, q)
		return page.Total, err
	}
	policy, err := c.items.DiscoveryPolicy(ctx, lib)
	if err != nil {
		return 0, err
	}
	if !policy.Passive() {
		page, err := c.items.Browse(ctx, pluginitems.BrowseQuery{LibraryID: lib.ID, Policy: policy, Limit: 1})
		return page.Total, err
	}
	tally, err := c.items.LibraryTally(ctx, lib.ID)
	if err != nil {
		return 0, err
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err == nil && len(rec.Decl.Levels) > 0 {
		return tally[rec.Decl.Levels[0].Key], nil
	}
	total := 0
	for _, v := range tally {
		total += v
	}
	return total, nil
}

type pivRequestCache struct {
	mu    sync.RWMutex
	items map[core.RatingKey]experience.PluginItemView
}

func (c *KindCatalog) pivMemo(ctx context.Context) *pivRequestCache {
	if c == nil || c.items == nil || !reqmemo.Active(ctx) || experience.PluginShelfCandidates(ctx) {
		return nil
	}
	key := fmt.Sprintf("kindcatalog:piv:%p:%d:%d", c, core.CatalogViewerID(ctx), c.items.WriteGen())
	cache, err := reqmemo.Do(ctx, key, func() (*pivRequestCache, error) {
		return &pivRequestCache{items: make(map[core.RatingKey]experience.PluginItemView)}, nil
	})
	if err != nil {
		return nil
	}
	return cache
}

func (c *KindCatalog) buildPluginItemView(rec pluginitems.KindRecord, lib core.Library, it core.KindItem, title core.Title) (experience.PluginItemView, []core.KindItemPart) {
	parts := syntheticAudiobookParts(it, title)
	view := experience.PluginItemView{
		Library:      lib,
		Title:        title,
		Images:       projectImages(pluginitems.PresentationArt(it), title.LandscapeCard),
		Chapters:     extractItemDetailChapters(it, parts),
		Unavailable:  it.Unavailable,
		Playable:     it.Unavailable == nil && it.Playable && levelIsPlayable(rec.Decl, it.Level),
		SkipContinue: shouldSkipItemContinue(rec.Decl, lib.Present, it.Level),
	}
	return view, parts
}

func (c *KindCatalog) rememberBrowseViews(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, items []core.KindItem, titles []core.Title) {
	cache := c.pivMemo(ctx)
	if cache == nil || len(items) == 0 || len(items) != len(titles) {
		return
	}
	cache.mu.Lock()
	for i, it := range items {
		if it.Key == 0 {
			continue
		}
		if _, exists := cache.items[it.Key]; exists {
			continue
		}
		view, _ := c.buildPluginItemView(rec, lib, it, titles[i])
		cache.items[it.Key] = view
	}
	cache.mu.Unlock()
}

// BrowseBatch implements experience.PluginBatchBrowseLibraries by executing all
// shelf queries for one library together in pluginitems.Service.BrowseBatch and
// projecting every unique item once.
func (c *KindCatalog) BrowseBatch(ctx context.Context, lib core.Library, queries []frontend.ItemQuery) ([]experience.PluginBrowsePage, error) {
	if experience.PluginShelfCandidates(ctx) {
		ctx = pluginitems.WithDeferredArtwork(ctx)
	}
	if c == nil || c.items == nil {
		return nil, core.ErrNotFound
	}
	if len(queries) == 0 {
		return nil, nil
	}
	if lib.Source == core.LibraryCollection {
		out := make([]experience.PluginBrowsePage, len(queries))
		for i, q := range queries {
			page, err := c.Browse(ctx, lib, q, "", q.Limit)
			if err != nil {
				return nil, err
			}
			out[i] = page
		}
		return out, nil
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return nil, err
	}
	policy, err := c.items.DiscoveryPolicy(ctx, lib)
	if err != nil {
		return nil, err
	}

	out := make([]experience.PluginBrowsePage, len(queries))
	bqs := make([]pluginitems.BrowseQuery, 0, len(queries))
	bqIdx := make([]int, 0, len(queries))
	flatFlags := make([]bool, 0, len(queries))
	viewerID := core.CatalogViewerID(ctx)
	shelfPolicy, shelf := experience.PluginShelfPolicy(ctx)

	for i, q := range queries {
		if q.Filter.Person != 0 && !core.IsPluginPersonID(q.Filter.Person) {
			out[i] = experience.PluginBrowsePage{Items: []core.Title{}, Total: 0, TotalExact: true}
			continue
		}
		level, levels, anyLevel, matched := browseLevelsForQuery(rec.Decl, lib.Present, q)
		if !matched {
			out[i] = experience.PluginBrowsePage{Items: []core.Title{}, Total: 0, TotalExact: true}
			continue
		}
		limit := q.Limit
		if limit <= 0 {
			limit = pluginitems.DefaultBrowseLimit
		}
		bq := pluginitems.BrowseQuery{
			NoTotal:          q.NoTotal,
			CheapTotal:       q.CheapTotal,
			Policy:           policy,
			LibraryID:        lib.ID,
			ViewerID:         viewerID,
			Level:            level,
			Levels:           levels,
			AnyLevel:         anyLevel,
			PersonID:         q.Filter.Person,
			Sort:             kindBrowseSort(rec, lib, q.Sort, q.Desc),
			Facets:           mapFilterToFacets(rec.Decl, q.Filter),
			Watched:          q.Watched,
			MaxContentRating: q.Filter.MaxContentRating,
			ExcludeKeys:      q.Filter.ExcludeKeys,
			Limit:            limit,
		}
		c.items.HideGenres(ctx, &bq, rec.Decl, q.Filter.ExcludeGenres)
		if shelf {
			shelfQuery := frontend.ItemQuery{Filter: core.Filter{SaferPlexRating: q.Filter.SaferPlexRating || core.PlexSaferRating(ctx)}}
			rank := pluginTitleRankPolicy(rec, lib, shelfQuery, shelfPolicy, core.CatalogViewerID(ctx))
			bq.MaxContentRating = shelfPolicy.RatingCap
			bq.ShelfPolicy = &rank
			bq.ViewerHistoryOnly = q.PluginViewerHistoryOnly
			bq.OrderedLibrary = true
		}
		if len(q.Filter.TabRules) > 0 || q.Filter.TabFallback != "" {
			tp, tpErr := c.items.CompilePolicy(ctx, lib.ID, q.Filter.TabRules, q.Filter.TabFallback)
			if tpErr != nil {
				return nil, tpErr
			}
			bq.TabPolicy = tp
		}
		bqs = append(bqs, bq)
		bqIdx = append(bqIdx, i)
		flatFlags = append(flatFlags, flatAudioQuery(rec.Decl, lib.Present, q))
	}
	if len(bqs) == 0 {
		return out, nil
	}

	pages, err := c.browseShelfPages(ctx, lib, rec, queries, bqs)
	if err != nil {
		return nil, err
	}

	// Deduplicate items across all shelves so projectItems runs once per unique item.
	uniqueItems := make([]core.KindItem, 0, len(bqs)*8)
	uniqueIdx := make(map[core.ItemRef]int, len(bqs)*8)
	for _, p := range pages {
		for _, it := range p.Items {
			if _, seen := uniqueIdx[it.Ref]; !seen {
				uniqueIdx[it.Ref] = len(uniqueItems)
				uniqueItems = append(uniqueItems, it)
			}
		}
	}
	uniqueTitles := c.projectItems(ctx, rec, lib, uniqueItems)
	anyNonFlat := false
	for _, flat := range flatFlags {
		if !flat {
			anyNonFlat = true
			break
		}
	}
	if anyNonFlat {
		c.rememberBrowseViews(ctx, rec, lib, uniqueItems, uniqueTitles)
	}

	for j, p := range pages {
		origIdx := bqIdx[j]
		flat := flatFlags[j]
		titles := make([]core.Title, len(p.Items))
		for k, it := range p.Items {
			t := uniqueTitles[uniqueIdx[it.Ref]]
			if flat && it.Playable && it.Unavailable == nil {
				t = flatAlbumIncarnation(t)
			}
			titles[k] = t
		}
		out[origIdx] = experience.PluginBrowsePage{
			Items:      titles,
			Total:      p.Total,
			TotalExact: p.TotalExact,
			NextCursor: p.NextCursor,
			Retained:   p.Retained,
		}
	}
	return out, nil
}

// QueueLibraryOpen runs only after Experience authorizes an owner library visit.
func (c *KindCatalog) QueueLibraryOpen(ctx context.Context, lib core.Library) {
	if c == nil || c.items == nil || c.mgr == nil || lib.Source != core.LibraryPlugin {
		return
	}
	c.items.QueueLibraryOpen(ctx, lib.ID, func(ctx context.Context, pluginID, job string) bool {
		return c.IsPluginLibraryActive(ctx, lib) &&
			(job == "" || c.mgr.PrepareOpenedKind(ctx, pluginID, job))
	})
}

// Browse implements experience.PluginLibraries. It reads strictly from the
// pluginitems store and never invokes the plugin runtime.
func (c *KindCatalog) browseShelfPages(ctx context.Context, lib core.Library, rec pluginitems.KindRecord, queries []frontend.ItemQuery, plans []pluginitems.BrowseQuery) ([]pluginitems.BrowsePage, error) {
	scope, publish := experience.PluginShelfPublication(ctx)
	retainedOnly := experience.PluginShelfRetainedOnly(ctx)
	if scope == "" {
		if retainedOnly {
			return make([]pluginitems.BrowsePage, len(plans)), nil
		}
		return c.items.BrowseBatch(ctx, plans)
	}
	// The catalogue query and declaration determine candidate membership.
	// Surface layout, locale and personal history are applied afterwards.
	raw, err := json.Marshal([]any{scope, lib, rec.DeclHash, rec.SchemaVersion, core.PlexSaferRating(ctx), queries})
	if err != nil {
		if retainedOnly {
			return make([]pluginitems.BrowsePage, len(plans)), nil
		}
		return c.items.BrowseBatch(ctx, plans)
	}
	return c.items.BrowseShelfPages(ctx, fmt.Sprintf("%x", sha256.Sum256(raw)), publish, retainedOnly, plans)
}

func (c *KindCatalog) Browse(ctx context.Context, lib core.Library, q frontend.ItemQuery, cursor string, limit int) (experience.PluginBrowsePage, error) {
	if experience.PluginShelfCandidates(ctx) {
		ctx = pluginitems.WithDeferredArtwork(ctx)
	}
	if c == nil || c.items == nil {
		return experience.PluginBrowsePage{}, core.ErrNotFound
	}
	if q.Filter.Person != 0 && !core.IsPluginPersonID(q.Filter.Person) {
		return experience.PluginBrowsePage{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
	}
	rec, bq, matched, err := c.browseQuery(ctx, lib, q, cursor, limit)
	if err != nil {
		return experience.PluginBrowsePage{}, err
	}
	if !matched {
		return experience.PluginBrowsePage{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
	}
	var page pluginitems.BrowsePage
	if scope, _ := experience.PluginShelfPublication(ctx); scope != "" && lib.Source == core.LibraryCollection && !q.Sort.IsLastViewed() {
		var pages []pluginitems.BrowsePage
		pages, err = c.browseShelfPages(ctx, lib, rec, []frontend.ItemQuery{q}, []pluginitems.BrowseQuery{bq})
		if err == nil {
			page = pages[0]
		}
	} else {
		page, err = c.items.Browse(ctx, bq)
	}
	if err != nil {
		return experience.PluginBrowsePage{}, err
	}
	projection := lib
	if lib.Source == core.LibraryCollection {
		projection.ID = rec.LibraryID
	}
	titles, err := c.projectIndexedPage(ctx, rec, projection, q, page.Items)
	if err != nil {
		return experience.PluginBrowsePage{}, err
	}
	return experience.PluginBrowsePage{
		Items:      titles,
		Total:      page.Total,
		TotalExact: page.TotalExact,
		NextCursor: page.NextCursor,
		Retained:   page.Retained,
	}, nil
}

// projectIndexedPage hydrates only the ordered page. Part rows have already
// passed parent policy in SQL and retain their own playback key.
func (c *KindCatalog) projectIndexedPage(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, q frontend.ItemQuery, items []core.KindItem) ([]core.Title, error) {
	var ordinary []core.KindItem
	var parts []core.RatingKey
	for _, item := range items {
		if item.Identity().PartKey == 0 {
			ordinary = append(ordinary, item)
		} else {
			parts = append(parts, item.Identity().PartKey)
		}
	}
	titles := c.projectItems(ctx, rec, lib, ordinary)
	if flatAudioQuery(rec.Decl, lib.Present, q) {
		for n, item := range ordinary {
			if item.Playable && item.Unavailable == nil {
				titles[n] = flatAlbumIncarnation(titles[n])
			}
		}
	} else {
		c.rememberBrowseViews(ctx, rec, lib, ordinary, titles)
	}
	if len(parts) == 0 {
		return titles, nil
	}
	views, err := c.ItemsMany(core.WithNoContainerExpand(ctx), parts)
	if err != nil {
		return nil, err
	}
	out := make([]core.Title, 0, len(items))
	at := 0
	for _, item := range items {
		if item.Identity().PartKey == 0 {
			out = append(out, titles[at])
			at++
			continue
		}
		if view, ok := views[item.Key]; ok {
			view.Title.LastViewedSortAt = item.LastViewedSortAt
			if item.UpdatedAt != 0 {
				view.Title.UpdatedAt = time.Unix(item.UpdatedAt, 0).UTC()
			}
			out = append(out, view.Title)
		}
	}
	return out, nil
}

func (c *KindCatalog) SearchCollectionPage(ctx context.Context, lib core.Library, query string, q frontend.ItemQuery, cursor string, limit int) (experience.PluginBrowsePage, error) {
	rec, browse, matched, err := c.browseQuery(core.WithExplicitSearch(ctx), lib, q, "", limit)
	if err != nil || !matched {
		return experience.PluginBrowsePage{}, err
	}
	if lib.Source != core.LibraryCollection {
		var ok bool
		browse.Levels, ok = searchLevelsForQuery(rec.Decl, lib.Present, q)
		if !ok {
			return experience.PluginBrowsePage{TotalExact: true}, nil
		}
		browse.Level = ""
		if q.Sort == "" {
			browse.Sort = ""
		}
	}
	page, err := c.items.Search(ctx, pluginitems.SearchQuery{
		LibraryID: browse.LibraryID, CollectionID: browse.CollectionID, Policy: browse.Policy.ForSearch(), ScopePolicy: browse.ScopePolicy.ForSearch(),
		TabPolicy: browse.TabPolicy.ForSearch(), ViewerID: browse.ViewerID, Query: query, Cursor: cursor, Offset: max(q.Offset, 0), NoTotal: q.NoTotal, Level: browse.Level, Levels: browse.Levels,
		PersonID: browse.PersonID, Facets: browse.Facets, ExcludeFacets: browse.ExcludeFacets, MaxContentRating: browse.MaxContentRating,
		Watched: browse.Watched, ExcludeKeys: browse.ExcludeKeys, Limit: limit, Sort: browse.Sort,
		ProjectedVisibility: browse.ProjectedVisibility, ProjectedVisibilityArgs: browse.ProjectedVisibilityArgs, TitleFilter: browse.TitleFilter,
	})
	if err != nil {
		return experience.PluginBrowsePage{}, err
	}
	lib.ID = rec.LibraryID
	titles, err := c.projectIndexedPage(ctx, rec, lib, q, page.Items)
	return experience.PluginBrowsePage{Items: titles, Total: page.Total, TotalExact: page.TotalExact, NextCursor: page.NextCursor}, err
}

// browseQuery builds the store query for one Browse or SkipBrowse call, so
// both read the same rows. matched is false when no level can answer q.
func (c *KindCatalog) browseQuery(ctx context.Context, lib core.Library, q frontend.ItemQuery, cursor string, limit int) (rec pluginitems.KindRecord, bq pluginitems.BrowseQuery, matched bool, err error) {
	if lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
		return rec, bq, false, nil
	}
	rec, err = c.kindForLibrary(ctx, lib)
	if err != nil {
		return rec, bq, false, err
	}
	var level string
	var levels []string
	var anyLevel bool
	level, levels, anyLevel, matched = browseLevelsForLibrary(rec.Decl, lib, q)
	if !matched {
		return rec, bq, false, nil
	}
	source, err := c.collectionSourceLibrary(ctx, lib, rec)
	if err != nil {
		return rec, bq, false, err
	}
	policy, err := c.items.DiscoveryPolicy(ctx, source)
	if err != nil {
		return rec, bq, false, err
	}
	var scopePolicy *libraryfilter.Filter
	if lib.Source == core.LibraryCollection {
		scopePolicy, err = c.items.CompilePolicy(ctx, rec.LibraryID, lib.Rules, lib.VisibilityDefault)
		if err != nil {
			return rec, bq, false, err
		}
	}
	bq = pluginitems.BrowseQuery{
		NoTotal:        q.NoTotal,
		CheapTotal:     q.CheapTotal,
		OrderedLibrary: experience.IndexedPluginLibraryBrowse(lib, q),
		TitleFilter:    q.PluginTitleFilter,
		Policy:         policy,
		LibraryID:      rec.LibraryID,
		CollectionID:   lib.CollectionID, ScopePolicy: scopePolicy,
		ViewerID:         core.CatalogViewerID(ctx),
		Level:            level,
		Levels:           levels,
		AnyLevel:         anyLevel,
		PersonID:         q.Filter.Person,
		Sort:             kindBrowseSort(rec, lib, q.Sort, q.Desc),
		Facets:           mapFilterToFacets(rec.Decl, q.Filter),
		Watched:          q.Watched,
		MaxContentRating: q.Filter.MaxContentRating,
		ExcludeKeys:      q.Filter.ExcludeKeys,
		Cursor:           cursor,
		Limit:            limit,
	}
	if shelfPolicy, shelf := experience.PluginShelfPolicy(ctx); shelf {
		shelfQuery := frontend.ItemQuery{Filter: core.Filter{SaferPlexRating: q.Filter.SaferPlexRating || core.PlexSaferRating(ctx)}}
		rank := pluginTitleRankPolicy(rec, lib, shelfQuery, shelfPolicy, core.CatalogViewerID(ctx))
		bq.MaxContentRating = shelfPolicy.RatingCap
		bq.ShelfPolicy = &rank
		bq.ViewerHistoryOnly = q.PluginViewerHistoryOnly
		bq.OrderedLibrary = lib.Source == core.LibraryPlugin
	}
	rule := experience.PluginProjectedPredicate(ctx, lib.ID)
	bq.ProjectedVisibility, bq.ProjectedVisibilityArgs = rule.Where, rule.Args
	if core.ExactListingTotal(ctx) && cursor == "" {
		bq.Offset = max(q.Offset, 0)
	}
	bq.ProjectedReleaseOldest, bq.ProjectedReleaseUpcoming = rule.Oldest, rule.Upcoming
	if bq.ProjectedVisibility == "1=1" {
		bq.ProjectedVisibility = ""
	}
	c.items.HideGenres(ctx, &bq, rec.Decl, q.Filter.ExcludeGenres)
	if filters := q.Filter.ReleasedFilters; len(filters) == 1 && filters[0].Op == ">=" {
		bq.ReleaseFrom = &filters[0].Unix
	}
	if len(q.Filter.TabRules) > 0 || q.Filter.TabFallback != "" {
		tp, tpErr := c.items.CompilePolicy(ctx, rec.LibraryID, q.Filter.TabRules, q.Filter.TabFallback)
		if tpErr != nil {
			return rec, bq, false, tpErr
		}
		bq.TabPolicy = tp
	}
	return rec, bq, true, nil
}

var _ experience.PluginCatalogRevision = (*KindCatalog)(nil)

// CatalogRevision returns the revision published after item transactions commit.
func (c *KindCatalog) CatalogRevision(ctx context.Context) (uint64, bool) {
	if c == nil || c.items == nil {
		return 0, false
	}
	return c.items.CommittedCatalogueRevision(ctx)
}

var _ experience.PluginBrowseSkipper = (*KindCatalog)(nil)

// SkipBrowse implements experience.PluginBrowseSkipper: the cursor after the
// first n rows of the browse, read from item_ref and the sort key alone. It
// builds the query Browse builds and projects nothing.
func (c *KindCatalog) SkipBrowse(ctx context.Context, lib core.Library, q frontend.ItemQuery, cursor string, n int) (string, int, bool, error) {
	if c == nil || c.items == nil {
		return "", 0, false, core.ErrNotFound
	}
	if q.Filter.Person != 0 && !core.IsPluginPersonID(q.Filter.Person) {
		return "", 0, true, nil
	}
	_, bq, matched, err := c.browseQuery(ctx, lib, q, cursor, n)
	if err != nil {
		return "", 0, false, err
	}
	if !matched {
		return "", 0, true, nil
	}
	return c.items.SkipBrowse(ctx, bq, n)
}

// Item implements experience.PluginLibraries.
func (c *KindCatalog) Item(ctx context.Context, key core.RatingKey) (experience.PluginItemView, error) {
	if c == nil || c.items == nil || c.libs == nil || !key.IsPluginKey() {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	if parentKey, index, ok := key.PluginChapter(); ok {
		parent, err := c.Item(ctx, parentKey)
		if err != nil {
			return experience.PluginItemView{}, err
		}
		titles := chapterTracks(c.withCachedAudioChapters(parent.Title))
		if index >= len(titles) {
			return experience.PluginItemView{}, core.ErrNotFound
		}
		parent.Title, parent.Chapters = titles[index], nil
		return parent, nil
	}
	if parentKey, partIdx, isPart := key.PluginPart(); isPart {
		return c.syntheticPartItemView(ctx, parentKey, partIdx)
	}
	item, libID, err := c.items.GetByKey(ctx, key)
	if err != nil {
		if part, parentItem, partLibID, perr := c.items.GetPartByKey(ctx, key); perr == nil {
			return c.projectPartView(ctx, part, parentItem, partLibID)
		}
		return experience.PluginItemView{}, core.ErrNotFound
	}
	lib, err := c.libs.Get(ctx, libID)
	if err != nil {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	rec, err := c.items.GetKindByLibrary(ctx, libID)
	if err != nil {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	hidden, e := c.items.ItemHidden(core.WithExplicitSearch(ctx), lib, item.Ref)
	if e != nil || hidden {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	c.items.PinItemAsync(item.Ref)
	if !core.NoContainerExpand(ctx) && rec.Decl.Browse.Expand.ExpandsLevel(item.Level) {
		didExpand, timedOut := c.maybeExpandContainer(ctx, rec, lib, item)
		if timedOut {
			core.ReportDetailPending(ctx, key, "children")
		}
		if didExpand {
			if refreshed, _, gerr := c.items.GetByKey(ctx, key); gerr == nil {
				item = refreshed
			}
		}
	}
	titles := c.projectItems(ctx, rec, lib, []core.KindItem{item})
	parts := syntheticAudiobookParts(item, titles[0])
	if len(parts) == 0 && item.Playable && item.Unavailable == nil {
		if stored, serr := c.items.ListParts(ctx, item.Ref); serr == nil && len(stored) > 1 {
			parts = make([]core.KindItemPart, len(stored))
			for i, sp := range stored {
				parts[i] = sp.KindItemPart()
			}
		}
	}
	return experience.PluginItemView{
		Library:      lib,
		Title:        titles[0],
		Images:       projectImages(pluginitems.PresentationArt(item), titles[0].LandscapeCard),
		Chapters:     extractItemDetailChapters(item, parts),
		Unavailable:  item.Unavailable,
		Playable:     item.Unavailable == nil && item.Playable && levelIsPlayable(rec.Decl, item.Level),
		SkipContinue: shouldSkipItemContinue(rec.Decl, lib.Present, item.Level),
	}, nil
}

func (c *KindCatalog) projectPartView(ctx context.Context, part pluginitems.StoredPart, parentItem core.KindItem, libID core.LibraryID) (experience.PluginItemView, error) {
	lib, err := c.libs.Get(ctx, libID)
	if err != nil {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	rec, err := c.items.GetKindByLibrary(ctx, libID)
	if err != nil {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	hidden, e := c.items.ItemHidden(core.WithExplicitSearch(ctx), lib, parentItem.Ref)
	if e != nil || hidden {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	c.items.PinItemAsync(parentItem.Ref)
	parentTitles := c.projectItems(ctx, rec, lib, []core.KindItem{parentItem})
	return experience.PluginItemView{
		Library:      lib,
		Title:        projectPartTitle(rec, lib, parentTitles[0], part),
		Images:       projectImages(pluginitems.PresentationArt(parentItem), parentTitles[0].LandscapeCard),
		Unavailable:  parentItem.Unavailable,
		Playable:     parentItem.Unavailable == nil && parentItem.Playable && levelIsPlayable(rec.Decl, parentItem.Level),
		SkipContinue: shouldSkipItemContinue(rec.Decl, lib.Present, parentItem.Level),
	}, nil
}

func projectPartTitle(rec pluginitems.KindRecord, lib core.Library, parent core.Title, part pluginitems.StoredPart) core.Title {
	title := part.Name
	if title == "" {
		title = fmt.Sprintf("Part %d", part.PartIndex+1)
	}
	mediaClass := parent.MediaClass
	if mediaClass == "" {
		mediaClass = core.MediaClass(rec.Decl.Media)
	}
	parents := make([]core.TitleParent, 0, len(parent.MediaParents)+1)
	parents = append(parents, core.TitleParent{
		Key:   parent.Key,
		Title: parent.Title,
		Role:  parent.MediaRole,
	})
	parents = append(parents, parent.MediaParents...)

	mbType := parent.MBItemType
	switch mediaClass {
	case core.MediaClassAudiobook:
		mbType = "AudioBook"
	case core.MediaClassMusic, core.MediaClassPodcast:
		mbType = "Audio"
	}

	out := parent
	out.Key = part.Key
	out.Title = title
	out.SortTitle = title
	out.LibraryID = lib.ID
	out.ParentKey = parent.Key
	out.ParentTitle = parent.Title
	out.ItemIndex = part.PartIndex + 1
	out.ChildCount = 0
	out.LeafCount = 0
	out.MediaClass = mediaClass
	out.MediaRole = core.MediaRolePart
	out.MediaParents = parents
	out.MBItemType = mbType
	if part.DurationSec > 0 {
		out.Runtime = time.Duration(part.DurationSec * float64(time.Second))
	} else {
		out.Runtime = 0
	}
	return out
}

func (c *KindCatalog) syntheticPartItemView(ctx context.Context, parentKey core.RatingKey, partIdx int) (experience.PluginItemView, error) {
	item, libID, err := c.items.GetByKey(ctx, parentKey)
	if err != nil {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	lib, err := c.libs.Get(ctx, libID)
	if err != nil {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	rec, err := c.items.GetKindByLibrary(ctx, libID)
	if err != nil {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	hidden, e := c.items.ItemHidden(core.WithExplicitSearch(ctx), lib, item.Ref)
	if e != nil || hidden {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	c.items.PinItemAsync(item.Ref)
	titles := c.projectItems(ctx, rec, lib, []core.KindItem{item})
	parts := syntheticAudiobookParts(item, titles[0])
	if partIdx < 0 || partIdx >= len(parts) {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	partTitle, ok := buildSyntheticPartTitle(titles[0], parts[partIdx])
	if !ok {
		return experience.PluginItemView{}, core.ErrNotFound
	}
	return experience.PluginItemView{
		Library:      lib,
		Title:        partTitle,
		Images:       projectImages(pluginitems.PresentationArt(item), partTitle.LandscapeCard),
		Playable:     item.Unavailable == nil && item.Playable && levelIsPlayable(rec.Decl, item.Level),
		SkipContinue: shouldSkipItemContinue(rec.Decl, lib.Present, item.Level),
		Unavailable:  item.Unavailable,
	}, nil
}

// ItemsMany implements experience.PluginLibraries using batched item, artwork,
// and visibility queries per library rather than one query per key.
func (c *KindCatalog) ItemsMany(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]experience.PluginItemView, error) {
	out, err := c.itemsMany(ctx, keys)
	if err != nil || !core.PluginDiscovery(ctx) || len(out) == 0 {
		return out, err
	}
	byLibrary := make(map[core.LibraryID][]core.ItemRef)
	libs := make(map[core.LibraryID]core.Library)
	for _, item := range out {
		byLibrary[item.Library.ID] = append(byLibrary[item.Library.ID], item.Title.ItemRef)
		libs[item.Library.ID] = item.Library
	}
	allowed := make(map[core.LibraryID]map[core.ItemRef]bool, len(libs))
	for id, refs := range byLibrary {
		allowed[id], err = c.items.FilterDiscoveredRefs(core.WithExplicitSearch(ctx), libs[id], refs)
		if err != nil {
			return nil, err
		}
	}
	for key, item := range out {
		if !allowed[item.Library.ID][item.Title.ItemRef] {
			delete(out, key)
		}
	}
	return out, nil
}

func (c *KindCatalog) itemsMany(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]experience.PluginItemView, error) {
	if experience.PluginShelfCandidates(ctx) {
		ctx = pluginitems.WithDeferredArtwork(ctx)
	}
	out := make(map[core.RatingKey]experience.PluginItemView, len(keys))
	if c == nil || c.items == nil || c.libs == nil || len(keys) == 0 {
		return out, nil
	}
	type partReq struct {
		key       core.RatingKey
		parentKey core.RatingKey
		partIdx   int
		chapter   bool
	}
	pivCache := c.pivMemo(ctx)
	fetchKeys := make([]core.RatingKey, 0, len(keys))
	seenFetch := make(map[core.RatingKey]bool, len(keys))
	wantDirect := make(map[core.RatingKey]bool, len(keys))
	partParents := make(map[core.RatingKey]bool)
	var partReqs []partReq
	for _, k := range keys {
		if !k.IsPluginKey() {
			continue
		}
		parentKey, partIdx, chapter := k.PluginChapter()
		if !chapter {
			parentKey, partIdx, _ = k.PluginPart()
		}
		if parentKey != 0 {
			partReqs = append(partReqs, partReq{key: k, parentKey: parentKey, partIdx: partIdx, chapter: chapter})
			partParents[parentKey] = true
			if !seenFetch[parentKey] {
				seenFetch[parentKey] = true
				fetchKeys = append(fetchKeys, parentKey)
			}
		}
	}
	if pivCache != nil {
		pivCache.mu.RLock()
		for _, k := range keys {
			if !k.IsPluginKey() {
				continue
			}
			if _, _, isPart := k.PluginPart(); isPart {
				continue
			}
			if _, _, chapter := k.PluginChapter(); chapter {
				continue
			}
			if !partParents[k] {
				if cached, ok := pivCache.items[k]; ok {
					out[k] = cached
					continue
				}
			}
			wantDirect[k] = true
			if !seenFetch[k] {
				seenFetch[k] = true
				fetchKeys = append(fetchKeys, k)
			}
		}
		pivCache.mu.RUnlock()
	} else {
		for _, k := range keys {
			if !k.IsPluginKey() {
				continue
			}
			if _, _, isPart := k.PluginPart(); isPart {
				continue
			}
			if _, _, chapter := k.PluginChapter(); chapter {
				continue
			}
			wantDirect[k] = true
			if !seenFetch[k] {
				seenFetch[k] = true
				fetchKeys = append(fetchKeys, k)
			}
		}
	}
	if len(fetchKeys) == 0 {
		return out, nil
	}
	keyed, err := c.items.GetByKeys(ctx, fetchKeys)
	if err != nil {
		return out, err
	}
	byLib := make(map[core.LibraryID][]core.KindItem)
	var libOrder []core.LibraryID
	seenKey := make(map[core.RatingKey]bool, len(keyed))
	var missing []core.RatingKey
	for _, key := range fetchKeys {
		if seenKey[key] {
			continue
		}
		ki, ok := keyed[key]
		if !ok {
			if wantDirect[key] {
				missing = append(missing, key)
			}
			continue
		}
		seenKey[key] = true
		if _, exists := byLib[ki.LibraryID]; !exists {
			libOrder = append(libOrder, ki.LibraryID)
		}
		byLib[ki.LibraryID] = append(byLib[ki.LibraryID], ki.Item)
	}
	storedPartsByParent := make(map[core.ItemRef][]pluginitems.StoredPart)
	if len(missing) > 0 {
		if parts, err := c.items.GetPartsByKeys(ctx, missing); err == nil && len(parts) > 0 {
			refs := make([]core.ItemRef, 0, len(parts))
			for _, part := range parts {
				refs = append(refs, part.ItemRef)
				storedPartsByParent[part.ItemRef] = append(storedPartsByParent[part.ItemRef], part)
			}
			if loaded, err := c.items.GetByRefs(ctx, refs); err == nil {
				for _, parent := range loaded {
					if seenKey[parent.Item.Key] {
						continue
					}
					if _, exists := byLib[parent.LibraryID]; !exists {
						libOrder = append(libOrder, parent.LibraryID)
					}
					byLib[parent.LibraryID] = append(byLib[parent.LibraryID], parent.Item)
				}
			}
		}
	}

	type projectedParent struct {
		item  core.KindItem
		view  experience.PluginItemView
		parts []core.KindItemPart
	}
	var parents map[core.RatingKey]projectedParent
	if len(partReqs) > 0 {
		parents = make(map[core.RatingKey]projectedParent, len(partReqs))
	}

	visCtx := core.WithExplicitSearch(ctx)
	for _, libID := range libOrder {
		lib, err := c.libs.Get(ctx, libID)
		if err != nil {
			continue
		}
		rec, err := c.items.GetKindByLibrary(ctx, libID)
		if err != nil {
			continue
		}
		candidates := byLib[libID]
		refs := make([]core.ItemRef, len(candidates))
		for i, it := range candidates {
			refs[i] = it.Ref
		}
		visibleRefs, err := c.items.FilterVisibleRefs(visCtx, lib, refs)
		if err != nil {
			continue
		}
		visibleItems := make([]core.KindItem, 0, len(candidates))
		for _, it := range candidates {
			if visibleRefs[it.Ref] {
				visibleItems = append(visibleItems, it)
			}
		}
		if len(visibleItems) == 0 {
			continue
		}
		titles := c.projectItems(ctx, rec, lib, visibleItems)
		if pivCache != nil {
			pivCache.mu.Lock()
		}
		for i, it := range visibleItems {
			view, parts := c.buildPluginItemView(rec, lib, it, titles[i])
			if pivCache != nil && it.Key != 0 {
				pivCache.items[it.Key] = view
			}
			if storedParts := storedPartsByParent[it.Ref]; len(storedParts) > 0 {
				if !experience.PluginShelfCandidates(ctx) {
					c.items.PinItemAsync(it.Ref)
				}
				for _, part := range storedParts {
					partView := view
					partView.Title = projectPartTitle(rec, lib, view.Title, part)
					partView.Chapters = nil
					out[part.Key] = partView
				}
			}
			if wantDirect[it.Key] {
				out[it.Key] = view
			}
			if parents != nil {
				parents[it.Key] = projectedParent{item: it, view: view, parts: parts}
			}
		}
		if pivCache != nil {
			pivCache.mu.Unlock()
		}
	}
	var chapterProbeKeys []core.RatingKey
	for _, request := range partReqs {
		if pp, ok := parents[request.parentKey]; ok && request.chapter && needsAudioChapterProbe(pp.view.Title) {
			chapterProbeKeys = append(chapterProbeKeys, request.parentKey)
		}
	}
	var chapterProbes map[core.RatingKey]core.MediaInfo
	if c.cachedAudioProbes != nil && len(chapterProbeKeys) > 0 {
		chapterProbes = c.cachedAudioProbes(ctx, chapterProbeKeys)
	}
	chapterPages := make(map[core.RatingKey][]core.Title)
	for _, pr := range partReqs {
		pp, ok := parents[pr.parentKey]
		if !ok {
			continue
		}
		if pr.chapter {
			titles, built := chapterPages[pr.parentKey]
			if !built {
				parent := pp.view.Title
				if c.cachedAudioProbes == nil {
					parent = c.withCachedAudioChapters(parent)
				} else if info, found := chapterProbes[pr.parentKey]; found {
					parent = withAudioChapterProbe(parent, info)
				}
				titles = chapterTracks(parent)
				chapterPages[pr.parentKey] = titles
			}
			if pr.partIdx < len(titles) {
				view := pp.view
				view.Title, view.Chapters = titles[pr.partIdx], nil
				out[pr.key] = view
			}
			continue
		}
		if pr.partIdx < 0 || pr.partIdx >= len(pp.parts) {
			continue
		}
		partTitle, ok := buildSyntheticPartTitle(pp.view.Title, pp.parts[pr.partIdx])
		if !ok {
			continue
		}
		out[pr.key] = experience.PluginItemView{
			Library:      pp.view.Library,
			Title:        partTitle,
			Images:       pp.view.Images,
			Playable:     pp.view.Playable,
			SkipContinue: pp.view.SkipContinue,
			Unavailable:  pp.view.Unavailable,
		}
	}
	return out, nil
}

// flatPlayableAlbum reports whether a kind is the single-level playable
// album shape a flat music plugin declares: one playable level typed as a
// container (MediaBrowser MusicAlbum, or Plex base artist). Clients of
// those protocols only ever play leaf items, so such an album is also
// presented once as its own Audio/track child (see flatAlbumIncarnation);
// Jellyfin's album play button and Songs tab, and Plex's album track list,
// all reach the playable item that way.
func flatPlayableAlbum(decl plugins.MediaKindMeta, present core.Presentations) bool {
	if len(decl.Levels) != 1 || !decl.Levels[0].Playable {
		return false
	}
	if present.MediaBrowser != nil && present.MediaBrowser.ItemTypes[decl.Levels[0].Key] == "MusicAlbum" {
		return true
	}
	return present.Plex != nil && present.Plex.Base == "artist"
}

// flatAlbumIncarnation is a flat playable album presented as its own single
// playable child: same item and Key, typed as the leaf (Audio), naming
// itself as its album.
func flatAlbumIncarnation(t core.Title) core.Title {
	origRole := t.MediaRole
	if origRole == "" {
		origRole = core.MediaRoleAlbum
	}
	parent := core.TitleParent{Key: t.Key, Title: t.Title, Role: origRole}
	parents := make([]core.TitleParent, 0, len(t.MediaParents)+1)
	parents = append(parents, parent)
	parents = append(parents, t.MediaParents...)
	t.SelfChild = true
	t.MBItemType = "Audio"
	t.MediaRole = core.MediaRoleTrack
	t.MediaParents = parents
	t.ParentKey = t.Key
	t.ParentTitle = t.Title
	t.ChildCount = 0
	t.LeafCount = 0
	return t
}

// wantsMBType reports whether the query's IncludeItemTypes named the given
// MediaBrowser type (carried lowercased in UnservedTypes).
func wantsMBType(q frontend.ItemQuery, name string) bool {
	for _, kind := range q.UnservedTypes {
		if strings.EqualFold(kind, name) {
			return true
		}
	}
	return false
}

// excludesMBType reports whether the query excluded the given MediaBrowser
// type by name.
func excludesMBType(q frontend.ItemQuery, name string) bool {
	for _, excluded := range q.ExcludedTypes {
		if strings.EqualFold(string(excluded), name) {
			return true
		}
	}
	return false
}

// flatAudioQuery reports whether q asks for Audio items a flat playable
// album kind answers with its albums' Audio incarnations (Jellyfin's Songs
// tab), without also asking for the albums themselves.
func flatAudioQuery(decl plugins.MediaKindMeta, present core.Presentations, q frontend.ItemQuery) bool {
	return flatPlayableAlbum(decl, present) && wantsMBType(q, "Audio") &&
		!wantsMBType(q, "MusicAlbum") && !excludesMBType(q, "Audio")
}

// Children implements experience.PluginLibraries.
func hasGrandchildLevels(decl plugins.MediaKindMeta, parentLevel string) bool {
	for _, child := range decl.ChildLevels(parentLevel) {
		if decl.HasChildLevels(child.Key) {
			return true
		}
	}
	return false
}

func resolveFilteredChildLevels(decl plugins.MediaKindMeta, _ core.Presentations, parentLevel string, recursive bool, reqLevel, reqRole string) []string {
	reqLevel = strings.TrimSpace(reqLevel)
	reqRole = strings.TrimSpace(reqRole)
	var candidates []plugins.KindLevel
	parent, _, _ := decl.Level(parentLevel)
	if parent.Members {
		candidates = slices.Clone(decl.Levels)
	} else if !recursive {
		candidates = decl.ChildLevels(parentLevel)
	} else {
		queue := []string{parentLevel}
		seen := map[string]bool{parentLevel: true}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, ch := range decl.ChildLevels(cur) {
				if seen[ch.Key] {
					continue
				}
				seen[ch.Key] = true
				candidates = append(candidates, ch)
				queue = append(queue, ch.Key)
			}
		}
	}
	if reqLevel != "" {
		filtered := candidates[:0]
		for _, lv := range candidates {
			if strings.EqualFold(lv.Key, reqLevel) {
				filtered = append(filtered, lv)
			}
		}
		candidates = filtered
	}
	if reqRole == "" {
		out := make([]string, 0, len(candidates))
		for _, lv := range candidates {
			out = append(out, lv.Key)
		}
		return out
	}
	// Spec: match a child level's declared role first, then a role-less child
	// level by its level key so every media.childCounts key works with ?role=.
	var byRole []string
	for _, lv := range candidates {
		if declRole := strings.TrimSpace(lv.Role); declRole != "" && strings.EqualFold(declRole, reqRole) {
			byRole = append(byRole, lv.Key)
		}
	}
	if len(byRole) > 0 {
		return byRole
	}
	var byKey []string
	for _, lv := range candidates {
		if strings.TrimSpace(lv.Role) == "" && strings.EqualFold(lv.Key, reqRole) {
			byKey = append(byKey, lv.Key)
		}
	}
	return byKey
}

func isMemberLevel(decl plugins.MediaKindMeta, level string) bool {
	lv, _, _ := decl.Level(level)
	return lv.Members
}

func resolveChildLevelsForQuery(decl plugins.MediaKindMeta, present core.Presentations, parentLevel string, q frontend.ItemQuery) (levels []string, filtering bool, allDirect bool) {
	reqLevel := strings.TrimSpace(q.Level)
	reqRole := strings.TrimSpace(q.Role)
	hasTypeFilter := len(q.Types) > 0 || len(q.UnservedTypes) > 0 || len(q.ExcludedTypes) > 0
	if reqLevel == "" && reqRole == "" && (!hasTypeFilter || !decl.HasChildLevels(parentLevel) && !isMemberLevel(decl, parentLevel)) {
		return nil, false, false
	}
	levelKeys := resolveFilteredChildLevels(decl, present, parentLevel, q.Recursive, reqLevel, reqRole)
	if hasTypeFilter {
		matched := levelKeys[:0]
		for _, lk := range levelKeys {
			lv, idx, ok := decl.Level(lk)
			if !ok {
				continue
			}
			projected := pluginitems.Project(core.KindItem{Level: lv.Key}, decl, present)
			if len(q.Types) > 0 || len(q.UnservedTypes) > 0 {
				if !levelMatchesQueryTypes(lv, idx, decl, present, projected, q) {
					continue
				}
			} else if levelExcludedByQuery(lv, idx, decl, present, projected, q) {
				continue
			}
			matched = append(matched, lv.Key)
		}
		levelKeys = matched
	}
	if len(levelKeys) == 0 {
		return nil, true, false
	}
	direct := true
	for _, lk := range levelKeys {
		if decl.LevelParent(lk) != parentLevel {
			direct = false
			break
		}
	}
	return levelKeys, true, direct
}

func (c *KindCatalog) Children(ctx context.Context, parent core.RatingKey, recursive bool, cursor string, limit int) (experience.PluginBrowsePage, error) {
	return c.ChildrenQuery(ctx, parent, frontend.ItemQuery{Recursive: recursive}, cursor, limit)
}

// ChildrenFiltered implements experience.PluginFilteredChildrenLibraries,
// pushing optional child level and semantic role filters directly into SQL so
// filtered child paging stays O(page).
func (c *KindCatalog) ChildrenFiltered(ctx context.Context, parent core.RatingKey, recursive bool, reqLevel, reqRole, cursor string, limit int) (experience.PluginBrowsePage, error) {
	return c.ChildrenQuery(ctx, parent, frontend.ItemQuery{
		Recursive: recursive,
		Level:     reqLevel,
		Role:      reqRole,
	}, cursor, limit)
}

// SkipChildren seeks in the ordered direct-child index. Recursive walks,
// artist release groups and synthetic parts keep their existing paths.
func (c *KindCatalog) SkipChildren(ctx context.Context, parent core.RatingKey, q frontend.ItemQuery, cursor string, n int) (string, int, bool, error) {
	if c == nil || c.items == nil || c.libs == nil || !parent.IsPluginKey() || parent.IsPluginPartKey() || (strings.HasPrefix(cursor, "part:") || strings.HasPrefix(cursor, "stored-part:") || strings.HasPrefix(cursor, "chapter:")) {
		return "", 0, false, nil
	}
	item, libID, err := c.items.GetByKey(ctx, parent)
	if err != nil {
		return "", 0, false, nil
	}
	lib, err := c.libs.Get(ctx, libID)
	if err != nil {
		return "", 0, false, nil
	}
	rec, err := c.items.GetKindByLibrary(ctx, libID)
	if err != nil {
		return "", 0, false, nil
	}
	level, levelIdx, _ := rec.Decl.Level(item.Level)
	if level.Members {
		levels, filtering, _ := resolveChildLevelsForQuery(rec.Decl, lib.Present, item.Level, q)
		if filtering && len(levels) == 0 {
			return "", 0, true, nil
		}
		return c.items.SkipDisplayMembers(ctx, pluginitems.DisplayMemberQuery{ListRef: item.Ref, Levels: levels, Cursor: cursor}, n)
	}
	_, role := pluginitems.ResolveMediaClassAndRole(item.Level, rec.Decl, lib.Present)
	levels, filtering, allDirect := resolveChildLevelsForQuery(rec.Decl, lib.Present, item.Level, q)
	if (!filtering && (role == core.MediaRoleArtist || item.Playable)) ||
		(q.Recursive && hasGrandchildLevels(rec.Decl, item.Level) && !(filtering && allDirect)) {
		return "", 0, false, nil
	}
	c.expandChildrenPage(ctx, parent, rec, lib, item, levelIdx, cursor)
	if filtering && len(levels) == 0 {
		return "", 0, true, nil
	}
	policy, err := c.items.DiscoveryPolicy(ctx, lib)
	if err != nil {
		return "", 0, false, err
	}
	return c.items.SkipBrowse(ctx, pluginitems.BrowseQuery{
		LibraryID: lib.ID, ParentRef: item.Ref, Levels: levels, Cursor: cursor, Policy: policy, Sort: childBrowseSort(rec, lib, q), ViewerID: core.CatalogViewerID(ctx),
	}, n)
}

func (c *KindCatalog) expandChildrenPage(ctx context.Context, parent core.RatingKey, rec pluginitems.KindRecord, lib core.Library, item core.KindItem, levelIdx int, cursor string) {
	if cursor != "" || core.NoContainerExpand(ctx) {
		return
	}
	if rec.Decl.Browse.Expand.ExpandsLevel(item.Level) {
		if _, timedOut := c.maybeExpandContainer(ctx, rec, lib, item); timedOut {
			core.ReportDetailPending(ctx, parent, "children")
		}
		return
	}
	if c.maybeHydrateContainer(ctx, rec, lib, item, levelIdx) {
		core.ReportDetailPending(ctx, parent, "children")
	}
}

// ChildrenQuery implements experience.PluginQueryChildrenLibraries, pushing
// optional child level, role, and media-type filters directly into SQL so
// filtered and typed child paging stays O(page).
// GrantedPlaylistChildren pages explicit list membership through collection
// grants. Non-playlist child queries continue to use the hierarchy reader.
func (c *KindCatalog) GrantedPlaylistChildren(ctx context.Context, parent core.RatingKey, libraries []core.Library, q frontend.ItemQuery, cursor string, limit int) (experience.PluginBrowsePage, bool, error) {
	item, libID, err := c.items.GetByKey(ctx, parent)
	if err != nil {
		return experience.PluginBrowsePage{}, false, nil
	}
	rec, err := c.items.GetKindByLibrary(ctx, libID)
	if err != nil {
		return experience.PluginBrowsePage{}, false, err
	}
	level, _, _ := rec.Decl.Level(item.Level)
	if !level.Members {
		return experience.PluginBrowsePage{}, false, nil
	}
	lib, err := c.libs.Get(ctx, libID)
	if err != nil {
		return experience.PluginBrowsePage{}, true, err
	}
	policy, err := c.items.DiscoveryPolicy(ctx, lib)
	if err != nil {
		return experience.PluginBrowsePage{}, true, err
	}
	grants := make([]pluginitems.PlaylistGrant, 0, len(libraries))
	for _, collection := range libraries {
		scope, err := c.items.CompilePolicy(ctx, libID, collection.Rules, collection.VisibilityDefault)
		if err != nil {
			return experience.PluginBrowsePage{}, true, err
		}
		grants = append(grants, pluginitems.PlaylistGrant{CollectionID: collection.CollectionID, Policy: scope})
	}
	levels, filtering, _ := resolveChildLevelsForQuery(rec.Decl, lib.Present, item.Level, q)
	if filtering && len(levels) == 0 {
		return experience.PluginBrowsePage{TotalExact: true}, true, nil
	}
	query := pluginitems.BrowseQuery{LibraryID: libID, AnyLevel: true, Levels: levels, Policy: policy, ViewerID: core.CatalogViewerID(ctx),
		MaxContentRating: q.Filter.MaxContentRating, Watched: q.Watched, ExcludeKeys: q.Filter.ExcludeKeys}
	rule := experience.PluginProjectedPredicate(ctx, libID)
	query.ProjectedVisibility, query.ProjectedVisibilityArgs = rule.Where, rule.Args
	c.items.HideGenres(ctx, &query, rec.Decl, q.Filter.ExcludeGenres)
	query.Offset, query.TitleFilter = q.Offset, q.PluginTitleFilter
	if q.Sort != "" {
		query.Sort = mapBrowseSort(q.Sort, q.Desc)
	}
	page, err := c.items.GrantedPlaylistOrderedPage(ctx, query, item.Ref, grants, cursor, limit)
	if err != nil {
		return experience.PluginBrowsePage{}, true, err
	}
	titles := c.projectItems(ctx, rec, lib, page.Items)
	for n := range titles {
		titles[n].ItemIndex = page.Positions[n] + 1
		titles[n].Disc = 0
	}
	return experience.PluginBrowsePage{Items: titles, NextCursor: page.NextCursor, Total: page.Total, TotalExact: page.TotalExact}, true, nil
}

func (c *KindCatalog) ChildrenQuery(ctx context.Context, parent core.RatingKey, q frontend.ItemQuery, cursor string, limit int) (experience.PluginBrowsePage, error) {
	if c == nil || c.items == nil || c.libs == nil || !parent.IsPluginKey() {
		return experience.PluginBrowsePage{}, core.ErrNotFound
	}
	if _, _, chapter := parent.PluginChapter(); chapter || parent.IsPluginPartKey() {
		return experience.PluginBrowsePage{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
	}
	parentItem, libID, err := c.items.GetByKey(ctx, parent)
	if err != nil {
		if _, _, _, perr := c.items.GetPartByKey(ctx, parent); perr == nil {
			return experience.PluginBrowsePage{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
		}
		return experience.PluginBrowsePage{}, core.ErrNotFound
	}
	lib, err := c.libs.Get(ctx, libID)
	if err != nil {
		return experience.PluginBrowsePage{}, core.ErrNotFound
	}
	rec, err := c.items.GetKindByLibrary(ctx, libID)
	if err != nil {
		return experience.PluginBrowsePage{}, core.ErrNotFound
	}
	parentLevelDecl, levelIdx, _ := rec.Decl.Level(parentItem.Level)
	exact := core.ExactListingTotal(ctx)
	rule := experience.PluginProjectedPredicate(ctx, libID)
	listing := pluginitems.BrowseQuery{
		LibraryID: libID, AnyLevel: true, ViewerID: core.CatalogViewerID(ctx), Watched: q.Watched,
		TitleFilter: q.PluginTitleFilter, Offset: q.Offset, PersonID: q.Filter.Person,
		MaxContentRating: q.Filter.MaxContentRating, ExcludeKeys: q.Filter.ExcludeKeys,
		Facets:              mapFilterToFacets(rec.Decl, q.Filter),
		ProjectedVisibility: rule.Where, ProjectedVisibilityArgs: rule.Args,
	}
	c.items.HideGenres(ctx, &listing, rec.Decl, q.Filter.ExcludeGenres)
	if parentLevelDecl.Members {
		if q.ChildScanLimit > 0 {
			return experience.PluginBrowsePage{}, nil
		}
		levels, filtering, _ := resolveChildLevelsForQuery(rec.Decl, lib.Present, parentItem.Level, q)
		if filtering && len(levels) == 0 {
			return experience.PluginBrowsePage{TotalExact: true}, nil
		}
		members := pluginitems.DisplayMemberQuery{
			ListRef: parentItem.Ref, Levels: levels, Cursor: cursor, Limit: limit,
		}
		if exact {
			listing.Policy, err = c.items.DiscoveryPolicy(ctx, lib)
			if err != nil {
				return experience.PluginBrowsePage{}, err
			}
			members.Filter = &listing
		}
		page, offset, err := c.items.ReadDisplayMembers(ctx, members)
		if err != nil {
			return experience.PluginBrowsePage{}, err
		}
		if q.Sort.IsLastViewed() {
			if err := c.items.LoadItemHistory(ctx, lib.ID, core.CatalogViewerID(ctx), page.Items); err != nil {
				return experience.PluginBrowsePage{}, err
			}
		}
		titles := c.projectItems(ctx, rec, lib, page.Items)
		for i := range titles {
			titles[i].ItemIndex = offset + i + 1
			titles[i].Disc = 0
		}
		return experience.PluginBrowsePage{Items: titles, Total: page.Total, TotalExact: page.TotalExact, NextCursor: page.NextCursor}, nil
	}
	_, parentRole := pluginitems.ResolveMediaClassAndRole(parentItem.Level, rec.Decl, lib.Present)
	c.expandChildrenPage(ctx, parent, rec, lib, parentItem, levelIdx, cursor)

	recursive := q.Recursive
	targetLevels, filtering, allDirect := resolveChildLevelsForQuery(rec.Decl, lib.Present, parentItem.Level, q)
	var targetLevelSet map[string]bool
	if filtering {
		if len(targetLevels) == 0 {
			return experience.PluginBrowsePage{Items: []core.Title{}, Total: 0, TotalExact: true}, nil
		}
		targetLevelSet = make(map[string]bool, len(targetLevels))
		for _, lv := range targetLevels {
			targetLevelSet[lv] = true
		}
	}

	if !recursive && !filtering && parentRole == core.MediaRoleArtist && q.Sort == "" {
		policy, err := c.items.DiscoveryPolicy(ctx, lib)
		if err != nil {
			return experience.PluginBrowsePage{}, err
		}
		query := pluginitems.BrowseQuery{
			LibraryID: lib.ID, ParentRef: parentItem.Ref, Cursor: cursor, Limit: limit, Policy: policy,
			NoTotal: q.ChildScanLimit > 0,
		}
		if exact {
			listing.ParentRef, listing.Limit, listing.Policy = parentItem.Ref, limit, policy
			query = listing
		}
		page, err := c.items.ArtistReleases(ctx, query)
		if err != nil {
			return experience.PluginBrowsePage{}, err
		}
		return c.projectChildPage(ctx, rec, lib, page), nil
	}
	if !filtering && (strings.HasPrefix(cursor, "part:") || strings.HasPrefix(cursor, "stored-part:") || strings.HasPrefix(cursor, "chapter:")) {
		return c.readChildParts(ctx, rec, lib, parentItem, q, cursor, limit)
	}
	policy, err := c.items.DiscoveryPolicy(ctx, lib)
	if err != nil {
		return experience.PluginBrowsePage{}, err
	}
	query := pluginitems.BrowseQuery{
		LibraryID: lib.ID, ParentRef: parentItem.Ref, Levels: targetLevels, Cursor: cursor,
		Limit: limit, Policy: policy, ViewerID: core.CatalogViewerID(ctx),
		NoTotal: q.ChildScanLimit > 0, Sort: childBrowseSort(rec, lib, q),
	}
	if exact {
		listing.ParentRef, listing.Levels, listing.Limit = parentItem.Ref, targetLevels, limit
		listing.Policy, listing.Sort = policy, query.Sort
		query = listing
	}
	if !recursive || !hasGrandchildLevels(rec.Decl, parentItem.Level) || (filtering && allDirect) {
		page, err := c.items.Browse(ctx, query)
		if err != nil {
			return experience.PluginBrowsePage{}, err
		}
		if cursor == "" && !filtering && (exact && page.Total == 0 || !exact && len(page.Items) == 0) {
			return c.readChildParts(ctx, rec, lib, parentItem, q, cursor, limit)
		}
		return c.projectChildPage(ctx, rec, lib, page), nil
	}
	if exact {
		kindMedia := ResolveKindMediaClass(rec.Decl, lib.Present)
		parentMedia := rec.Decl.EffectiveLevelMedia(parentItem.Level, kindMedia)
		var media, containers []string
		for _, level := range rec.Decl.Levels {
			if !filtering && rec.Decl.EffectiveLevelMedia(level.Key, kindMedia) != parentMedia {
				continue
			}
			media = append(media, level.Key)
			if rec.Decl.HasChildLevels(level.Key) {
				containers = append(containers, level.Key)
			}
		}
		page, err := c.items.DescendantPage(ctx, query, media, containers, len(rec.Decl.Levels)+1, kindMedia == core.MediaClassMusic)
		if err != nil {
			return experience.PluginBrowsePage{}, err
		}
		return c.projectChildPage(ctx, rec, lib, page), nil
	}
	page, err := c.readRecursiveChildren(ctx, rec, lib, parentItem, q, query, targetLevelSet)
	if err != nil {
		return experience.PluginBrowsePage{}, err
	}
	if cursor == "" && page.Total == 0 && page.NextCursor == "" && !filtering {
		return c.readChildParts(ctx, rec, lib, parentItem, q, cursor, limit)
	}
	return c.projectChildPage(ctx, rec, lib, page), nil
}

func childBrowseSort(rec pluginitems.KindRecord, lib core.Library, q frontend.ItemQuery) string {
	switch {
	case q.Sort.IsLastViewed():
		return mapBrowseSort(core.SortLastViewed, q.Desc)
	case q.Sort == core.SortUpdated:
		return mapBrowseSort(q.Sort, q.Desc)
	default:
		return kindBrowseSort(rec, lib, core.SortIndex, q.Sort == core.SortIndex && q.Desc)
	}
}

func kindBrowseSort(rec pluginitems.KindRecord, lib core.Library, sort core.SortOrder, desc bool) string {
	if sort == core.SortIndex && ResolveKindMediaClass(rec.Decl, lib.Present) == core.MediaClassMusic {
		if desc {
			return "track_order:desc"
		}
		return "track_order:asc"
	}
	return mapBrowseSort(sort, desc)
}

func (c *KindCatalog) projectChildPage(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, page pluginitems.BrowsePage) experience.PluginBrowsePage {
	titles := c.projectItems(ctx, rec, lib, page.Items)
	if rec.PluginID == "ether.music" {
		c.rememberBrowseViews(ctx, rec, lib, page.Items, titles)
	}
	return experience.PluginBrowsePage{
		Items: titles, Total: page.Total,
		TotalExact: page.TotalExact, NextCursor: page.NextCursor,
	}
}

// Ancestors implements experience.PluginLibraries, returning ancestors ordered
// from root to immediate parent.
func (c *KindCatalog) Ancestors(ctx context.Context, key core.RatingKey) ([]core.Title, core.Library, error) {
	if c == nil || c.items == nil || c.libs == nil || !key.IsPluginKey() {
		return nil, core.Library{}, core.ErrNotFound
	}
	parentKey, _, chapter := key.PluginChapter()
	if !chapter {
		parentKey, _, _ = key.PluginPart()
	}
	if parentKey != 0 {
		anc, lib, err := c.Ancestors(ctx, parentKey)
		if err != nil {
			return nil, core.Library{}, err
		}
		piv, err := c.Item(core.WithNoContainerExpand(ctx), parentKey)
		if err != nil {
			return nil, core.Library{}, err
		}
		return append(anc, piv.Title), lib, nil
	}
	cur, libID, err := c.items.GetByKey(ctx, key)
	if err != nil {
		if _, parentItem, _, perr := c.items.GetPartByKey(ctx, key); perr == nil {
			anc, lib, aerr := c.Ancestors(ctx, parentItem.Key)
			if aerr != nil {
				return nil, core.Library{}, aerr
			}
			piv, ierr := c.Item(core.WithNoContainerExpand(ctx), parentItem.Key)
			if ierr != nil {
				return nil, core.Library{}, ierr
			}
			return append(anc, piv.Title), lib, nil
		}
		return nil, core.Library{}, core.ErrNotFound
	}
	lib, err := c.libs.Get(ctx, libID)
	if err != nil {
		return nil, core.Library{}, core.ErrNotFound
	}
	rec, err := c.items.GetKindByLibrary(ctx, libID)
	if err != nil {
		return nil, core.Library{}, core.ErrNotFound
	}
	var chain []core.KindItem
	for depth := 0; depth < 5 && cur.ParentID != ""; depth++ {
		p, pLibID, err := c.items.GetByExternal(ctx, rec.PluginID, rec.KindKey, cur.ParentID)
		if err != nil || pLibID != libID {
			return nil, core.Library{}, core.ErrNotFound
		}
		chain = append(chain, p)
		cur = p
	}
	slices.Reverse(chain)
	return c.projectItems(ctx, rec, lib, chain), lib, nil
}

// Facets implements experience.PluginLibraries.
func (c *KindCatalog) Facets(ctx context.Context, lib core.Library, facet string) ([]core.FacetValue, error) {
	return c.FacetsAtLevel(ctx, lib, "", facet)
}

// FacetsAtLevel implements experience.PluginLevelFacetLibraries. level may be
// empty (defaults to the kind's root level), an exact declared level key, or a
// protocol item type/role (for example "album", "track", "MusicAlbum", "Audio").
func (c *KindCatalog) FacetsAtLevel(ctx context.Context, lib core.Library, level, facet string) ([]core.FacetValue, error) {
	if c == nil || c.items == nil {
		return nil, nil
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return nil, err
	}
	targetLevel, ok := resolveProtocolLevel(rec.Decl, lib.Present, level)
	if !ok {
		return []core.FacetValue{}, nil
	}
	if facet == "person" {
		policy, err := c.items.DiscoveryPolicy(ctx, lib)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(level) != "" && targetLevel != "" {
			var entries []core.FacetValue
			seen := make(map[int64]bool)
			for _, fd := range rec.Decl.Fields {
				if fd.Type != "people" {
					continue
				}
				page, pErr := c.items.FacetPeople(ctx, pluginitems.FacetPeopleQuery{
					LibraryID: lib.ID,
					Level:     targetLevel,
					Policy:    policy,
					FieldKey:  fd.Key,
					Order:     "name",
					Limit:     500,
				})
				if pErr != nil {
					return nil, pErr
				}
				for _, p := range page.Items {
					if !core.IsPluginPersonID(p.PersonID) || strings.TrimSpace(p.Name) == "" || seen[p.PersonID] {
						continue
					}
					seen[p.PersonID] = true
					keyStr := strconv.FormatInt(p.PersonID, 10)
					entries = append(entries, core.FacetValue{
						ID:    core.FacetID("person", keyStr),
						Key:   keyStr,
						Title: strings.TrimSpace(p.Name),
						Count: p.Count,
					})
				}
			}
			sort.Slice(entries, func(i, j int) bool {
				li, lj := strings.ToLower(entries[i].Title), strings.ToLower(entries[j].Title)
				if li != lj {
					return li < lj
				}
				return entries[i].Key < entries[j].Key
			})
			return entries, nil
		}
		type personEntry struct {
			id   int64
			name string
		}
		var entries []personEntry
		_, _, err = c.items.FindPersonID(ctx, lib.ID, policy, func(pid int64, name string) bool {
			if core.IsPluginPersonID(pid) && strings.TrimSpace(name) != "" {
				entries = append(entries, personEntry{id: pid, name: strings.TrimSpace(name)})
			}
			return false
		})
		if err != nil {
			return nil, err
		}
		sort.Slice(entries, func(i, j int) bool {
			li, lj := strings.ToLower(entries[i].name), strings.ToLower(entries[j].name)
			if li != lj {
				return li < lj
			}
			return entries[i].id < entries[j].id
		})
		out := make([]core.FacetValue, 0, len(entries))
		for _, e := range entries {
			keyStr := strconv.FormatInt(e.id, 10)
			out = append(out, core.FacetValue{
				ID:    core.FacetID("person", keyStr),
				Key:   keyStr,
				Title: e.name,
				Count: 1,
			})
		}
		return out, nil
	}
	fields := resolveFacetFields(rec.Decl, facet)
	if len(fields) == 0 {
		return []core.FacetValue{}, nil
	}
	merged := make(map[string]int)
	discovery, err := c.items.ApplyDiscoveryScope(ctx, lib.ID, nil)
	if err != nil {
		return nil, err
	}
	for _, fieldKey := range fields {
		if discovery.HasPluginDiscoveryScope() {
			buckets, err := c.items.FacetBuckets(ctx, lib.ID, targetLevel, discovery, fieldKey)
			if err != nil {
				return nil, err
			}
			for _, b := range buckets {
				merged[b.ID] += b.Count
			}
			continue
		}
		page, err := c.items.Facets(ctx, lib.ID, targetLevel, fieldKey, 500)
		if err != nil {
			return nil, err
		}
		for _, fc := range page.Values {
			if fc.Value != "" {
				merged[fc.Value] += fc.Count
			}
		}
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]core.FacetValue, 0, len(keys))
	for _, k := range keys {
		out = append(out, core.FacetValue{
			ID:    core.FacetID(facet, k),
			Key:   k,
			Title: k,
			Count: merged[k],
		})
	}
	return out, nil
}

// HasNamedFacet probes one exact value in each declared facet field and level.
func (c *KindCatalog) HasNamedFacet(ctx context.Context, lib core.Library, kind, name string) (bool, error) {
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return false, err
	}
	fields := resolveFacetFields(rec.Decl, kind)
	levels := []string{""}
	for _, level := range rec.Decl.Levels {
		levels = append(levels, level.Key)
	}
	for _, field := range fields {
		for _, level := range levels {
			found, err := c.items.HasFacetValue(ctx, lib.ID, level, field, name)
			if err != nil || found {
				return found, err
			}
		}
	}
	return false, nil
}

// SearchHasMatchingLevels reports whether a published kind can answer the
// requested types. Global search and plugin people search share these level
// rules, so neither needs a candidate read when the type sets do not overlap.
func (c *KindCatalog) SearchHasMatchingLevels(ctx context.Context, lib core.Library, q frontend.ItemQuery) (bool, error) {
	if lib.Source == core.LibraryCollection {
		return true, nil
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return false, err
	}
	_, matched := searchLevelsForQuery(rec.Decl, lib.Present, q)
	return matched, nil
}

// Search implements experience.PluginLibraries: local FTS5/tsvector search plus
// optional bounded live plugin search (§15.4).
func (c *KindCatalog) Search(ctx context.Context, lib core.Library, query string, q frontend.ItemQuery, limit int) ([]core.Title, error) {
	if c == nil || c.items == nil || lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
		return nil, nil
	}
	if lib.Source == core.LibraryCollection {
		q.Offset, q.NoTotal = 0, true
		page, err := c.SearchCollectionPage(ctx, lib, query, q, "", limit)
		return page.Items, err
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if q.Filter.Person != 0 && !core.IsPluginPersonID(q.Filter.Person) {
		return nil, nil
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return nil, err
	}
	searchLevels, ok := searchLevelsForQuery(rec.Decl, lib.Present, q)
	if !ok {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	visCtx := core.WithExplicitSearch(ctx)
	policy, err := c.items.DiscoveryPolicy(visCtx, lib)
	if err != nil {
		return nil, err
	}
	sq := pluginitems.SearchQuery{
		NoTotal:   true,
		Policy:    policy,
		LibraryID: rec.LibraryID,
		ViewerID:  core.CatalogViewerID(ctx),
		Query:     query,
		Levels:    searchLevels,
		PersonID:  q.Filter.Person,
		Facets:    mapFilterToFacets(rec.Decl, q.Filter),
		Limit:     min(limit, pluginitems.MaxBrowseLimit),
	}
	if len(q.Filter.TabRules) > 0 || q.Filter.TabFallback != "" {
		tp, tpErr := c.items.CompilePolicy(visCtx, rec.LibraryID, q.Filter.TabRules, q.Filter.TabFallback)
		if tpErr != nil {
			return nil, tpErr
		}
		sq.TabPolicy = tp.ForSearch()
	}
	localPage, err := c.items.Search(ctx, sq)
	if err != nil {
		return nil, err
	}
	combined := localPage.Items
	var namedKey core.RatingKey
	var discography map[core.RatingKey]bool
	if rec.Decl.Browse.LiveSearch && c.mgr != nil && c.IsPluginLibraryActive(ctx, lib) {
		c.collectPluginSearchOffer(ctx, rec, lib, q, sq)
		combined = c.mergeLiveSearch(ctx, rec, sq, combined)
		// A search that names an artist (or any container the kind expands on
		// open) gets that container's whole discography, not only what the
		// search itself happened to store: the same expansion its page runs.
		combined, namedKey, discography = c.storedNamedDiscography(ctx, rec, lib, query, combined)
	}
	return c.projectSearchHits(ctx, rec, lib, sq, q, combined, namedKey, discography)
}

func (c *KindCatalog) collectPluginSearchOffer(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, q frontend.ItemQuery, plan pluginitems.SearchQuery) {
	if !core.WantsSearchOffers(ctx) || core.IsShortSearch(plan.Query) {
		return
	}
	plan.Limit = frontend.TypeAheadMaxCards
	core.CollectSearchOffer(ctx, core.SearchOffer{
		ID: "plugin:" + string(lib.Key), Kind: "plugin", Label: "More from " + lib.Name, Library: lib.ID,
		Find: func(work context.Context) ([]core.Title, error) {
			items := c.mergeLiveSearch(work, rec, plan, nil)
			return c.projectSearchHits(work, rec, lib, plan, q, items, 0, nil)
		},
	})
}

// mergeLiveSearch keeps the local order, replaces duplicate payloads with
// current rows and appends remote-only matches in plugin order. Remote refs
// have already matched the plugin's query, so apply the other SQL constraints
// without requiring them to also match the local text index.
func (c *KindCatalog) mergeLiveSearch(ctx context.Context, rec pluginitems.KindRecord, sq pluginitems.SearchQuery, local []core.KindItem) []core.KindItem {
	refs := c.runLiveSearch(ctx, rec, sq)
	if len(refs) == 0 {
		return local
	}
	policy, err := c.items.ApplyDiscoveryScope(ctx, sq.LibraryID, sq.Policy)
	if err != nil {
		return local
	}
	page, err := c.items.Browse(core.WithExplicitSearch(ctx), pluginitems.BrowseQuery{
		NoTotal: true, AnyLevel: true, LibraryID: sq.LibraryID, ViewerID: sq.ViewerID,
		MemberRefs: refs, Levels: sq.Levels, PersonID: sq.PersonID, Facets: sq.Facets,
		Policy: policy, TabPolicy: sq.TabPolicy, Limit: len(refs),
	})
	if err != nil {
		return local
	}
	fresh := make(map[core.ItemRef]core.KindItem, len(refs))
	for _, ref := range refs {
		fresh[ref] = core.KindItem{}
	}
	for _, item := range page.Items {
		fresh[item.Ref] = item
	}
	merged := make([]core.KindItem, 0, len(local)+len(page.Items))
	for _, item := range local {
		if updated, found := fresh[item.Ref]; found {
			delete(fresh, item.Ref)
			item = updated
		}
		if item.Key != 0 {
			merged = append(merged, item)
		}
	}
	for _, ref := range refs {
		if item := fresh[ref]; item.Key != 0 {
			merged = append(merged, item)
			delete(fresh, ref)
		}
	}
	return merged
}

func (c *KindCatalog) projectSearchHits(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, plan pluginitems.SearchQuery, q frontend.ItemQuery, combined []core.KindItem, namedKey core.RatingKey, discography map[core.RatingKey]bool) ([]core.Title, error) {
	// The indexed search and the bounded live-ref browse both enforce
	// policy in their own reads. Only the separately expanded children
	// from a named container need another policy check.
	var expanded []core.ItemRef
	for _, it := range combined {
		if discography[it.Key] {
			expanded = append(expanded, it.Ref)
		}
	}
	var visible map[core.ItemRef]bool
	if len(expanded) > 0 {
		var err error
		visible, err = c.items.FilterDiscoveredRefs(core.WithExplicitSearch(ctx), lib, expanded)
		if err != nil {
			return nil, err
		}
	}
	allowed := combined[:0]
	for _, it := range combined {
		if (!discography[it.Key] || visible[it.Ref]) && (len(plan.Levels) == 0 || slices.Contains(plan.Levels, it.Level)) {
			allowed = append(allowed, it)
		}
	}
	projected := c.projectItems(ctx, rec, lib, allowed)
	if flatAudioQuery(rec.Decl, lib.Present, q) {
		for i, item := range allowed {
			if item.Playable && item.Unavailable == nil {
				projected[i] = flatAlbumIncarnation(projected[i])
			}
		}
	}
	namedScore := 0.0
	for i := range projected {
		projected[i].SearchScore = scorePluginSearchHit(projected[i], allowed[i], plan.Query)
		if projected[i].Key == namedKey {
			namedScore = projected[i].SearchScore
		}
	}
	// The named artist's discography ranks right after the artist, ahead of
	// tracks that merely mention the name.
	if namedScore > 0 {
		for i := range projected {
			if discography[projected[i].Key] {
				projected[i].SearchScore = max(projected[i].SearchScore, namedScore*0.98)
			}
		}
	}
	sort.SliceStable(projected, func(i, j int) bool {
		if projected[i].SearchScore != projected[j].SearchScore {
			return projected[i].SearchScore > projected[j].SearchScore
		}
		if projected[i].Popularity != projected[j].Popularity {
			return projected[i].Popularity > projected[j].Popularity
		}
		return projected[i].Key < projected[j].Key
	})
	return projected[:min(len(projected), plan.Limit)], nil
}

// SearchPeople implements experience.PluginPeopleLibraries.
func (c *KindCatalog) SearchPeople(ctx context.Context, lib core.Library, query string, q frontend.ItemQuery, personLimit, itemLimit int) ([]experience.PluginPersonMatch, error) {
	if c == nil || c.items == nil {
		return nil, nil
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return nil, err
	}
	allowedLevels, ok := searchLevelsForQuery(rec.Decl, lib.Present, q)
	if !ok {
		return nil, nil
	}
	policy, err := c.items.DiscoveryPolicy(core.WithExplicitSearch(ctx), lib)
	if err != nil {
		return nil, err
	}
	if itemLimit <= 0 {
		itemLimit = 25
	}
	matches, err := c.items.SearchPeople(ctx, lib.ID, policy, query, personLimit, itemLimit)
	if err != nil || len(matches) == 0 {
		return nil, nil
	}
	out := make([]experience.PluginPersonMatch, 0, len(matches))
	for _, m := range matches {
		titles := c.projectItems(ctx, rec, lib, m.Items)
		if len(allowedLevels) > 0 {
			filtered := titles[:0]
			for _, t := range titles {
				if slices.Contains(allowedLevels, t.KindLevel) {
					filtered = append(filtered, t)
				}
			}
			titles = filtered
		}
		if len(titles) == 0 {
			continue
		}
		out = append(out, experience.PluginPersonMatch{
			PersonID:    m.ID,
			Name:        m.Name,
			CreditCount: m.CreditCount,
			ArtworkItem: m.SampleItem.Key,
			HasThumb:    m.Thumb != "",
			Roles:       m.Roles,
			Titles:      titles,
		})
	}
	return out, nil
}

// PersonByID implements experience.PluginPeopleLibraries.
func (c *KindCatalog) PersonByID(ctx context.Context, lib core.Library, personID int64, itemLimit int) (experience.PluginPersonMatch, bool, error) {
	if c == nil || c.items == nil || !core.IsPluginPersonID(personID) {
		return experience.PluginPersonMatch{}, false, nil
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return experience.PluginPersonMatch{}, false, nil
	}
	policy, err := c.items.DiscoveryPolicy(core.WithExplicitSearch(ctx), lib)
	if err != nil {
		return experience.PluginPersonMatch{}, false, err
	}
	if itemLimit <= 0 {
		itemLimit = 50
	}
	m, ok, err := c.items.PersonByID(ctx, lib.ID, policy, personID, itemLimit)
	if err != nil || !ok {
		return experience.PluginPersonMatch{}, false, err
	}
	titles := c.projectItems(ctx, rec, lib, m.Items)
	return experience.PluginPersonMatch{
		PersonID:    m.ID,
		Name:        m.Name,
		CreditCount: m.CreditCount,
		ArtworkItem: m.SampleItem.Key,
		HasThumb:    m.Thumb != "",
		Roles:       m.Roles,
		Titles:      titles,
	}, true, nil
}

// FindPersonID implements experience.PluginPeopleLibraries.
func (c *KindCatalog) FindPersonID(ctx context.Context, lib core.Library, match func(personID int64, name string) bool) (int64, bool, error) {
	if c == nil || c.items == nil || match == nil {
		return 0, false, nil
	}
	policy, err := c.items.DiscoveryPolicy(core.WithExplicitSearch(ctx), lib)
	if err != nil {
		return 0, false, err
	}
	return c.items.FindPersonID(ctx, lib.ID, policy, match)
}

// MemberOf implements experience.PluginLibraries for a collection
// library: it reports whether key is a shared member of the collection,
// one indexed read on collections_members, never a walk.
func (c *KindCatalog) MemberOf(ctx context.Context, lib core.Library, key core.RatingKey) (bool, error) {
	if c == nil || c.libs == nil || key == 0 {
		return false, nil
	}
	if c.titleInLibrary != nil {
		memoKey := fmt.Sprintf("plugin-library-member:%p:%d:%v:%d:%s:%t:%d", c, lib.ID, lib.UpdatedAt, core.CatalogViewerID(ctx), core.LiveApp(ctx), core.DiscoveryRulesWaived(ctx), key)
		return reqmemo.Do(ctx, memoKey, func() (bool, error) {
			return c.titleInLibrary(ctx, lib, key)
		})
	}
	ok, err := c.libs.SourceMember(ctx, lib, key)
	if err != nil || !ok {
		return ok, err
	}
	if lib.Source == core.LibraryCollection {
		return c.libs.CollectionMember(ctx, lib.CollectionID, key)
	}
	return len(lib.Rules) == 0 && lib.VisibilityDefault != "hide", nil
}

// MembersOf is MemberOf for a batch of keys in one set-based query.
func (c *KindCatalog) MembersOf(ctx context.Context, lib core.Library, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	if c == nil || c.libs == nil || len(keys) == 0 {
		return nil, nil
	}
	var lookup []core.RatingKey
	for i, k := range keys {
		if parent, _, ok := k.PluginChapter(); ok {
			if lookup == nil {
				lookup = slices.Clone(keys)
			}
			lookup[i] = parent
		}
	}
	hasChapters := lookup != nil
	if !hasChapters {
		lookup = keys
	}
	if c.titlesInLibrary != nil {
		members, err := c.titlesInLibrary(ctx, lib, lookup)
		if err != nil || !hasChapters {
			return members, err
		}
		out := make(map[core.RatingKey]bool, len(keys))
		for i, k := range keys {
			if members[lookup[i]] {
				out[k] = true
			}
		}
		return out, nil
	}
	out := make(map[core.RatingKey]bool, len(keys))
	for i, k := range keys {
		ok, err := c.MemberOf(ctx, lib, lookup[i])
		if err != nil {
			return nil, err
		}
		if ok {
			out[k] = true
		}
	}
	return out, nil
}

func (c *KindCatalog) runLiveSearch(ctx context.Context, rec pluginitems.KindRecord, plan pluginitems.SearchQuery) []core.ItemRef {
	// A one- or two-letter prefix answers from the local index only: a
	// remote lookup per keystroke is work the next keystroke throws away.
	if core.IsShortSearch(plan.Query) || core.SearchLocalOnly(ctx) {
		return nil
	}
	superseded := core.SearchSuperseded(ctx)
	if superseded == nil && core.SearchOfferWork(ctx) {
		superseded = ctx.Done()
	}
	select {
	case <-superseded:
		// The viewer already typed on: start nothing for this query.
		return nil
	default:
	}
	generation, available := c.mgr.RuntimeGeneration(rec.PluginID)
	if !available {
		return nil
	}
	sfKey := liveSearchKey{
		pluginID: rec.PluginID, kindKey: rec.KindKey, generation: generation,
		query: strings.ToLower(plan.Query), limit: plan.Limit, viewerID: plan.ViewerID,
	}
	if len(plan.Levels) == 1 {
		sfKey.level = plan.Levels[0]
	}
	aiSearch := c.mgr.AISearchGranted(ctx, rec.PluginID)
	offerWork := core.SearchOfferWork(ctx)
	pending := core.SearchPendingFrom(ctx)
	detached := pending != nil || core.LocalResponse(ctx) || aiSearch && !offerWork
	currentRefs := func(refs []core.ItemRef) []core.ItemRef {
		if !c.liveSearchCurrent(sfKey) {
			return nil
		}
		return refs
	}

	c.liveMu.Lock()
	if m, ok := c.liveMemo[sfKey]; ok {
		if time.Since(m.at) < m.ttl {
			c.liveMu.Unlock()
			return currentRefs(m.refs)
		}
		delete(c.liveMemo, sfKey)
	}
	call, inflight := c.liveCalls[sfKey]
	if !inflight {
		sem := c.liveSems[rec.PluginID]
		if sem == nil {
			sem = make(chan struct{}, maxLiveSearchPerPlugin)
			c.liveSems[rec.PluginID] = sem
		}
		if detached {
			select {
			case sem <- struct{}{}:
			default:
				c.liveMu.Unlock()
				return nil
			}
		}
		bgWait := liveSearchBackgroundWait
		if aiSearch {
			bgWait = plugins.AISearchRouteDeadline
		}
		parent, done, admitted := c.background.Enter(c.syncCtx)
		if !admitted {
			if detached {
				<-sem
			}
			c.liveMu.Unlock()
			return nil
		}
		callCtx, cancel := context.WithTimeout(parent, bgWait)
		call = &liveSearchCall{done: make(chan struct{}), running: make(chan struct{}), started: time.Now(), ctx: callCtx, cancel: cancel}
		c.liveCalls[sfKey] = call
		if detached {
			close(call.running)
		}
		go func() {
			defer done()
			c.execLiveSearch(sfKey, sem, plan.Query, call, detached)
		}()
	}
	if superseded == nil {
		call.pinned = true
	} else {
		call.wants++
	}
	c.liveMu.Unlock()
	if superseded != nil {
		go c.releaseLiveSearchWant(sfKey, call, superseded)
	}

	// A search that must not wait (core.WithSearchPending) answers from the
	// local store; the call finishes in the background, stores what it found
	// and memoizes it, so asking again returns it at once.
	if detached {
		select {
		case <-call.done:
			return currentRefs(call.refs)
		default:
			select {
			case <-call.running:
				if time.Since(call.started) < liveSearchPendingWindow {
					if aiSearch {
						// Detached so it never blocks a client: nothing waits on it.
						pending.Mark()
					} else {
						pending.MarkLive(call.done, call.started, superseded)
					}
				}
			default:
			}
			return nil
		}
	}

	budget := c.liveSearchTimeout
	if offerWork {
		budget = liveSearchBackgroundWait
		if aiSearch {
			budget = plugins.MaxAISearchTimeout
		}
	}
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < budget {
			budget = rem
		}
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()

	select {
	case <-call.done:
		return currentRefs(call.refs)
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return nil
	}
}

// releaseLiveSearchWant drops a search's interest in call once a newer
// search from the same viewer and client superseded it. The last interest
// gone cancels the call, queued or running, unless a search that cannot be
// superseded also wants it: a shared lookup still wanted keeps running.
func (c *KindCatalog) releaseLiveSearchWant(sfKey liveSearchKey, call *liveSearchCall, superseded <-chan struct{}) {
	select {
	case <-call.done:
		return
	case <-superseded:
	}
	c.liveMu.Lock()
	call.wants--
	drop := call.wants <= 0 && !call.pinned && !call.dropped
	if drop {
		call.dropped = true
		// A later search for the same words starts a fresh call.
		if c.liveCalls[sfKey] == call {
			delete(c.liveCalls, sfKey)
		}
	}
	c.liveMu.Unlock()
	if drop {
		call.cancel()
	}
}

func (c *KindCatalog) liveSearchCurrent(key liveSearchKey) bool {
	generation, available := c.mgr.RuntimeGeneration(key.pluginID)
	return available && generation == key.generation
}

func (c *KindCatalog) execLiveSearch(sfKey liveSearchKey, sem chan struct{}, query string, call *liveSearchCall, admitted bool) {
	defer func() {
		defer close(call.done)
		c.liveMu.Lock()
		defer c.liveMu.Unlock()
		if c.liveCalls[sfKey] != call {
			return
		}
		delete(c.liveCalls, sfKey)
		if !c.liveSearchCurrent(sfKey) {
			return
		}
		switch {
		case call.ok:
			c.rememberLiveSearch(sfKey, call.refs, liveSearchMemoTTL)
		case call.dropped:
			// Dropped before the plugin answered: no failure to remember,
			// so the same words typed again ask the plugin afresh.
		default:
			c.rememberLiveSearch(sfKey, nil, liveSearchFailTTL)
		}
	}()

	bgCtx, cancel := call.ctx, call.cancel
	defer cancel()
	if sfKey.viewerID > 0 {
		bgCtx = plugins.WithViewer(bgCtx, sfKey.viewerID)
	}

	if !admitted {
		select {
		case sem <- struct{}{}:
			close(call.running)
		case <-bgCtx.Done():
			return
		}
	}
	defer func() { <-sem }()
	if !c.liveSearchCurrent(sfKey) {
		return
	}

	body, err := json.Marshal(core.KindBrowseRequest{Query: query, Limit: sfKey.limit, Level: sfKey.level})
	if err != nil {
		return
	}
	resp, err := c.mgr.Call(bgCtx, sfKey.pluginID, plugins.Request{
		Method: "POST",
		Path:   "/ether/v1/kinds/" + sfKey.kindKey + "/search",
		Body:   body,
	})
	if err != nil || resp.Status != 200 || len(resp.Body) == 0 || !c.liveSearchCurrent(sfKey) {
		return
	}
	var page core.KindPage
	if err := json.Unmarshal(resp.Body, &page); err != nil {
		return
	}
	items := page.Items[:min(len(page.Items), sfKey.limit, pluginitems.MaxBrowseLimit)]
	if len(items) > 0 {
		if !c.liveSearchCurrent(sfKey) || bgCtx.Err() != nil {
			return
		}
		stored, err := c.items.LiveSearchItemsStored(bgCtx, sfKey.pluginID, sfKey.kindKey, items)
		if err != nil {
			c.log.Debug("live search validation failed", "plugin", sfKey.pluginID, "kind", sfKey.kindKey, "err", err)
			return
		}
		if !stored {
			if _, err := c.items.UpsertPinnedItems(bgCtx, sfKey.pluginID, sfKey.kindKey, items); err != nil {
				c.log.Debug("live search upsert failed", "plugin", sfKey.pluginID, "kind", sfKey.kindKey, "err", err)
				return
			}
		}
		call.refs = make([]core.ItemRef, 0, len(items))
		for _, item := range items {
			call.refs = append(call.refs, core.NewItemRef(sfKey.pluginID, sfKey.kindKey, item.ID))
		}
	}
	call.ok = true
}

// rememberLiveSearch memoizes a finished live search; c.liveMu is held.
func (c *KindCatalog) rememberLiveSearch(sfKey liveSearchKey, refs []core.ItemRef, ttl time.Duration) {
	now := time.Now()
	if len(c.liveMemo) >= liveSearchMemoMax {
		oldestKey, oldest := liveSearchKey{}, now
		for k, m := range c.liveMemo {
			if now.Sub(m.at) >= m.ttl {
				delete(c.liveMemo, k)
				continue
			}
			if m.at.Before(oldest) {
				oldestKey, oldest = k, m.at
			}
		}
		if len(c.liveMemo) >= liveSearchMemoMax && oldestKey != (liveSearchKey{}) {
			delete(c.liveMemo, oldestKey)
		}
	}
	c.liveMemo[sfKey] = liveSearchMemo{refs: refs, at: now, ttl: ttl}
}

func (c *KindCatalog) projectItems(ctx context.Context, rec pluginitems.KindRecord, lib core.Library, items []core.KindItem) []core.Title {
	if len(items) == 0 {
		return []core.Title{}
	}
	var resolveText pluginitems.TextResolver
	if c != nil && c.mgr != nil {
		resolveText = c.mgr.ResolveTextFunc(ctx, rec.PluginID, "")
	}
	type cachedParent struct {
		title    core.Title
		parentID string
		ok       bool
	}
	itemCache := make(map[string]cachedParent)
	cacheParent := func(parent core.KindItem) {
		title := pluginitems.ProjectWithText(parent, rec.Decl, lib.Present, resolveText, lib.CardShape)
		title.LibraryID = lib.ID
		scopeTitleMediaParents(&title, lib.ID)
		if title.ContentRating == "" {
			title.ContentRating = pluginitems.ItemContentRating(parent.Fields)
		}
		itemCache[parent.ID] = cachedParent{title: title, parentID: parent.ParentID, ok: true}
	}
	var parentIDs []string
	parentWanted := make(map[string]bool)
	for _, item := range items {
		if item.ParentID != "" && !parentWanted[item.ParentID] {
			parentIDs = append(parentIDs, item.ParentID)
			parentWanted[item.ParentID] = true
		}
	}
	if lib.Source == core.LibraryPlugin {
		for _, item := range items {
			if parentWanted[item.ID] {
				cacheParent(item)
			}
		}
	}

	for depth := 0; depth < 4 && len(parentIDs) > 0; depth++ {
		var refs []core.ItemRef
		for _, id := range parentIDs {
			if _, loaded := itemCache[id]; !loaded {
				refs = append(refs, core.NewItemRef(rec.PluginID, rec.KindKey, id))
				itemCache[id] = cachedParent{}
			}
		}
		parentIDs = nil
		loaded, err := c.items.GetByRefs(ctx, refs)
		if err != nil {
			break
		}
		for _, entry := range loaded {
			if entry.LibraryID != lib.ID {
				continue
			}
			parent := entry.Item
			cacheParent(parent)
			if parent.ParentID != "" {
				parentIDs = append(parentIDs, parent.ParentID)
			}
		}
	}

	// resolveChain returns ancestors ordered nearest-first (up to 4 hops) and
	// the root ancestor title.
	resolveChain := func(parentID string) (parents []core.TitleParent, immediate core.Title, root core.Title, ok bool) {
		curID := parentID
		seen := make(map[string]bool, 4)
		for depth := 0; depth < 4 && curID != ""; depth++ {
			if seen[curID] {
				break
			}
			seen[curID] = true
			entry := itemCache[curID]
			if !entry.ok {
				break
			}
			if depth == 0 {
				immediate = entry.title
			}
			root = entry.title
			ok = true
			role := entry.title.MediaRole
			if role == "" {
				role = core.MediaRoleCollection
			}
			parents = append(parents, core.TitleParent{
				Key: entry.title.Key, Title: entry.title.Title, Role: role,
				Index: entry.title.ItemIndex, IndexDisplay: entry.title.IndexDisplay,
				UpdatedAt: entry.title.UpdatedAt, BackdropPath: entry.title.BackdropPath,
			})
			curID = entry.parentID
		}
		return parents, immediate, root, ok
	}

	flatAlbum := flatPlayableAlbum(rec.Decl, lib.Present)
	music := ResolveKindMediaClass(rec.Decl, lib.Present) == core.MediaClassMusic
	skipListCounts := experience.SkipPluginPlaylistCounts(ctx)
	refs := make([]core.ItemRef, len(items))
	var listRefs []core.ItemRef
	for i, it := range items {
		refs[i] = it.Ref
		if level, _, ok := rec.Decl.Level(it.Level); !skipListCounts && ok && level.Members {
			listRefs = append(listRefs, it.Ref)
		}
	}
	var memberCounts, partCounts map[core.ItemRef]int
	if experience.PluginShelfCandidates(ctx) {
		memberCounts, partCounts, _ = c.items.ShelfItemCounts(ctx, listRefs, refs)
	} else {
		memberCounts, _ = c.items.CountMembersMany(ctx, listRefs)
		partCounts, _ = c.items.CountPartsMany(ctx, refs)
	}
	var parentCounts map[core.ItemRef]pluginitems.ParentCounts
	if len(rec.Decl.Levels) >= 2 {
		containerRefs := make([]core.ItemRef, 0, len(items))
		for _, it := range items {
			if rec.Decl.HasChildLevels(it.Level) {
				containerRefs = append(containerRefs, it.Ref)
			}
		}
		if len(containerRefs) > 0 {
			parentCounts, _ = c.items.ParentCountsMany(ctx, lib.ID, containerRefs)
		}
	}
	out := make([]core.Title, len(items))
	for i, it := range items {
		t := pluginitems.ProjectWithText(it, rec.Decl, lib.Present, resolveText, lib.CardShape)
		t.LibraryID = lib.ID
		scopeTitleMediaParents(&t, lib.ID)
		if t.OrderedList && !skipListCounts {
			t.ChildCount = memberCounts[it.Ref]
		}
		if len(rec.Decl.Levels) >= 2 && rec.Decl.HasChildLevels(it.Level) {
			// Direct children and per-level counts for tallied parent levels come
			// strictly from plugin_item_parent_tally, ignoring any plugin-supplied
			// item.ChildCount while preserving LeafCount when higher.
			t.ChildCount = 0
			t.ChildCounts = nil
			if pc, ok := parentCounts[it.Ref]; ok {
				t.ChildCount = pc.ChildCount
				if pc.LeafCount > t.LeafCount {
					t.LeafCount = pc.LeafCount
				}
				if len(pc.ByLevel) > 0 {
					counts := make(map[string]int, len(pc.ByLevel))
					for childLevel, n := range pc.ByLevel {
						if n <= 0 {
							continue
						}
						key := childLevel
						if clv, _, ok := rec.Decl.Level(childLevel); ok && strings.TrimSpace(clv.Role) != "" {
							key = strings.TrimSpace(clv.Role)
						}
						counts[key] += n
					}
					if len(counts) > 0 {
						t.ChildCounts = counts
					}
				}
			}
		}
		if (t.MediaClass == core.MediaClassAudiobook || t.MediaClass == core.MediaClassPodcast) && it.Playable && it.Unavailable == nil && partCounts[it.Ref] <= 1 && len(core.ExtractKindItemPartsFromItem(it)) <= 1 {
			if chapters := core.ExtractKindItemChaptersFromItem(it); len(chapters) > 0 {
				t.Audio = &core.TitleAudio{Chapters: chapters}
			}
		}
		if nParts := partCounts[it.Ref]; nParts > 1 && t.ChildCount == 0 {
			t.ChildCount = nParts
			if t.LeafCount == 0 {
				t.LeafCount = nParts
			}
		} else if len(core.ExtractKindItemPartsFromItem(it)) > 1 && t.ChildCount == 0 {
			nParts := len(core.ExtractKindItemPartsFromItem(it))
			t.ChildCount = nParts
			if t.LeafCount == 0 {
				t.LeafCount = nParts
			}
		}
		if flatAlbum && it.Playable && it.Unavailable == nil {
			// The album lists its one synthetic playable child.
			if t.ChildCount == 0 {
				t.ChildCount = 1
			}
			if t.LeafCount == 0 {
				t.LeafCount = 1
			}
		}
		if parts := syntheticAudiobookParts(it, t); len(parts) > 1 {
			if t.ChildCount == 0 {
				t.ChildCount = len(parts)
			}
			if t.LeafCount == 0 {
				t.LeafCount = len(parts)
			}
			if t.Runtime == 0 {
				var sum time.Duration
				for _, p := range parts {
					if p.DurationSec > 0 {
						sum += time.Duration(p.DurationSec * float64(time.Second))
					}
				}
				if sum > 0 {
					t.Runtime = sum
				}
			}
		}
		if it.ParentID != "" {
			if parents, parent, root, ok := resolveChain(it.ParentID); ok {
				t.ParentKey = parent.Key
				t.ParentTitle = parent.Title
				hasSeries := false
				for _, p := range parents {
					if p.Role == core.MediaRoleSeries {
						hasSeries = true
						break
					}
				}
				if !hasSeries && len(t.MediaParents) > 0 {
					merged := make([]core.TitleParent, 0, len(parents)+len(t.MediaParents))
					merged = append(merged, parents...)
					merged = append(merged, t.MediaParents...)
					t.MediaParents = merged
				} else {
					t.MediaParents = parents
				}
				if t.Type == core.TypeSeason || t.Type == core.TypeEpisode {
					t.ShowKey = root.Key
					t.ShowTitle = root.Title
					t.ShowYear = root.Year
				}
				// An episode under a season container takes that season's
				// number and name, so apps do not label it "Season 0".
				if _, track := t.MusicTrack(); !track && t.Type == core.TypeEpisode && parent.Type == core.TypeSeason && parent.Key != root.Key {
					if t.Season == 0 {
						t.Season = parent.Season
					}
					if t.SeasonTitle == "" {
						t.SeasonTitle = parent.Title
					}
				}
			}
			// Parts may omit the author when the credit belongs to the book.
			// Reuse the loaded ancestry so the same credit is available at playback.
			if part, ok := t.AudiobookPart(); ok && part.Author == "" {
				for id, depth := it.ParentID, 0; id != "" && depth < 4; depth++ {
					entry := itemCache[id]
					if credit, ok := entry.title.AuthorCredit(); ok {
						t.MediaCredits = append(t.MediaCredits, credit)
						break
					}
					id = entry.parentID
				}
			}
		}
		if music {
			t.TrackOrder = it.TrackOrder
		}
		dedupeMediaFacts(&t)
		out[i] = t
	}
	return out
}

func scopeTitleMediaParents(t *core.Title, libID core.LibraryID) {
	if t == nil || libID <= 0 || len(t.MediaParents) == 0 {
		return
	}
	prefix := "facet:" + strconv.FormatInt(int64(libID), 10) + ":"
	for i := range t.MediaParents {
		fid := t.MediaParents[i].FacetID
		if !strings.HasPrefix(fid, "facet:") {
			continue
		}
		rest := strings.TrimPrefix(fid, "facet:")
		first, after, ok := strings.Cut(rest, ":")
		if !ok || first == "" || after == "" {
			continue
		}
		// Already library-scoped if the first segment after "facet:" is a positive integer.
		if n, err := strconv.ParseInt(first, 10, 64); err == nil && n > 0 && strconv.FormatInt(n, 10) == first {
			continue
		}
		t.MediaParents[i].FacetID = prefix + rest
	}
}

func dedupeMediaFacts(t *core.Title) {
	if t == nil || len(t.MediaFacts) == 0 {
		return
	}
	blocked := make(map[string]bool, 4+len(t.MediaParents)+len(t.MediaCredits))
	add := func(s string) {
		if n := strings.ToLower(strings.TrimSpace(s)); n != "" {
			blocked[n] = true
		}
	}
	add(t.Title)
	add(t.ParentTitle)
	add(t.ShowTitle)
	for _, p := range t.MediaParents {
		add(p.Title)
	}
	for _, c := range t.MediaCredits {
		add(c.Name)
	}
	kept := t.MediaFacts[:0]
	for _, f := range t.MediaFacts {
		if blocked[strings.ToLower(strings.TrimSpace(f.Value))] {
			continue
		}
		kept = append(kept, f)
	}
	if len(kept) == 0 {
		t.MediaFacts = nil
	} else {
		t.MediaFacts = kept
	}
}

func syntheticAudiobookParts(item core.KindItem, title core.Title) []core.KindItemPart {
	if !item.Playable || item.Unavailable != nil {
		return nil
	}
	if title.MediaClass != core.MediaClassAudiobook && title.MediaClass != core.MediaClassPodcast && title.MediaRole != core.MediaRoleAudiobook {
		return nil
	}
	parts := core.ExtractKindItemPartsFromItem(item)
	if len(parts) <= 1 {
		return nil
	}
	return parts
}

func cleanPartTitle(raw string, oneBasedIndex int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fmt.Sprintf("Part %d", oneBasedIndex)
	}
	hasPath := strings.ContainsAny(s, `/\`)
	if hasPath {
		s = filepath.Base(strings.ReplaceAll(s, `\`, "/"))
	}
	ext := strings.ToLower(filepath.Ext(s))
	switch ext {
	case ".mp3", ".m4b", ".m4a", ".aac", ".ogg", ".opus", ".flac", ".wav", ".wma":
		base := strings.TrimSuffix(s, filepath.Ext(s))
		if base = strings.TrimSpace(strings.ReplaceAll(base, "_", " ")); base != "" {
			return base
		}
	}
	return s
}

func extractItemDetailChapters(item core.KindItem, parts []core.KindItemPart) []core.Chapter {
	if declared := core.ExtractKindItemChaptersFromItem(item); len(declared) > 0 {
		return declared
	}
	if len(parts) <= 1 {
		return nil
	}
	hasDuration := false
	for _, p := range parts {
		if p.DurationSec > 0 {
			hasDuration = true
			break
		}
	}
	if !hasDuration {
		return nil
	}
	out := make([]core.Chapter, 0, len(parts))
	var cursor time.Duration
	for i, p := range parts {
		dur := time.Duration(p.DurationSec * float64(time.Second))
		if dur < 0 {
			dur = 0
		}
		out = append(out, core.Chapter{
			ID:    int64(i),
			Title: cleanPartTitle(p.Name, i+1),
			Start: cursor,
			End:   cursor + dur,
		})
		cursor += dur
	}
	return out
}

func buildSyntheticPartTitle(parent core.Title, part core.KindItemPart) (core.Title, bool) {
	partKey, ok := core.PluginPartKey(parent.Key, part.Index)
	if !ok {
		return core.Title{}, false
	}
	parentRole := parent.MediaRole
	if parentRole == "" {
		parentRole = core.MediaRoleAudiobook
	}
	parents := make([]core.TitleParent, 0, 1+len(parent.MediaParents))
	parents = append(parents, core.TitleParent{
		Key:   parent.Key,
		Title: parent.Title,
		Role:  parentRole,
	})
	parents = append(parents, parent.MediaParents...)

	title := cleanPartTitle(part.Name, part.Index+1)
	var dur time.Duration
	if part.DurationSec > 0 {
		dur = time.Duration(part.DurationSec * float64(time.Second))
	}
	return core.Title{
		Key:               partKey,
		Type:              core.TypeEpisode,
		LibraryID:         parent.LibraryID,
		ItemIndex:         part.Index + 1,
		PluginAddedAt:     parent.PluginAddedAt,
		UpdatedAt:         parent.UpdatedAt,
		LandscapeCard:     parent.LandscapeCard,
		DateDisplay:       parent.DateDisplay,
		MBItemType:        "Audio",
		ParentKey:         parent.Key,
		ParentTitle:       parent.Title,
		ShowKey:           parent.Key,
		ShowTitle:         parent.Title,
		ShowYear:          parent.Year,
		Season:            1,
		Episode:           part.Index + 1,
		Title:             title,
		SortTitle:         fmt.Sprintf("%05d %s", part.Index+1, strings.ToLower(title)),
		Year:              parent.Year,
		Released:          parent.Released,
		Runtime:           dur,
		ContentRating:     parent.ContentRating,
		EnforcementRating: parent.EnforcementRating,
		Adult:             parent.Adult,
		Genres:            append([]string(nil), parent.Genres...),
		PosterPath:        parent.PosterPath,
		BackdropPath:      parent.BackdropPath,
		MediaClass:        parent.MediaClass,
		MediaRole:         core.MediaRolePart,
		MediaParents:      parents,
		MediaCredits:      append([]core.MediaCredit(nil), parent.MediaCredits...),
		KindAllowStereo:   parent.KindAllowStereo,
	}, true
}

func itemFieldString(fields map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		raw, ok := fields[k]
		if !ok || len(raw) == 0 {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if s = strings.TrimSpace(s); s != "" {
				return s
			}
		}
	}
	return ""
}

// releaseTypeRank orders music releases for artist pages and search tie-breaking:
// album (0) > EP (1) > single (2) > compilation/live (3) > remix/b-side (4) > other (5).
func releaseTypeRank(it core.KindItem) int {
	rt := strings.ToLower(itemFieldString(it.Fields, "releaseType", "release_type", "albumType", "album_type", "type"))
	switch rt {
	case "album", "studio", "studio album", "lp":
		return 0
	case "ep":
		return 1
	case "single":
		return 2
	case "compilation", "greatest hits", "anthology", "live", "soundtrack":
		return 3
	case "remix", "remixes", "b-side", "b-sides", "bsides", "instrumental", "karaoke":
		return 4
	}
	titleLow := strings.ToLower(it.Title)
	switch {
	case strings.Contains(titleLow, "remix") || strings.Contains(titleLow, "b-side") || strings.Contains(titleLow, "b side"):
		return 4
	case strings.Contains(titleLow, "greatest hits") || strings.Contains(titleLow, "best of") || strings.Contains(titleLow, "anthology") || strings.Contains(titleLow, "compilation"):
		return 3
	case rt == "":
		return 0
	default:
		return 5
	}
}

func projectImages(art []core.KindArtRef, landscape bool) []frontend.Image {
	if len(art) == 0 {
		return nil
	}
	out := make([]frontend.Image, 0, len(art)+1)
	hasThumb := false
	var backdrop *frontend.Image
	for _, a := range art {
		u := strings.TrimSpace(a.ProjectedPath())
		if u == "" {
			continue
		}
		kind := a.Role
		if kind == "" {
			kind = "poster"
		}
		im := frontend.Image{
			Kind:   kind,
			Path:   u,
			Width:  a.Width,
			Height: a.Height,
		}
		switch kind {
		case frontend.ImageThumb:
			hasThumb = true
		case frontend.ImageBackdrop:
			if backdrop == nil {
				cp := im
				backdrop = &cp
			}
		}
		out = append(out, im)
	}
	if landscape && !hasThumb && backdrop != nil {
		cp := *backdrop
		cp.Kind = frontend.ImageThumb
		out = append(out, cp)
	}
	return out
}

func levelIsPlayable(decl plugins.MediaKindMeta, levelKey string) bool {
	lv, _, ok := decl.Level(levelKey)
	return ok && lv.Playable
}

// ResolveKindMediaClass derives the effective MediaClass for a declared kind
// via the shared presentation resolver (MediaKindMeta.Media, KindLevel.Role,
// presentation metadata, and level shape).
func ResolveKindMediaClass(decl plugins.MediaKindMeta, present core.Presentations) core.MediaClass {
	in := kindPresentationInput(decl)
	in.Present = present
	return libraries.ResolveKindPresentations(in, core.PresentationOverrides{}).MediaClass
}

func shouldSkipItemContinue(decl plugins.MediaKindMeta, present core.Presentations, levelKey string) bool {
	levelClass, levelRole := pluginitems.ResolveMediaClassAndRole(levelKey, decl, present)
	return levelClass == core.MediaClassMusic ||
		(levelRole == core.MediaRoleTrack && levelClass != core.MediaClassAudiobook && levelClass != core.MediaClassPodcast)
}

// SkipResume reports whether playback progress for key must not persist a
// resume offset (music libraries and track-role items). LastViewedAt and
// completion tracking continue normally so history shelves work.
func (c *KindCatalog) SkipResume(ctx context.Context, key core.RatingKey) bool {
	if c == nil || c.items == nil || !key.IsPluginKey() {
		return false
	}
	item, libID, err := c.items.GetByKey(ctx, key)
	if err != nil {
		return false
	}
	rec, err := c.items.GetKindByLibrary(ctx, libID)
	if err != nil {
		return false
	}
	present := rec.Decl.Present
	if c.libs != nil {
		if lib, lErr := c.libs.Get(ctx, libID); lErr == nil {
			present = lib.Present
		}
	}
	return shouldSkipItemContinue(rec.Decl, present, item.Level)
}

func effectiveDeclLevel(decl plugins.MediaKindMeta, level string) (string, bool) {
	level = strings.TrimSpace(level)
	if level == "" {
		if len(decl.Levels) > 0 {
			return decl.Levels[0].Key, true
		}
		return "", true
	}
	if lv, _, ok := decl.Level(level); ok {
		return lv.Key, true
	}
	return "", false
}

func levelMatchesTypeName(lv plugins.KindLevel, idx int, decl plugins.MediaKindMeta, present core.Presentations, projected core.Title, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if lv.Members {
		switch strings.ToLower(name) {
		case "artist", "album", "track":
			return false
		}
	}
	if strings.EqualFold(name, string(projected.Type)) || frontend.MatchesPluginMBType(name, projected.MBItemType) {
		return true
	}
	if lv.Role != "" && strings.EqualFold(name, lv.Role) {
		return true
	}
	isVideoBranch := decl.IsVideoTitleLevel(lv.Key)
	depth := decl.LevelDepth(lv.Key)
	maxNonVideoDepth := 0
	for _, candidate := range decl.Levels {
		if decl.IsVideoTitleLevel(candidate.Key) {
			continue
		}
		if d := decl.LevelDepth(candidate.Key); d > maxNonVideoDepth {
			maxNonVideoDepth = d
		}
	}
	switch strings.ToLower(name) {
	case "series":
		return projected.Type == core.TypeShow
	case "musicartist":
		return projected.MBItemType == "" && core.MediaRole(lv.Role) == core.MediaRoleArtist
	case "musicalbum":
		return projected.MBItemType == "" && core.MediaRole(lv.Role) == core.MediaRoleAlbum
	case "audio":
		return projected.MBItemType == "" && core.MediaRole(lv.Role) == core.MediaRoleTrack
	case "clip":
		return isVideoBranch
	case "artist":
		if isVideoBranch {
			return false
		}
		if strings.EqualFold(projected.MBItemType, "MusicArtist") || core.MediaRole(lv.Role) == core.MediaRoleArtist {
			return true
		}
		return present.Plex != nil && strings.EqualFold(present.Plex.Base, "artist") && depth == 0 && maxNonVideoDepth >= 2
	case "album":
		if isVideoBranch {
			return false
		}
		if strings.EqualFold(projected.MBItemType, "MusicAlbum") || core.MediaRole(lv.Role) == core.MediaRoleAlbum {
			return true
		}
		if present.Plex != nil && strings.EqualFold(present.Plex.Base, "artist") {
			return (maxNonVideoDepth <= 1 && depth == 0) || (maxNonVideoDepth >= 2 && depth == 1)
		}
	case "track":
		if isVideoBranch {
			return false
		}
		if strings.EqualFold(projected.MBItemType, "Audio") || core.MediaRole(lv.Role) == core.MediaRoleTrack {
			return true
		}
		return present.Plex != nil && strings.EqualFold(present.Plex.Base, "artist") && maxNonVideoDepth >= 1 && decl.IsLeafLevel(lv.Key)
	case "photo":
		if isVideoBranch {
			return false
		}
		if strings.EqualFold(projected.MBItemType, "Photo") {
			return true
		}
		return present.Plex != nil && strings.EqualFold(present.Plex.Base, "photo") && decl.IsLeafLevel(lv.Key)
	}
	return false
}

func resolveProtocolLevel(decl plugins.MediaKindMeta, present core.Presentations, raw string) (string, bool) {
	if lv, ok := effectiveDeclLevel(decl, raw); ok {
		return lv, true
	}
	for idx, lv := range decl.Levels {
		projected := pluginitems.Project(core.KindItem{Level: lv.Key}, decl, present)
		if levelMatchesTypeName(lv, idx, decl, present, projected, raw) {
			return lv.Key, true
		}
	}
	return "", false
}

func levelExcludedByQuery(lv plugins.KindLevel, idx int, decl plugins.MediaKindMeta, present core.Presentations, projected core.Title, q frontend.ItemQuery) bool {
	for _, excluded := range q.ExcludedTypes {
		if q.AllowsPluginTypeName(string(excluded), projected.MediaClass) && levelMatchesTypeName(lv, idx, decl, present, projected, string(excluded)) {
			return true
		}
	}
	return false
}

// levelMatchesQueryTypes reports whether a level's projected title answers
// the query's type filter: by its core media type (movie/show/season/episode),
// its declared level role or Plex music/photo type (artist/album/track/photo),
// or the MediaBrowser item type the presentation declares for it
// (MusicAlbum, Audio, Book, …), which clients name in IncludeItemTypes and
// the query carries in UnservedTypes. A level the client excluded by any
// matching name never matches.
func levelMatchesQueryTypes(lv plugins.KindLevel, idx int, decl plugins.MediaKindMeta, present core.Presentations, projected core.Title, q frontend.ItemQuery) bool {
	if levelExcludedByQuery(lv, idx, decl, present, projected, q) {
		return false
	}
	for _, want := range q.Types {
		if q.AllowsPluginTypeName(string(want), projected.MediaClass) && levelMatchesTypeName(lv, idx, decl, present, projected, string(want)) {
			return true
		}
	}
	for _, kind := range q.UnservedTypes {
		if q.AllowsPluginTypeName(kind, projected.MediaClass) && levelMatchesTypeName(lv, idx, decl, present, projected, kind) {
			return true
		}
	}
	return false
}

// A collection can hold a pick from any level. Give browse and the viewer
// policy the same level selection, including explicit client type exclusions.
func browseLevelsForLibrary(decl plugins.MediaKindMeta, lib core.Library, q frontend.ItemQuery) (string, []string, bool, bool) {
	if lib.Source != core.LibraryCollection {
		return browseLevelsForQuery(decl, lib.Present, q)
	}
	levels, ok := searchLevelsForQuery(decl, lib.Present, q)
	return "", levels, len(levels) == 0, ok
}

func browseLevelsForQuery(decl plugins.MediaKindMeta, present core.Presentations, q frontend.ItemQuery) (level string, levels []string, anyLevel bool, ok bool) {
	if len(decl.Levels) == 0 {
		if strings.TrimSpace(q.Level) != "" {
			return "", nil, false, false
		}
		return "", nil, true, true
	}
	flatAudio := flatAudioQuery(decl, present, q)
	if reqLevel := strings.TrimSpace(q.Level); reqLevel != "" {
		lv, idx, found := decl.Level(reqLevel)
		if !found {
			return "", nil, false, false
		}
		projected := pluginitems.Project(core.KindItem{Level: lv.Key}, decl, present)
		if levelExcludedByQuery(lv, idx, decl, present, projected, q) {
			return "", nil, false, false
		}
		if len(q.Types) > 0 || len(q.UnservedTypes) > 0 {
			if !levelMatchesQueryTypes(lv, idx, decl, present, projected, q) && !flatAudio {
				return "", nil, false, false
			}
		}
		return lv.Key, nil, false, true
	}
	if len(q.Types) == 0 && len(q.UnservedTypes) == 0 {
		if q.Filter.Person > 0 {
			if len(q.ExcludedTypes) == 0 {
				return "", nil, true, true
			}
			var allowed []string
			for idx, lv := range decl.Levels {
				projected := pluginitems.Project(core.KindItem{Level: lv.Key}, decl, present)
				if !levelExcludedByQuery(lv, idx, decl, present, projected, q) {
					allowed = append(allowed, lv.Key)
				}
			}
			if len(allowed) == 0 {
				return "", nil, false, false
			}
			if len(allowed) == 1 {
				return allowed[0], nil, false, true
			}
			return "", allowed, false, true
		}
		// An exclusion alone still narrows the root listing.
		if len(q.ExcludedTypes) == 0 {
			return decl.Levels[0].Key, nil, false, true
		}
		root := pluginitems.Project(core.KindItem{Level: decl.Levels[0].Key}, decl, present)
		if levelExcludedByQuery(decl.Levels[0], 0, decl, present, root, q) {
			return "", nil, false, false
		}
		return decl.Levels[0].Key, nil, false, true
	}
	var matched []string
	for idx, lv := range decl.Levels {
		if !q.Recursive && lv.Key != decl.Levels[0].Key {
			continue
		}
		projected := pluginitems.Project(core.KindItem{Level: lv.Key}, decl, present)
		if levelMatchesQueryTypes(lv, idx, decl, present, projected, q) || flatAudio {
			matched = append(matched, lv.Key)
		}
	}
	if len(matched) == 0 {
		return "", nil, false, false
	}
	if len(matched) == 1 {
		return matched[0], nil, false, true
	}
	return "", matched, false, true
}

func searchLevelsForQuery(decl plugins.MediaKindMeta, present core.Presentations, q frontend.ItemQuery) ([]string, bool) {
	if len(decl.Levels) == 0 {
		if strings.TrimSpace(q.Level) != "" {
			return nil, false
		}
		return nil, searchLevelMatchesRole(pluginitems.Project(core.KindItem{}, decl, present), q.Role)
	}
	flatAudio := flatAudioQuery(decl, present, q)
	roleMatches := func(title core.Title) bool {
		if flatAudio {
			title = flatAlbumIncarnation(title)
		}
		return searchLevelMatchesRole(title, q.Role)
	}
	if reqLevel := strings.TrimSpace(q.Level); reqLevel != "" {
		lv, idx, found := decl.Level(reqLevel)
		if !found {
			return nil, false
		}
		projected := pluginitems.Project(core.KindItem{Level: lv.Key}, decl, present)
		if !roleMatches(projected) || levelExcludedByQuery(lv, idx, decl, present, projected, q) {
			return nil, false
		}
		if len(q.Types) > 0 || len(q.UnservedTypes) > 0 {
			if !levelMatchesQueryTypes(lv, idx, decl, present, projected, q) && !flatAudio {
				return nil, false
			}
		}
		return []string{lv.Key}, true
	}
	if len(q.Types) == 0 && len(q.UnservedTypes) == 0 && len(q.ExcludedTypes) == 0 && q.Role == "" {
		return nil, true
	}
	var matched []string
	for idx, lv := range decl.Levels {
		projected := pluginitems.Project(core.KindItem{Level: lv.Key}, decl, present)
		if !roleMatches(projected) {
			continue
		}
		if len(q.Types) == 0 && len(q.UnservedTypes) == 0 {
			if !levelExcludedByQuery(lv, idx, decl, present, projected, q) {
				matched = append(matched, lv.Key)
			}
		} else if levelMatchesQueryTypes(lv, idx, decl, present, projected, q) || flatAudio {
			matched = append(matched, lv.Key)
		}
	}
	if len(matched) == 0 {
		return nil, false
	}
	if len(matched) == len(decl.Levels) {
		return nil, true
	}
	return matched, true
}

func searchLevelMatchesRole(title core.Title, role string) bool {
	return role == "" || strings.EqualFold(string(title.MediaRole), role) || strings.EqualFold(title.KindLevel, role)
}

func scorePluginSearchHit(t core.Title, raw core.KindItem, query string) float64 {
	base, exact := pluginitems.TitleSearchScore(t.Title, t.SortTitle, query, t.Popularity)
	// On exact title matches in music libraries, prefer studio albums and
	// tracks over tribute artists, cover singles, or remixes.
	if exact && t.MediaClass == core.MediaClassMusic {
		switch t.MediaRole {
		case core.MediaRoleAlbum:
			switch releaseTypeRank(raw) {
			case 0:
				base += 0.015
			case 1:
				base += 0.006
			}
		case core.MediaRoleTrack:
			base += 0.012
		}
	}
	return base
}

func mapBrowseSort(sortBy core.SortOrder, desc bool) string {
	if sortBy.IsLastViewed() {
		sortBy = core.SortLastViewed
	}
	var col string
	switch sortBy {
	case "", core.SortTitle:
		col = "title"
	case core.SortKey:
		col = "key"
	case core.SortUpdated:
		col = "updated"
	case core.SortAdded:
		col = "added"
	case core.SortReleased:
		col = "released"
	case core.SortYear:
		col = "year"
	case core.SortRating:
		col = "rating"
	case core.SortPopularity:
		col = "rating"
	case core.SortIndex:
		col = "index"
	case core.SortLastViewed:
		col = "last_viewed"
	default:
		col = "title"
		if strings.HasPrefix(string(sortBy), "field:") {
			col = string(sortBy)
		}
	}
	if sortBy == "" && !desc {
		return "title:asc"
	}
	if desc {
		return col + ":desc"
	}
	return col + ":asc"
}

func resolveFacetFields(decl plugins.MediaKindMeta, facet string) []string {
	for _, f := range decl.Browse.Facets {
		if f == facet {
			return []string{f}
		}
	}
	for _, fd := range decl.Fields {
		if fd.Key == facet {
			return []string{fd.Key}
		}
	}
	if facet == "genre" {
		for _, fd := range decl.Fields {
			if fd.Key == "genre" || fd.Key == "genres" || fd.Key == "tags" {
				return []string{fd.Key}
			}
		}
		if len(decl.Browse.Facets) > 0 {
			return append([]string(nil), decl.Browse.Facets...)
		}
	}
	return nil
}

// GenreFacet reports whether a library's facet lists its titles' genres.
func (c *KindCatalog) GenreFacet(ctx context.Context, lib core.Library, facet string) bool {
	if facet == "genre" {
		return true
	}
	rec, err := c.kindForLibrary(ctx, lib)
	return err != nil || slices.Contains(pluginitems.TitleGenreFields(rec.Decl), facet)
}

func mapFilterToFacets(decl plugins.MediaKindMeta, f core.Filter) map[string][]string {
	if len(f.Genres) == 0 && f.Studio == "" && len(f.Studios) == 0 && len(f.Facets) == 0 {
		return nil
	}
	declared := make(map[string]bool, len(decl.Fields))
	filterable := make(map[string]bool, len(decl.Fields)*2+4)
	filterable["year"] = true
	filterable["decade"] = true
	filterable["released"] = true
	filterable["rating"] = true
	for _, fd := range decl.Fields {
		declared[fd.Key] = true
		filterable[fd.Key] = true
		if fd.Type == "date" {
			filterable[fd.Key+"-decade"] = true
		}
	}
	out := make(map[string][]string)
	for k, vals := range f.Facets {
		if !filterable[k] || len(vals) == 0 {
			continue
		}
		out[k] = append([]string(nil), vals...)
	}
	if len(f.Genres) > 0 {
		fields := resolveFacetFields(decl, "genre")
		if len(fields) > 0 && declared[fields[0]] {
			out[fields[0]] = append(out[fields[0]], f.Genres...)
		}
	}
	if f.Studio != "" || len(f.Studios) > 0 {
		for _, cand := range []string{"studio", "studios", "publisher", "author", "channel"} {
			if declared[cand] {
				out[cand] = append(out[cand], f.Studios...)
				if f.Studio != "" {
					out[cand] = append(out[cand], f.Studio)
				}
				break
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	return nil
}

func parseKindDuration(raw string, fallback time.Duration) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	if strings.HasSuffix(s, "d") {
		if days, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil && days > 0 {
			return time.Duration(days) * 24 * time.Hour
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return fallback
}

func fillPluginTabDefaults(vt *frontend.ViewTab, sorts []string) {
	if vt.Sort != "" && core.IsLastViewedSort(vt.Sort) {
		vt.Sort = string(core.SortLastViewed)
	}
	switch {
	case vt.Kind == "collections" && vt.Facet != "":
		if vt.Order == "" {
			vt.Order = "count"
		}
		effSort := vt.Sort
		if effSort == "" {
			if slices.Contains(sorts, "released") {
				effSort = "released"
			} else if len(sorts) > 0 {
				effSort = sorts[0]
			} else {
				effSort = "server"
			}
		}
		effDir := vt.Direction
		if effDir == "" {
			switch {
			case effSort == "server", effSort == "title", effSort == "index", strings.HasPrefix(effSort, "field:"):
				effDir = "asc"
			default:
				effDir = "desc"
			}
		}
		vt.Sort = effSort
		vt.Direction = effDir
	case vt.Kind == "people" && vt.Facet != "":
		if vt.Order == "" {
			vt.Order = "name"
		}
	case vt.Kind == "view":
		if vt.Layout == "" {
			vt.Layout = core.TabLayoutGrid
		}
		if vt.Sort != "" && vt.Direction == "" {
			switch {
			case vt.Sort == "server", vt.Sort == "title", vt.Sort == "index", strings.HasPrefix(vt.Sort, "field:"):
				vt.Direction = "asc"
			default:
				vt.Direction = "desc"
			}
		}
	}
}

// Presentation implements experience.PluginPresentationLibraries.
func (c *KindCatalog) Presentation(ctx context.Context, lib core.Library) (experience.PluginPresentation, bool) {
	if c == nil || c.items == nil || !lib.IsPluginBacked() {
		return experience.PluginPresentation{}, false
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return experience.PluginPresentation{}, false
	}
	decl := rec.Decl
	sorts := append([]string(nil), decl.Browse.Sorts...)

	var resolveText func(string) (string, bool)
	if c != nil && c.mgr != nil {
		resolveText = c.mgr.ResolveTextFunc(ctx, rec.PluginID, "")
	}

	sortLabels := make(map[string]string)
	for _, field := range decl.Fields {
		sort := "field:" + field.Key
		if slices.Contains(sorts, sort) {
			sortLabels[sort] = plugins.ResolveTextValue(field.Label, field.Key, resolveText)
		}
	}

	var tabs []frontend.ViewTab
	if lib.TabsCustomized {
		tabs = make([]frontend.ViewTab, 0, len(lib.Tabs))
		for _, tab := range lib.Tabs {
			if tab.Hidden {
				continue
			}
			effSearch := tab.EffectiveSearch()
			var placeholder string
			if effSearch && strings.TrimSpace(tab.SearchPlaceholder) != "" {
				placeholder = plugins.ResolveTextValue(tab.SearchPlaceholder, "", resolveText)
			}
			vt := frontend.ViewTab{
				ID:                tab.Key,
				Label:             plugins.ResolveTextValue(tab.Label, tab.Key, resolveText),
				Kind:              tab.Kind,
				Level:             tab.Level,
				Facet:             tab.Facet,
				Order:             tab.Order,
				Sort:              tab.Sort,
				Direction:         tab.Direction,
				Card:              tab.EffectiveCard(),
				Layout:            tab.EffectiveLayout(),
				Search:            effSearch,
				SearchPlaceholder: placeholder,
				Filters:           tab.Filters.Clone(),
			}
			fillPluginTabDefaults(&vt, sorts)
			tabs = append(tabs, vt)
		}
	} else {
		rawTabs := decl.Library.EffectiveTabs()
		tabs = make([]frontend.ViewTab, 0, len(rawTabs))
		for _, tab := range rawTabs {
			vt := frontend.ViewTab{
				ID:        tab.Key,
				Label:     plugins.ResolveTextValue(tab.Label, tab.Key, resolveText),
				Kind:      tab.Kind,
				Level:     tab.Level,
				Facet:     tab.Facet,
				Order:     tab.Order,
				Sort:      tab.Sort,
				Direction: tab.Direction,
				Card:      tab.EffectiveCard(),
				Layout:    tab.EffectiveLayout(),
				Filters:   tab.Filters.Clone(),
			}
			if tab.Kind == "collections" || tab.Kind == "people" || tab.Kind == "view" || tab.Kind == "live" {
				vt.Search = tab.EffectiveSearch()
				if vt.Search && strings.TrimSpace(tab.SearchPlaceholder) != "" {
					vt.SearchPlaceholder = plugins.ResolveTextValue(tab.SearchPlaceholder, "", resolveText)
				}
			}
			fillPluginTabDefaults(&vt, sorts)
			tabs = append(tabs, vt)
		}
	}

	if lib.Source == core.LibraryCollection {
		tabs = slices.DeleteFunc(tabs, func(tab frontend.ViewTab) bool { return tab.Kind != "library" })
		for i := range tabs {
			tabs[i].Level = ""
		}
		if len(tabs) == 0 {
			tabs = []frontend.ViewTab{{ID: "library", Label: "Library", Kind: "library"}}
		}

	}

	fieldsByKey := make(map[string]plugins.KindField, len(decl.Fields))
	for _, fd := range decl.Fields {
		fieldsByKey[fd.Key] = fd
	}
	var hiddenFacets map[string]bool
	hideFacet := func(key string, fd plugins.KindField) {
		if !fd.RulesVisible() {
			if hiddenFacets == nil {
				hiddenFacets = make(map[string]bool)
			}
			hiddenFacets[key] = true
		}
	}
	resolveViewFacet := func(fk string) (frontend.ViewFacet, bool) {
		if fd, ok := fieldsByKey[fk]; ok {
			hideFacet(fk, fd)
			lbl := plugins.ResolveTextValue(fd.Label, fk, resolveText)
			return frontend.ViewFacet{
				ID:    fk,
				Label: lbl,
				Type:  mapVelaFacetType(fd.Type),
				Multi: true,
			}, true
		}
		if base, ok := libraryfilter.SplitDateDecadeFacet(fk); ok {
			if fd, exists := fieldsByKey[base]; exists && fd.Type == "date" {
				hideFacet(fk, fd)
				lbl := plugins.ResolveTextValue(fd.Label, base, resolveText)
				return frontend.ViewFacet{
					ID:    fk,
					Label: lbl + " (decade)",
					Type:  "date",
					Multi: true,
				}, true
			}
		}
		switch fk {
		case "year":
			return frontend.ViewFacet{ID: "year", Label: "Year", Type: "int", Multi: true}, true
		case "decade":
			return frontend.ViewFacet{ID: "decade", Label: "Decade", Type: "int", Multi: true}, true
		case "released":
			return frontend.ViewFacet{ID: "released", Label: "Released", Type: "date", Multi: true}, true
		case "rating":
			return frontend.ViewFacet{ID: "rating", Label: "Rating", Type: "int", Multi: true}, true
		default:
			return frontend.ViewFacet{}, false
		}
	}

	facets := make([]frontend.ViewFacet, 0, len(decl.Browse.Facets)+len(tabs))
	seenFacet := make(map[string]bool, len(decl.Browse.Facets)+len(tabs))
	for _, fk := range decl.Browse.Facets {
		if seenFacet[fk] {
			continue
		}
		if vf, ok := resolveViewFacet(fk); ok {
			seenFacet[fk] = true
			facets = append(facets, vf)
		}
	}
	for _, vt := range tabs {
		if vt.Facet == "" || seenFacet[vt.Facet] {
			continue
		}
		if vf, ok := resolveViewFacet(vt.Facet); ok {
			seenFacet[vt.Facet] = true
			facets = append(facets, vf)
		}
	}

	convertShelves := func(raw []plugins.KindLibraryShelf) []experience.PluginShelf {
		if len(raw) == 0 {
			return nil
		}
		out := make([]experience.PluginShelf, 0, len(raw))
		for _, sh := range raw {
			lbl := extend.ResolvePluginRowTitle(sh.Key, sh.Label, resolveText)
			out = append(out, experience.PluginShelf{
				Key:       sh.Key,
				Label:     lbl,
				Level:     sh.Level,
				Sort:      mapPluginShelfSort(sh.EffectiveSort()),
				Direction: sh.EffectiveDirection(),
				Filters:   sh.EffectiveFilters(),
				TabFilter: sh.EffectiveTabFilter(),
				Purpose:   frontend.RowPurpose(sh.Purpose),
				Layout:    sh.Layout,
			})
		}
		return out
	}

	shelves := convertShelves(decl.Library.Shelves)
	var tabShelves map[string][]experience.PluginShelf
	for _, tab := range decl.Library.Tabs {
		if tab.Kind == "recommended" && len(tab.Shelves) > 0 {
			if tabShelves == nil {
				tabShelves = make(map[string][]experience.PluginShelf)
			}
			tabShelves[tab.Key] = convertShelves(tab.Shelves)
		}
	}

	kindMedia := ResolveKindMediaClass(decl, lib.Present)
	var rootLevel string
	kindLevels := make([]core.KindLevelView, 0, len(decl.Levels))
	var listLevels []string
	var levelMedia map[string]core.MediaClass
	var levelParents map[string]string
	var levelRoles map[string]string
	if len(decl.Levels) > 0 {
		rootLevel = decl.Levels[0].Key
		levelMedia = make(map[string]core.MediaClass, len(decl.Levels))
		levelParents = make(map[string]string, len(decl.Levels))
		levelRoles = make(map[string]string, len(decl.Levels))
		for _, lv := range decl.Levels {
			levelMedia[lv.Key] = decl.EffectiveLevelMedia(lv.Key, kindMedia)
			presentation := lv.Presentation
			if presentation != nil && presentation.DetailFacts != nil {
				copyPresentation := *presentation
				facts := slices.Clone(*presentation.DetailFacts)
				for i := range facts {
					facts[i].Label = plugins.ResolveTextValue(facts[i].Label, facts[i].Field, resolveText)
				}
				copyPresentation.DetailFacts = &facts
				presentation = &copyPresentation
			}
			kindLevels = append(kindLevels, core.KindLevelView{
				Key: lv.Key, Label: plugins.ResolveTextValue(lv.Label, lv.Key, resolveText),
				Parent: decl.LevelParent(lv.Key), Media: levelMedia[lv.Key], Role: lv.Role, Presentation: presentation,
			})
			if lv.Members {
				listLevels = append(listLevels, lv.Key)
			}
			if lv.Role != "" {
				levelRoles[lv.Key] = lv.Role
			}
			if p := decl.LevelParent(lv.Key); p != "" {
				levelParents[lv.Key] = p
			}
		}
	}

	if lib.Source == core.LibraryCollection {
		facets, hiddenFacets, shelves, tabShelves = nil, nil, nil, nil
	}
	return experience.PluginPresentation{
		Media:        kindMedia,
		Card:         lib.EffectiveCardShape(decl.Library.EffectiveCard()),
		DateDisplay:  decl.Library.EffectiveDateDisplay(),
		Experience:   decl.Library.Experience,
		Tabs:         tabs,
		Sorts:        sorts,
		SortLabels:   sortLabels,
		Facets:       facets,
		HiddenFacets: hiddenFacets,
		Shelves:      shelves,
		TabShelves:   tabShelves,
		RootLevel:    rootLevel,
		ListLevels:   listLevels,
		KindLevels:   kindLevels,
		LevelMedia:   levelMedia,
		LevelParents: levelParents,
		LevelRoles:   levelRoles,
	}, true
}

func mapPluginShelfSort(raw string) core.SortOrder {
	switch raw {
	case "title":
		return core.SortTitle
	case "added":
		return core.SortAdded
	case "released", "":
		return core.SortReleased
	case "year":
		return core.SortYear
	case "rating":
		return core.SortRating
	case "index":
		return core.SortIndex
	case "lastViewed", "last_viewed", "lastviewed":
		return core.SortLastViewed
	default:
		return core.SortReleased
	}
}

func mapVelaFacetType(raw string) string {
	switch raw {
	case "enum", "bool":
		return "enum"
	case "people":
		return "people"
	case "int", "float":
		return "int"
	case "date":
		return "date"
	case "duration":
		return "duration"
	default:
		return "strings"
	}
}

// FacetBuckets implements experience.PluginPresentationLibraries.
func (c *KindCatalog) FacetBuckets(ctx context.Context, lib core.Library, field string) ([]frontend.FacetBucket, error) {
	return c.FacetBucketsAtLevel(ctx, lib, "", field)
}

// ShelfFacetBuckets supplies the indexed pool for daily shelf rotation.
func (c *KindCatalog) ShelfFacetBuckets(ctx context.Context, lib core.Library, field string, limit int) ([]frontend.FacetBucket, error) {
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return nil, err
	}
	if lib.Source != core.LibraryCollection {
		discovery, pending, err := c.items.UnlistedStatus(ctx, rec.LibraryID)
		if err != nil {
			return nil, err
		}
		if discovery || pending {
			// The raw shelf tally includes unlisted items. Scope the facet
			// counts even while the index for detecting unlisted items builds.
			buckets, err := c.FacetBucketsAtLevel(ctx, lib, "", field)
			if err != nil {
				return nil, err
			}
			slices.SortStableFunc(buckets, func(a, b frontend.FacetBucket) int { return cmp.Compare(b.Count, a.Count) })
			return buckets[:min(len(buckets), max(0, limit))], nil
		}
	}
	buckets, err := c.items.ShelfFacetBuckets(ctx, lib, rec, field, limit)
	if err != nil {
		return nil, err
	}
	out := make([]frontend.FacetBucket, len(buckets))
	for i, bucket := range buckets {
		out[i] = frontend.FacetBucket{ID: bucket.ID, Label: bucket.Label, Count: bucket.Count}
	}
	return out, nil
}

// FacetBucketsAtLevel implements experience.PluginLevelFacetLibraries.
func (c *KindCatalog) FacetBucketsAtLevel(ctx context.Context, lib core.Library, level, field string) ([]frontend.FacetBucket, error) {
	if c == nil || c.items == nil {
		return []frontend.FacetBucket{}, nil
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return nil, err
	}
	targetLevel, ok := effectiveDeclLevel(rec.Decl, level)
	if !ok {
		return []frontend.FacetBucket{}, nil
	}
	policy, err := c.items.DiscoveryPolicy(ctx, lib)
	if err != nil {
		return nil, err
	}
	buckets, err := c.items.FacetBuckets(ctx, lib.ID, targetLevel, policy, field)
	if err != nil {
		return nil, err
	}
	out := make([]frontend.FacetBucket, len(buckets))
	for i, b := range buckets {
		out[i] = frontend.FacetBucket{
			ID:              b.ID,
			Label:           b.Label,
			Count:           b.Count,
			CountLowerBound: b.CountLowerBound,
		}
	}
	return out, nil
}

// FacetCollections implements experience.PluginPresentationLibraries.
func (c *KindCatalog) FacetCollections(ctx context.Context, lib core.Library, field, order, query string, offset, limit int) (frontend.FacetCollectionPage, error) {
	return c.FacetCollectionsAtLevel(ctx, lib, "", field, order, query, offset, limit)
}

// FacetCollectionsAtLevel implements experience.PluginLevelFacetLibraries.
func (c *KindCatalog) FacetCollectionsAtLevel(ctx context.Context, lib core.Library, level, field, order, query string, offset, limit int) (frontend.FacetCollectionPage, error) {
	if c == nil || c.items == nil {
		return frontend.FacetCollectionPage{Items: []frontend.FacetCollection{}}, nil
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return frontend.FacetCollectionPage{}, err
	}
	targetLevel, ok := effectiveDeclLevel(rec.Decl, level)
	if !ok {
		return frontend.FacetCollectionPage{Items: []frontend.FacetCollection{}}, nil
	}
	policy, err := c.items.DiscoveryPolicy(ctx, lib)
	if err != nil {
		return frontend.FacetCollectionPage{}, err
	}
	page, err := c.items.FacetCollections(ctx, pluginitems.FacetCollectionsQuery{
		LibraryID: lib.ID,
		Level:     targetLevel,
		Policy:    policy,
		FieldKey:  field,
		Order:     order,
		Query:     query,
		Offset:    offset,
		Limit:     limit,
	})
	if err != nil {
		return frontend.FacetCollectionPage{}, err
	}
	var newestRaw []core.KindItem
	newestIdx := make([]int, 0, len(page.Items))
	for i, col := range page.Items {
		if col.NewestItem != nil {
			newestRaw = append(newestRaw, *col.NewestItem)
			newestIdx = append(newestIdx, i)
		}
	}
	var projected []core.Title
	if len(newestRaw) > 0 {
		projected = c.projectItems(ctx, rec, lib, newestRaw)
	}
	out := make([]frontend.FacetCollection, len(page.Items))
	for i, col := range page.Items {
		out[i] = frontend.FacetCollection{
			ID:              col.ID,
			Name:            col.Label,
			ItemCount:       col.Count,
			CountLowerBound: col.CountLowerBound,
		}
	}
	for j, bucketIdx := range newestIdx {
		if j < len(projected) {
			t := projected[j]
			out[bucketIdx].NewestItem = &t
		}
	}
	return frontend.FacetCollectionPage{Items: out, More: page.More, Incomplete: page.Incomplete}, nil
}

// FacetPeople implements experience.PluginPresentationLibraries.
func (c *KindCatalog) FacetPeople(ctx context.Context, lib core.Library, field, order, query string, offset, limit int) (experience.PluginFacetPeoplePage, error) {
	return c.FacetPeopleAtLevel(ctx, lib, "", field, order, query, offset, limit)
}

// FacetPeopleAtLevel implements experience.PluginLevelFacetLibraries.
func (c *KindCatalog) FacetPeopleAtLevel(ctx context.Context, lib core.Library, level, field, order, query string, offset, limit int) (experience.PluginFacetPeoplePage, error) {
	if c == nil || c.items == nil {
		return experience.PluginFacetPeoplePage{Items: []experience.PluginFacetPerson{}}, nil
	}
	rec, err := c.kindForLibrary(ctx, lib)
	if err != nil {
		return experience.PluginFacetPeoplePage{}, err
	}
	targetLevel, ok := effectiveDeclLevel(rec.Decl, level)
	if !ok {
		return experience.PluginFacetPeoplePage{Items: []experience.PluginFacetPerson{}}, nil
	}
	policy, err := c.items.DiscoveryPolicy(ctx, lib)
	if err != nil {
		return experience.PluginFacetPeoplePage{}, err
	}
	page, err := c.items.FacetPeople(ctx, pluginitems.FacetPeopleQuery{
		LibraryID: lib.ID,
		Level:     targetLevel,
		Policy:    policy,
		FieldKey:  field,
		Order:     order,
		Query:     query,
		Offset:    offset,
		Limit:     limit,
	})
	if err != nil {
		return experience.PluginFacetPeoplePage{}, err
	}
	var sampleRaw []core.KindItem
	sampleIdx := make([]int, 0, len(page.Items))
	for i, p := range page.Items {
		if p.SampleItem != nil {
			sampleRaw = append(sampleRaw, *p.SampleItem)
			sampleIdx = append(sampleIdx, i)
		}
	}
	var projected []core.Title
	if len(sampleRaw) > 0 {
		projected = c.projectItems(ctx, rec, lib, sampleRaw)
	}
	out := make([]experience.PluginFacetPerson, len(page.Items))
	for i, p := range page.Items {
		out[i] = experience.PluginFacetPerson{
			PersonID: p.PersonID,
			Name:     p.Name,
			Count:    p.Count,
			HasThumb: p.Thumb != "",
		}
	}
	for j, personIdx := range sampleIdx {
		if j < len(projected) {
			t := projected[j]
			out[personIdx].SampleTitle = &t
		}
	}
	return experience.PluginFacetPeoplePage{Items: out, Total: page.Total, More: page.More}, nil
}

// BrowseMusicArtists reads a stored MusicArtist level with host-defined orders.
func (c *KindCatalog) BrowseMusicArtists(ctx context.Context, lib core.Library, q frontend.ItemQuery) (core.Page, error) {
	rec, bq, matched, err := c.browseQuery(ctx, lib, q, "", q.Limit)
	if err != nil || !matched {
		return core.Page{}, err
	}
	var albumLevel string
	for _, level := range rec.Decl.Levels {
		_, role := pluginitems.ResolveMediaClassAndRole(level.Key, rec.Decl, lib.Present)
		if role == core.MediaRoleAlbum {
			albumLevel = level.Key
			break
		}
	}
	page, err := c.items.BrowseMusicArtists(ctx, bq, q.Filter.Query, q.Sort, q.Desc, albumLevel, max(q.Offset, 0))
	if err != nil {
		return core.Page{}, err
	}
	return core.Page{Items: c.projectItems(ctx, rec, lib, page.Items), Total: page.Total, TotalExact: page.TotalExact}, nil
}

func (c *KindCatalog) MusicParentItems(ctx context.Context, lib core.Library, groups []frontend.MusicParentGroup, q frontend.ItemQuery) (core.Page, bool, error) {
	// The scopes own the traversal depth. Library browse would otherwise
	// reject a track level on a direct album-child request.
	shape := q
	shape.Recursive = true
	if q.Level == "" && len(q.Types)+len(q.UnservedTypes) == 0 {
		shape.ExcludedTypes = nil
	}
	rec, bq, matched, err := c.browseQuery(ctx, lib, shape, "", max(q.Limit, 1))
	if err != nil {
		return core.Page{}, true, err
	}
	if flatPlayableAlbum(rec.Decl, lib.Present) {
		return core.Page{}, false, nil
	}
	if !matched {
		return core.Page{TotalExact: true}, true, nil
	}
	if q.Level == "" && len(q.Types)+len(q.UnservedTypes) == 0 {
		levels, ok := searchLevelsForQuery(rec.Decl, lib.Present, q)
		if !ok {
			return core.Page{TotalExact: true}, true, nil
		}
		bq.Level, bq.Levels, bq.AnyLevel = "", levels, len(levels) == 0
	}
	if q.Limit < 0 {
		bq.Limit = int(^uint(0) >> 1)
	}
	scopes := make([]pluginitems.MusicParentScope, 0, len(groups))
	for _, group := range groups {
		scope := pluginitems.MusicParentScope{Recursive: group.Recursive, PersonIDs: group.PersonIDs}
		for _, key := range group.Keys {
			item, id, err := c.items.GetByKey(ctx, key)
			if err != nil || id != lib.ID {
				continue
			}
			level, _, _ := rec.Decl.Level(item.Level)
			if level.Members {
				return core.Page{}, false, nil
			}
			scope.Refs = append(scope.Refs, item.Ref)
		}
		if len(scope.Refs)+len(scope.PersonIDs) == 0 {
			return core.Page{TotalExact: true}, true, nil
		}
		scopes = append(scopes, scope)
	}
	page, err := c.items.BrowseMusicParents(ctx, bq, scopes, q.Filter.Query, max(q.Offset, 0), q.Limit == 0)
	if err != nil {
		return core.Page{}, true, err
	}
	return core.Page{Items: c.projectItems(ctx, rec, lib, page.Items), Total: page.Total, TotalExact: true}, true, nil
}
