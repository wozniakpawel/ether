package plex

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// The refresh interval selects a NEW generation only when building a screen.
// Continuations name the immutable generation, never the current wall clock.
const shelfGenerationParam = "etherShelf"
const shelfMaxBytes = 32 << 20
const shelfRetention = 7 * 24 * time.Hour

func init() {
	frontend.RegisterMigration("plex_shelf_generations", 1, `
CREATE TABLE plex_shelf_generations (
 generation TEXT PRIMARY KEY,
 scope TEXT NOT NULL,
 path TEXT NOT NULL,
 keys_json TEXT NOT NULL,
 expires_at BIGINT NOT NULL
);
CREATE INDEX plex_shelf_generations_expiry ON plex_shelf_generations(expires_at);`)
	const ordinalSchema = `
ALTER TABLE plex_shelf_generations ADD COLUMN member_count BIGINT NOT NULL DEFAULT -1;
CREATE TABLE plex_shelf_members (
 generation TEXT NOT NULL REFERENCES plex_shelf_generations(generation) ON DELETE CASCADE,
 ordinal BIGINT NOT NULL,
 rating_key BIGINT NOT NULL,
 PRIMARY KEY(generation,ordinal)
);
CREATE INDEX plex_shelf_members_key ON plex_shelf_members(generation,rating_key,ordinal);
`
	// Generations written before /2 have member_count -1 and are read from
	// keys_json (shelfPageSource). So are those of today (shelfKeysInOneRow).
	frontend.RegisterMigration("plex_shelf_generations", 2, ordinalSchema)
	frontend.RegisterPostgresMigration("plex_shelf_generations", 2, ordinalSchema)
	frontend.RegisterMigration("plex_shelf_generations", 3, `
ALTER TABLE plex_shelf_generations ADD COLUMN hub_id TEXT NOT NULL DEFAULT '';
ALTER TABLE plex_shelf_generations ADD COLUMN hub_section INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plex_shelf_generations ADD COLUMN hub_parent BIGINT NOT NULL DEFAULT 0;
ALTER TABLE plex_shelf_generations ADD COLUMN hub_published_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE plex_shelf_generations ADD COLUMN hub_presentation TEXT NOT NULL DEFAULT '';
CREATE INDEX plex_shelf_generations_current_hub ON plex_shelf_generations(scope,hub_id,hub_parent,hub_published_at DESC)
WHERE hub_id<>'';
`)

}

type shelfCut struct {
	at         time.Time
	until      time.Time
	checks     responseexpiry.Checks
	generation string
	revision   string
}
type shelfGeneration struct {
	scope        string
	path         string
	keys         []frontend.RatingKey
	expires      int64
	items        []frontend.Title
	bytes        int
	serial       uint64
	persisted    bool
	hub          publishedShelfScope
	presentation string
}

func (s *Server) shelfScope(ctx context.Context, pr *Request) (string, string, bool) {
	type scope struct {
		hash, revision string
		ok             bool
	}
	got, _ := reqmemo.Do(ctx, fmt.Sprintf("plex:shelf-scope:%p:%p:%t", s, pr, frontend.OmitHomeAvailabilityRevision(ctx)), func() (scope, error) {
		hash, revision, ok := s.readShelfScope(ctx, pr)
		if !ok {
			return scope{}, frontend.ErrNotAvailable
		}
		return scope{hash, revision, ok}, nil
	})
	return got.hash, got.revision, got.ok
}

func (s *Server) readShelfScope(ctx context.Context, pr *Request) (string, string, bool) {
	rev, _, err := s.homeRevision(ctx, pr.User)
	if err != nil {
		return "", "", false
	}
	return s.shelfScopeHash(pr, rev), rev.MembershipStamp() + "|" + rev.Ranking, true
}

// shelfAuthorizationScope checks the same identity as shelfScope for
// continuations that already name a generation. Home evidence is needed to
// build a new generation, but cannot change the authorization of that link.
func (s *Server) shelfAuthorizationScope(ctx context.Context, pr *Request) (string, bool) {
	source, ok := s.exp().(frontend.ShelfAuthorizationRevisionSource)
	if !ok {
		scope, _, ok := s.shelfScope(ctx, pr)
		return scope, ok
	}
	var rev frontend.HomeRevision
	if s.viewerRestricted(pr.User) {
		var err error
		rev.Policy, err = reqmemo.Do(ctx, fmt.Sprintf("plex:shelf-policy:%p", s), func() (int64, error) {
			return source.ShelfAuthorizationRevision(ctx)
		})
		if err != nil {
			return "", false
		}
	}
	return s.shelfScopeHash(pr, rev), true
}

// Version the scope so an older generation is a cache miss while a current
// generation belonging to another viewer still fails authorization.
const shelfScopePrefix = "v2:"

func (s *Server) shelfScopeHash(pr *Request, rev frontend.HomeRevision) string {
	user, _ := json.Marshal(pr.User)
	var policy int64
	if s.viewerRestricted(pr.User) {
		policy = rev.Policy
	}
	// Local config/layout counters and timestamp formatting are not cluster
	// identities. Authorization is the shared policy epoch and stable user data.
	data, _ := json.Marshal([]any{json.RawMessage(user), pr.User != nil && pr.User.Delegated, policy,
		pr.Language, pr.Product, pr.Version, pr.Platform, pr.PlatformVersion,
		pr.Device, pr.Model, pr.ProfileExtra, pr.ClientCapabilities})
	if pr.RowLocale != "" && pr.RowLocale != "en" {
		data = append(data, pr.RowLocale...)
	}
	return fmt.Sprintf("%s%x", shelfScopePrefix, sha256.Sum256(data))
}

func (s *Server) shelfSnapshot(ctx context.Context, pr *Request, h frontend.Hub, hc hubCtx, build func(context.Context) ([]frontend.Title, []model.Metadata)) ([]frontend.Title, string) {
	titles, generation, _ := s.shelfSnapshotResult(ctx, pr, h, hc, func(ctx context.Context) ([]frontend.Title, []model.Metadata, error) {
		titles, metadata := build(ctx)
		return titles, metadata, nil
	})
	return titles, generation
}

// shelfSnapshotResult never publishes an incomplete generation after a source
// read fails. Existing hub builders have already handled their source errors.
func (s *Server) shelfSnapshotResult(ctx context.Context, pr *Request, h frontend.Hub, hc hubCtx, build func(context.Context) ([]frontend.Title, []model.Metadata, error)) ([]frontend.Title, string, error) {
	return s.shelfSnapshotRevision(ctx, pr, h, hc, "", build)
}

func shelfRevisionAddress(scope string, h frontend.Hub, hc hubCtx, revision, viewerRevision string) string {
	identity := fmt.Sprintf("%s|%d|%d|%s|%s|%s", scope, hc.section, hc.related, h.ID, revision, viewerRevision)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))
}

// Designer shelves can place plugin candidates under a native hub ID. Keep
// the current cut tied to the source's full ordered membership, including
// cards beyond the preview. Issued tokens still address the admitted cut.
func pluginShelfMembership(h frontend.Hub) string {
	if !strings.HasSuffix(h.Context, ".shelf") {
		return ""
	}
	items := h.PublishedItems
	if items == nil {
		items = h.Items
	}
	if !slices.ContainsFunc(items, func(title frontend.Title) bool { return title.Key.IsPluginKey() }) {
		return ""
	}
	keys := make([]frontend.RatingKey, len(items))
	for i, title := range items {
		keys[i] = title.Key
	}
	data, _ := json.Marshal(keys)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// A source revision pins collection membership independently of screen-cache
// timers. The deterministic address also recovers the cut after restart/eviction.
func (s *Server) shelfSnapshotRevision(ctx context.Context, pr *Request, h frontend.Hub, hc hubCtx, revision string, build func(context.Context) ([]frontend.Title, []model.Metadata, error)) ([]frontend.Title, string, error) {
	scope, viewerRevision, ok := s.shelfScope(ctx, pr)
	if !ok {
		// Without the authorization revision a retained row cannot be served.
		return nil, "", frontend.ErrNotAvailable
	}
	identity := fmt.Sprintf("%s|%d|%d|%s", scope, hc.section, hc.related, h.ID)
	if revision != "" {
		identity += "|" + revision + "|" + viewerRevision
		address := shelfRevisionAddress(scope, h, hc, revision, viewerRevision)
		if gen, ok := s.recoverShelf(ctx, address); ok && gen.expires >= s.now().Unix() {
			if titles, ok := s.shelfTitles(ctx, pr, gen, gen.keys); ok {
				return titles, address, nil
			}
		}
	}
	if revision == "" && hc.section != 0 {
		// A section rebuild must cut rows under the same committed revision
		// as the wire response, including gate changes from another node.
		rev, _, err := s.homeRevision(ctx, pr.User)
		if err != nil {
			return nil, "", err
		}
		if rev.ScopedSectionHubs {
			hard, soft := s.homeStamps(ctx, pr, rev, sectionHomePrefix+strconv.Itoa(hc.section))
			viewerRevision += fmt.Sprintf("|%s|%d|%s", hard.authorization, hard.recommendations, soft)
		} else if fresh := s.getHost().PageFreshness; fresh != nil {
			f := fresh()
			viewerRevision += fmt.Sprintf("|%d|%d", f.Catalog, f.Availability)
		}
	}
	if revision == "" && hc.section == 0 {
		// A Home rebuild can follow a peer's gate revocation while the
		// previous pinned cut is still live. Use the admitted revision.
		if gate := frontend.SectionHubScopeFrom(ctx); gate.SharedGate {
			viewerRevision += "|" + gate.GateRevision
		}
	}
	if hc.shelfMembership != "" {
		viewerRevision += "|plugin-shelf:" + hc.shelfMembership
	}
	now := s.now()
	if gen, cut, ok := s.liveShelfCut(ctx, identity, viewerRevision, now); ok {
		responseexpiry.Note(ctx, cut.until)
		responseexpiry.From(ctx).Depend(cut.checks)
		return gen.items, cut.generation, nil
	}
	buildCtx, expiry, merge := responseexpiry.Fork(ctx)
	titles, items, err := build(buildCtx)
	merge()
	if err != nil {
		return nil, "", err
	}
	// Wire identities, including duplicates from a producer, are canonicalized
	// BEFORE calculating counts or cutting any page.
	seen := map[string]bool{}
	byKey := map[string]frontend.Title{}
	for _, title := range titles {
		if _, ok := byKey[title.Key.String()]; !ok {
			byKey[title.Key.String()] = title
		}
	}
	unique := make([]frontend.Title, 0, len(items))
	for _, item := range items {
		if title, ok := byKey[item.RatingKey]; ok && item.RatingKey != "" && !seen[item.RatingKey] {
			seen[item.RatingKey] = true
			unique = append(unique, title)
		}
	}
	if len(unique) == 0 && hc.publication != nil {
		return nil, "", nil
	}
	keys := make([]frontend.RatingKey, 0, len(unique))
	for _, title := range unique {
		keys = append(keys, title.Key)
	}
	data, _ := json.Marshal(keys)
	footprint, _ := json.Marshal(unique)
	var hub publishedShelfScope
	var presentation string
	path := shelfPath(hubItemsKey(h, hc))
	if hc.publication != nil {
		hub = publishedShelfScope{scope, h.ID, hc.section, hc.related}
		meta, err := json.Marshal(hc.publication)
		if err != nil {
			return nil, "", err
		}
		presentation = string(meta)
		path = hc.shelfPath
	}
	generation := fmt.Sprintf("%x", sha256.Sum256(append([]byte(identity+"|"), data...)))
	if revision != "" {
		generation = fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))
	}
	s.shelfMu.Lock()
	if err := ctx.Err(); err != nil {
		s.shelfMu.Unlock()
		return nil, "", err
	}
	// Concurrent screen builds must publish the same winning generation.
	if cut, ok := s.shelfCuts[identity]; ok && cut.revision == viewerRevision && now.Sub(cut.at) < 5*time.Minute && !now.Before(cut.at) &&
		len(cut.checks) == 0 && responseexpiry.Valid(cut.until, s.now()) {
		if gen, ok := s.shelfGenerations[cut.generation]; ok && (s.runtimeDB() == nil || gen.expires >= now.Unix()) {
			s.shelfMu.Unlock()
			responseexpiry.Note(ctx, cut.until)
			return gen.items, cut.generation, nil
		}
	}
	if s.shelfCuts == nil {
		s.shelfCuts = map[string]shelfCut{}
	}
	if s.shelfGenerations == nil {
		s.shelfGenerations = map[string]shelfGeneration{}
	}
	if old, ok := s.shelfGenerations[generation]; !ok || (s.runtimeDB() != nil && old.expires < now.Unix()) {
		s.shelfBytes -= old.bytes
		s.shelfSerial++
		s.shelfGenerations[generation] = shelfGeneration{scope: scope, path: path, keys: keys, expires: now.Add(shelfRetention).Unix(), items: unique,
			bytes: len(footprint), serial: s.shelfSerial, hub: hub, presentation: presentation}
		s.shelfBytes += len(footprint)
	}
	previous := s.shelfCuts[identity].generation
	s.shelfCuts[identity] = shelfCut{at: now, until: expiry.Until(), checks: expiry.Checks(), generation: generation, revision: viewerRevision}
	// The memory cache is an acceleration only; shared keys survive its eviction.
	for (s.shelfBytes > shelfMaxBytes || len(s.shelfGenerations) > 512) && len(s.shelfGenerations) > 1 {
		oldest := generation
		for k, g := range s.shelfGenerations {
			if g.serial < s.shelfGenerations[oldest].serial {
				oldest = k
			}
		}
		s.shelfBytes -= s.shelfGenerations[oldest].bytes
		delete(s.shelfGenerations, oldest)
		for k, cut := range s.shelfCuts {
			if cut.generation == oldest {
				delete(s.shelfCuts, k)
			}
		}
	}
	g := s.shelfGenerations[generation]
	persist := s.runtimeDB() != nil && (!g.persisted || (g.hub.id != "" && previous != "" && previous != generation))
	s.shelfMu.Unlock()
	if persist && ctx.Err() == nil {
		s.stageShelf(ctx, shelfWrite{generation: generation, scope: g.scope, path: g.path, keys: g.keys,
			expires: now.Add(shelfRetention).Unix(), hubID: g.hub.id, hubSection: g.hub.section,
			hubParent: g.hub.parent, hubPresentation: g.presentation, hubPublishedAt: now.UnixNano()})
	}

	return g.items, generation, nil
}

func (s *Server) liveShelfCut(ctx context.Context, identity, revision string, now time.Time) (shelfGeneration, shelfCut, bool) {
	s.shelfMu.Lock()
	cut, ok := s.shelfCuts[identity]
	gen, exists := s.shelfGenerations[cut.generation]
	s.shelfMu.Unlock()
	return gen, cut, ok && exists && cut.revision == revision &&
		(s.runtimeDB() == nil || gen.expires >= now.Unix()) &&
		now.Sub(cut.at) < 5*time.Minute && !now.Before(cut.at) &&
		responseexpiry.Valid(cut.until, now) && cut.checks.Valid(ctx)
}

func shelfURL(raw, generation string) string {
	if generation == "" {
		return raw
	}
	return composeHubKey(raw, "", url.Values{shelfGenerationParam: {generation}})
}

// shelfToken performs one query lookup without constructing url.Values. The
// overwhelmingly common no-token route (including other queries) allocates nothing.
func shelfToken(raw string) string {
	for raw != "" {
		pair, rest, _ := strings.Cut(raw, "&")
		raw = rest
		key, value, _ := strings.Cut(pair, "=")
		if key == shelfGenerationParam {
			v, _ := url.QueryUnescape(value)
			return v
		}
	}
	return ""
}

func shelfPath(raw string) string { u, _ := url.Parse(raw); return u.Path }

func shelfIdentities(titles []frontend.Title) []model.Metadata {
	items := make([]model.Metadata, 0, len(titles))
	for _, title := range titles {
		items = append(items, model.Metadata{RatingKey: title.Key.String()})
	}
	return items
}

func (s *Server) recoverShelf(ctx context.Context, generation string) (shelfGeneration, bool) {
	s.shelfMu.Lock()
	g, ok := s.shelfGenerations[generation]
	s.shelfMu.Unlock()
	if ok {
		return g, true
	}
	if s.runtimeDB() == nil {
		return shelfGeneration{}, false
	}
	var data string
	err := s.runtimeDB().QueryRowContext(ctx, `SELECT scope,path,keys_json,expires_at FROM plex_shelf_generations WHERE generation=? AND expires_at>=?`, generation, s.now().Unix()).Scan(&g.scope, &g.path, &data, &g.expires)
	if err != nil || json.Unmarshal([]byte(data), &g.keys) != nil {
		return shelfGeneration{}, false
	}
	return g, true
}

// shelfPageSource reads only the header of a generation that has a row for each key.
func (s *Server) shelfPageSource(ctx context.Context, generation string) (shelfGeneration, int, bool) {
	s.shelfMu.Lock()
	g, ok := s.shelfGenerations[generation]
	s.shelfMu.Unlock()
	if ok && (s.runtimeDB() == nil || g.expires >= s.now().Unix()) {
		return g, len(g.keys), strings.HasPrefix(g.scope, shelfScopePrefix)
	}
	db := s.runtimeDB()
	if db == nil {
		return shelfGeneration{}, 0, false
	}
	g = shelfGeneration{}
	var total int
	err := db.QueryRowContext(ctx, `SELECT scope,path,expires_at,member_count,hub_id,hub_section,hub_parent,hub_presentation
 FROM plex_shelf_generations WHERE generation=? AND expires_at>=?`, generation, s.now().Unix()).Scan(
		&g.scope, &g.path, &g.expires, &total, &g.hub.id, &g.hub.section, &g.hub.parent, &g.presentation)
	if err != nil || !strings.HasPrefix(g.scope, shelfScopePrefix) {
		return shelfGeneration{}, 0, false
	}
	if total < 0 {
		// The name and the library of the row stay those read above.
		kept, ok := s.recoverShelf(ctx, generation)
		if !ok {
			return shelfGeneration{}, 0, false
		}
		g.keys, g.items, total = kept.keys, kept.items, len(kept.keys)
	}
	return g, total, true
}

func (s *Server) shelfPageKeys(ctx context.Context, generation string, g shelfGeneration, start, end int) ([]frontend.RatingKey, error) {
	if start == end {
		return nil, nil
	}
	if g.keys != nil {
		return g.keys[start:end], nil
	}
	rows, err := s.runtimeDB().QueryContext(ctx, `SELECT rating_key FROM plex_shelf_members
 WHERE generation=? AND ordinal>=? AND ordinal<? ORDER BY ordinal`, generation, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]frontend.RatingKey, 0, end-start)
	for rows.Next() {
		var key frontend.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(keys) != end-start {
		return nil, frontend.ErrNotAvailable
	}
	return keys, nil
}

// Match the requested links in ordinal order, including when two keys arrive
// in a different order from the authorized generation.
func (s *Server) shelfContainsOrdered(ctx context.Context, generation string, g shelfGeneration, requested []frontend.RatingKey) bool {
	if g.keys != nil {
		remaining := g.keys
		for _, key := range requested {
			i := slices.Index(remaining, key)
			if i < 0 {
				return false
			}
			remaining = remaining[i+1:]
		}
		return true
	}
	data, err := json.Marshal(requested)
	if err != nil {
		return false
	}
	input := "SELECT key AS ordinal,value AS rating_key FROM json_each(?)"
	if frontend.PostgresDatabase(s.runtimeDB()) {
		input = "SELECT ordinal-1,CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON)) WITH ORDINALITY j(value,ordinal)"
	}
	var matched int
	err = s.runtimeDB().QueryRowContext(ctx, `WITH RECURSIVE requested(ordinal,rating_key) AS (`+input+`), matched(step,pos) AS (
 SELECT CAST(0 AS BIGINT),CAST(-1 AS BIGINT)
 UNION ALL
 SELECT m.step+1,(SELECT MIN(s.ordinal) FROM plex_shelf_members s
 WHERE s.generation=? AND s.rating_key=r.rating_key AND s.ordinal>m.pos)
 FROM matched m JOIN requested r ON r.ordinal=m.step WHERE m.pos IS NOT NULL
)
SELECT COALESCE(MAX(step),0) FROM matched WHERE pos IS NOT NULL`, string(data), generation).Scan(&matched)
	return err == nil && matched == len(requested)
}

func (s *Server) shelfTitles(ctx context.Context, pr *Request, g shelfGeneration, keys []frontend.RatingKey) ([]frontend.Title, bool) {
	titles := g.items
	if len(keys) == len(g.keys) && len(titles) == len(keys) {
		return titles, true
	}
	if len(titles) == 0 && len(keys) > 0 {
		if cached, ok := s.catalog().(frontend.CachedTitleSource); ok {
			var err error
			titles, err = cached.CachedTitles(ctx, keys)
			if err != nil {
				return nil, false
			}
		} else {
			for _, key := range keys {
				t, err := s.metadataTitle(ctx, pr, key)
				if err != nil {
					return nil, false
				}
				titles = append(titles, *t)
			}
		}
	}
	byKey := map[frontend.RatingKey]frontend.Title{}
	for _, t := range titles {
		byKey[t.Key] = t
	}
	ordered := make([]frontend.Title, 0, len(keys))
	for _, key := range keys {
		t, ok := byKey[key]
		if !ok {
			return nil, false
		}
		ordered = append(ordered, t)
	}
	return ordered, true
}

func (s *Server) shelfPageTitles(ctx context.Context, pr *Request, generation string, g shelfGeneration, start, end int) ([]frontend.Title, bool) {
	if len(g.items) == len(g.keys) && end <= len(g.items) {
		return g.items[start:end], true
	}
	keys, err := s.shelfPageKeys(ctx, generation, g, start, end)
	if err != nil {
		return nil, false
	}
	return s.shelfTitles(ctx, pr, g, keys)
}

type shelfMembershipKey struct{}

// Carry proof of snapshot admission through presentation. Only discovery and
// release gates are pinned; current content and library authorization still run.
func withShelfMembers(ctx context.Context, titles []frontend.Title) context.Context {
	members := make(map[frontend.RatingKey]frontend.Title, len(titles))
	for _, title := range titles {
		members[title.Key] = title
	}
	return context.WithValue(ctx, shelfMembershipKey{}, members)
}

func shelfMember(ctx context.Context, key frontend.RatingKey) (frontend.Title, bool) {
	titles, _ := ctx.Value(shelfMembershipKey{}).(map[frontend.RatingKey]frontend.Title)
	title, ok := titles[key]
	return title, ok
}
func shelfContainsAll(ctx context.Context, titles []frontend.Title) bool {
	if len(titles) == 0 {
		return false
	}
	for _, t := range titles {
		if _, ok := shelfMember(ctx, t.Key); !ok {
			return false
		}
	}
	return true
}

// Registered after authentication. Missing shared generations fall through to
// the current route's build; scope violations still fail current authorization.
func (s *Server) serveShelfGeneration(w http.ResponseWriter, r *http.Request) bool {
	generation := shelfToken(r.URL.RawQuery)
	if generation == "" {
		return false
	}
	g, total, ok := s.shelfPageSource(r.Context(), generation)
	if !ok {
		return false
	}
	pr := FromContext(r.Context())
	if monitoringOnlyClient(pr) && strings.HasPrefix(r.URL.Path, "/library/sections/") {
		if _, ok := s.sectionParam(w, r); !ok {
			return true
		}
	}
	scope, valid := s.shelfAuthorizationScope(r.Context(), pr)
	if !valid || g.scope != scope {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	metadata := strings.HasPrefix(r.URL.Path, "/library/metadata/")
	var requested []frontend.RatingKey
	if metadata {
		var err error
		requested, err = parseKeys(strings.TrimPrefix(r.URL.Path, "/library/metadata/"))
		if err != nil || len(requested) > total || !s.shelfContainsOrdered(r.Context(), generation, g, requested) {
			writeHTTPError(w, http.StatusNotFound)
			return true
		}
	} else if r.URL.Path != g.path &&
		!(g.hub.id != "" && r.URL.Path == "/hubs/items" && r.URL.Query().Get("identifier") == g.hub.id) {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	if g.hub.id != "" && (!metadata || pr.HasPage && r.URL.Query().Get("etherHub") != "") {
		// Item hubs use their normal presentation and visibility checks with
		// this exact snapshot. Metadata-only HubKey reads retain their path.
		*r = *r.WithContext(context.WithValue(r.Context(), routedHubShelfKey{}, routedHubShelf{generation, g, total}))
		return false
	}
	if g.hub.id != "" && !s.authorizePublishedHub(r.Context(), pr, g.hub.section, g.hub.parent, 0, frontend.Hub{}, nil) {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	start, end := pr.window(total)
	detailSubset := metadata && !pr.HasPage
	var titles []frontend.Title
	if detailSubset {
		if g.hub.id != "" && len(g.items) == 0 {
			titles, ok = s.publishedHubTitles(r.Context(), pr, requested)
		} else {
			titles, ok = s.shelfTitles(r.Context(), pr, g, requested)
		}
	} else if strings.HasPrefix(g.path, "/library/collections/") {
		titles, total, ok = s.collectionGenerationPage(r.Context(), pr, generation, g, total, start, end-start)
		start = min(start, total)
	} else {
		titles, ok = s.shelfPageTitles(r.Context(), pr, generation, g, start, end)
	}
	if !ok {
		return false
	}
	if raw, ok := strings.CutPrefix(g.path, "/library/collections/"); ok {
		if key, err := frontend.ParseRatingKey(strings.TrimSuffix(raw, "/children")); err == nil {
			titles, err = s.collectionSelectionDetails(r.Context(), key, titles)
			if err != nil {
				return false
			}
		}
	}
	if detailSubset {
		members := map[frontend.RatingKey]frontend.Title{}
		for _, t := range titles {
			members[t.Key] = t
		}
		*r = *r.WithContext(context.WithValue(r.Context(), shelfMembershipKey{}, members))
		return false // retain the existing full-detail metadata renderer and container
	}
	mc := hubContainer()
	if strings.HasPrefix(r.URL.Path, "/library/collections/") {
		key, err := keyParam(r)
		if err != nil {
			return false
		}
		c, err := s.collectionRaw(r.Context(), pr.User, key)
		if err != nil {
			return false
		}
		mc = s.collectionItemsContainer(r.Context(), c, key)
	}
	mc.Metadata = s.renderTitles(withShelfMembers(r.Context(), titles), pr, titles, renderOpts{media: true, availabilityInSQL: true})
	mc.Size = len(mc.Metadata)
	mc.SetPage(start, total)
	q := r.URL.Query()
	if q.Get(rankedShelfParam) == "1" {
		paintRankedCollection(pr, mc, start, q.Get(wideShelfParam) == "1")
	}
	s.write(w, r, mc)
	return true
}
