package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/numutil"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/textclip"
	"github.com/braedonsaunders/ether/internal/textutil"
)

// Service turns model suggestions into catalogue titles and Home hubs.
//
// Every model call runs in a background goroutine (single-flighted per
// cache key, detached from the request context, bounded by
// ServiceOptions.CallTimeout). Callers only ever wait as long as their own
// context allows:
//
//   - ThemedRows never waits: it serves the cached rows (fresh or stale, or
//     nothing yet) and starts a refresh when needed.
//   - CachedMoreLikeThis serves cached results while scheduling a refresh.
//   - MoreLikeThis and ThemedRowsSync can wait for the in-flight call until
//     ctx is done, then fall back to stale results.
//
// Failures back off (ErrorBackoff) so a dead endpoint is not hammered from
// every page view.
type Service struct {
	client  *Client
	catalog core.Catalog
	log     *slog.Logger
	ttl     time.Duration
	backoff time.Duration
	minRef  time.Duration
	timeout time.Duration
	max     int
	now     func() time.Time

	mu                  sync.Mutex
	cache               map[string]*cacheEntry
	flights             map[string]chan struct{}
	warnedRowsTruncated bool
}

type cacheEntry struct {
	hubs     []core.Hub
	titles   []core.Title
	sig      string    // input signature the value was computed from
	at       time.Time // last complete compute; zero = never
	failedAt time.Time
	retryAt  time.Time
	failures int
	err      error
}

func (e *cacheEntry) has() bool { return !e.at.IsZero() || len(e.hubs) > 0 || len(e.titles) > 0 }

func (e *cacheEntry) touched() time.Time {
	if e.failedAt.After(e.at) {
		return e.failedAt
	}
	return e.at
}

// ServiceOptions build a Service.
type ServiceOptions struct {
	Client  *Client
	Catalog core.Catalog
	Logger  *slog.Logger
	// TTL is how long results are fresh (default 6h).
	TTL time.Duration
	// MinRefresh is the minimum age before themed rows are recomputed
	// because the user's history changed (default 15m).
	MinRefresh time.Duration
	// ErrorBackoff caps the delay after consecutive failures (default 5m).
	ErrorBackoff time.Duration
	// CallTimeout bounds one background model call + resolution (default 3m).
	CallTimeout time.Duration
	// MaxEntries bounds the cache (default 1024); the least recently
	// computed entries are evicted.
	MaxEntries int
	Now        func() time.Time
}

// New builds a Service over a Client (share the Client if you also need raw Chat).
func New(opts ServiceOptions) *Service {
	if opts.TTL <= 0 {
		opts.TTL = 6 * time.Hour
	}
	if opts.MinRefresh <= 0 {
		opts.MinRefresh = 15 * time.Minute
	}
	if opts.ErrorBackoff <= 0 {
		opts.ErrorBackoff = 5 * time.Minute
	}
	if opts.CallTimeout <= 0 {
		opts.CallTimeout = 3 * time.Minute
	}
	if opts.MaxEntries <= 0 {
		opts.MaxEntries = 1024
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
		if opts.Client != nil {
			opts.Logger = opts.Client.log
		}
	}
	return &Service{
		client: opts.Client, catalog: opts.Catalog, log: opts.Logger, ttl: opts.TTL,
		backoff: opts.ErrorBackoff, minRef: opts.MinRefresh, timeout: opts.CallTimeout,
		max: opts.MaxEntries, now: opts.Now,
		cache: map[string]*cacheEntry{}, flights: map[string]chan struct{}{},
	}
}

// Enabled reports whether the underlying client is on and a catalog is wired.
// Client returns the underlying chat client (shared with Ask Ether so
// config updates propagate to both).
func (s *Service) Client() *Client { return s.client }

func (s *Service) Enabled() bool {
	return s != nil && s.client != nil && s.client.Enabled() && s.catalog != nil
}

// Chat is one completion. Language features use it for translations.
// Home recommendations keep using the cached Service methods.
func (s *Service) Chat(ctx context.Context, system, user string) (string, error) {
	if s == nil || s.client == nil {
		return "", fmt.Errorf("llm disabled")
	}
	return s.client.Chat(ctx, []Message{{Role: "system", Content: system}, {Role: "user", Content: user}}, false)
}

// Invalidate drops cached rows for a user (e.g. on an admin "refresh").
func (s *Service) Invalidate(userID int64) {
	s.mu.Lock()
	key := rowsKey(userID)
	delete(s.cache, key)
	delete(s.flights, key)
	s.mu.Unlock()
}

const systemPrompt = `You are a film and TV recommendation engine. Reply with JSON only, no prose. Only suggest real, released movies and TV shows, with their original release year. Never repeat a title the user has already watched.`

func describe(t core.Title) string {
	if t.Type == core.TypeEpisode && t.ShowTitle != "" {
		return fmt.Sprintf("%s (TV series)", t.ShowTitle)
	}
	typ := "movie"
	if t.Type == core.TypeShow {
		typ = "TV series"
	}
	parts := []string{t.Title}
	if t.Year > 0 {
		parts = append(parts, fmt.Sprintf("(%d, %s)", t.Year, typ))
	} else {
		parts = append(parts, "("+typ+")")
	}
	if len(t.Genres) > 0 {
		parts = append(parts, "- "+strings.Join(t.Genres, ", "))
	}
	return strings.Join(parts, " ")
}

// normTitle folds a title for comparison: lower case, "&" as "and",
// punctuation dropped, a leading article removed, whitespace collapsed.
func normTitle(s string) string {
	return releaseparse.NormalizeTitle(s)
}

// subtitleMatch accepts a base title only at an explicit subtitle boundary.
// Short names need an exact match even when the release year agrees.
func subtitleMatch(base, full string) bool {
	if utf8.RuneCountInString(base) < 3 {
		return false
	}
	for _, delimiter := range []string{":", " - ", "–", "—"} {
		prefix, suffix, ok := strings.Cut(full, delimiter)
		if ok && normTitle(prefix) == base && normTitle(suffix) != "" {
			return true
		}
	}
	return false
}

// matchRef picks a compatible catalogue result, allowing a one-year error
// for exact normalized names and requiring the same year for subtitle matches.
func matchRef(ref TitleRef, results []core.Title) int {
	want := normTitle(ref.Title)
	if want == "" {
		return -1
	}
	best, bestScore := -1, 0
	for i, r := range results {
		score := 0
		name, original := normTitle(r.Title), normTitle(r.OriginalTitle)
		switch {
		case name == want || original == want:
			score = 10
		case ref.Year != 0 && r.Year == ref.Year && (subtitleMatch(want, r.Title) || subtitleMatch(name, ref.Title) ||
			subtitleMatch(want, r.OriginalTitle) || subtitleMatch(original, ref.Title)):
			score = 5 // "Dune" vs "Dune: Part One" with the right year
		default:
			continue
		}
		switch {
		case ref.Year == 0 || r.Year == 0:
			score += 1
		case r.Year == ref.Year:
			score += 3
		case numutil.Abs(r.Year-ref.Year) == 1:
			score += 2
		default:
			continue // same name, different release
		}
		if score > bestScore {
			best, bestScore = i, score
		}
	}
	return best
}

// resolve turns model refs into catalogue titles via Search. Duplicates,
// excluded keys and unresolvable refs drop out.
func (s *Service) resolve(ctx context.Context, refs []TitleRef, exclude map[core.RatingKey]bool, limit int) ([]core.Title, bool) {
	complete := true
	var out []core.Title
	seen := map[core.RatingKey]bool{}
	for _, ref := range refs {
		if len(out) >= limit {
			break
		}
		if ctx.Err() != nil {
			return out, false
		}
		var types []core.MediaType
		switch strings.ToLower(strings.TrimSpace(ref.Type)) {
		case "movie", "film":
			types = []core.MediaType{core.TypeMovie}
		case "show", "tv", "series", "tv show", "tv series":
			types = []core.MediaType{core.TypeShow}
		}
		results, err := s.catalog.Search(ctx, ref.Title, types, 5)
		if err != nil {
			complete = false
			continue
		}
		i := matchRef(ref, results)
		if i < 0 {
			continue
		}
		t := results[i]
		if seen[t.Key] || exclude[t.Key] {
			continue
		}
		seen[t.Key] = true
		out = append(out, t)
	}
	return out, complete
}

var errCatalogueLookup = errors.New("Could not look up recommendations.")

// needsRefresh reports whether e (may be nil) should be recomputed for sig.
func (s *Service) needsRefresh(e *cacheEntry, sig string, now time.Time) bool {
	if e == nil {
		return true
	}
	if now.Before(e.retryAt) {
		return false
	}
	switch {
	case e.at.IsZero():
		return true
	case now.Sub(e.at) >= s.ttl:
		return true
	case sig != e.sig && now.Sub(e.at) >= s.minRef:
		return true
	}
	return false
}

// refresh starts (or joins) the background compute for key and returns a
// channel closed when it finishes. Call with s.mu held.
func (s *Service) refreshLocked(key, sig string, compute func(context.Context) ([]core.Hub, []core.Title, error)) chan struct{} {
	if ch, ok := s.flights[key]; ok {
		return ch
	}
	ch := make(chan struct{})
	s.flights[key] = ch
	go func() {
		defer close(ch)
		ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
		defer cancel()
		hubs, titles, err := compute(ctx)
		now := s.now()
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.flights[key] != ch {
			return
		}
		delete(s.flights, key)
		e := s.cache[key]
		if e == nil {
			e = &cacheEntry{}
		}
		if err != nil {
			// Partial results can fill a cold cache and use failure backoff.
			if e.at.IsZero() && (len(hubs) > 0 || len(titles) > 0) {
				e.hubs, e.titles = hubs, titles
			}
			e.failures++
			delay := 45 * time.Second << min(e.failures-1, 3)
			e.failedAt, e.err, e.retryAt = now, err, now.Add(min(delay, s.backoff))
			s.logRefreshFailure(ctx, key, e.failures, err)
		} else {
			e.hubs, e.titles, e.sig, e.at, e.failedAt, e.err = hubs, titles, sig, now, time.Time{}, nil
			e.failures, e.retryAt = 0, time.Time{}
		}
		s.cache[key] = e
		s.evictLocked()
	}()
	return ch
}

// logRefreshFailure is called with s.mu held, after checking flight ownership.
func (s *Service) logRefreshFailure(ctx context.Context, key string, failures int, err error) {
	var truncated *themedRowsTruncated
	if errors.As(err, &truncated) {
		if !s.warnedRowsTruncated {
			s.warnedRowsTruncated = true
			s.log.WarnContext(ctx, "The AI model ran out of room before returning usable themed recommendations. Choose a model with more room for replies or less thinking in AI settings. If you run the model yourself, check its reply limit.",
				"provider", truncated.provider, "model", truncated.model, "reply_token_limit", truncated.budget)
		}
		return
	}
	attrs := []slog.Attr{slog.String("key", key), slog.Int("failures", failures)}
	var providerErr *providerHTTPError
	if errors.As(err, &providerErr) {
		attrs = append(attrs, slog.Int("status", providerErr.code))
	}
	s.log.LogAttrs(ctx, slog.LevelWarn, "llm call failed", attrs...)
}

func (s *Service) evictLocked() {
	for len(s.cache) > s.max {
		var oldest string
		var oldestAt time.Time
		for k, e := range s.cache {
			if _, busy := s.flights[k]; busy {
				continue
			}
			if oldest == "" || e.touched().Before(oldestAt) {
				oldest, oldestAt = k, e.touched()
			}
		}
		if oldest == "" {
			return
		}
		delete(s.cache, oldest)
	}
}

// MoreLikeThis asks the model for titles similar to one title and resolves
// them. It waits for the model only as long as ctx allows, then returns the
// stale result (or nil) while the call finishes into the cache.
func (s *Service) MoreLikeThis(ctx context.Context, title *core.Title, limit int) ([]core.Title, error) {
	return s.moreLikeThis(ctx, title, limit, true)
}

// CachedMoreLikeThis serves the last model result while scheduling a refresh.
// Browsing a detail page must not wait for an inference request.
func (s *Service) CachedMoreLikeThis(ctx context.Context, title *core.Title, limit int) ([]core.Title, error) {
	return s.moreLikeThis(ctx, title, limit, false)
}

func (s *Service) moreLikeThis(ctx context.Context, title *core.Title, limit int, wait bool) ([]core.Title, error) {
	if !s.Enabled() {
		return nil, nil
	}
	if title == nil {
		return nil, fmt.Errorf("nil title")
	}
	if limit <= 0 {
		limit = 12
	}
	const maxRelatedAsk = 25
	limit = min(limit, maxRelatedAsk)
	ask := min(limit+4, maxRelatedAsk)
	key := fmt.Sprintf("more:%d:%d", int64(title.Key), ask)
	t := *title
	compute := func(ctx context.Context) ([]core.Hub, []core.Title, error) {
		prompt := fmt.Sprintf(`Suggest %d movies or TV shows similar to %s. Reply with JSON: {"titles":[{"title":"...","year":2000,"type":"movie","reason":"one short phrase"}]}`, ask, describe(t))
		content, err := s.client.chat(ctx, []Message{{Role: "system", Content: systemPrompt}, {Role: "user", Content: prompt}}, true)
		if err != nil && !errors.Is(err, errTruncated) {
			return nil, nil, err
		}
		exclude := map[core.RatingKey]bool{t.Key: true}
		if t.ShowKey != 0 {
			exclude[t.ShowKey] = true
		}
		refs := ParseTitles(content)
		titles, complete := s.resolve(ctx, refs, exclude, ask)
		if !complete {
			return nil, titles, errCatalogueLookup
		}
		if len(titles) == 0 {
			return nil, nil, s.noResolvedTitles("more like this", content, err, len(ParseRows(content)), len(refs))
		}
		return nil, titles, nil
	}
	entry, err := s.readCache(ctx, key, "", wait, compute)
	return slices.Clone(entry.titles[:min(limit, len(entry.titles))]), err
}

// readCache returns a snapshot of the cached value. The caller copies the
// slices it exposes. Recommendation request paths use wait=false.
func (s *Service) readCache(ctx context.Context, key, sig string, wait bool, compute func(context.Context) ([]core.Hub, []core.Title, error)) (cacheEntry, error) {
	s.mu.Lock()
	e := s.cache[key]
	if !s.needsRefresh(e, sig, s.now()) {
		value, err := cacheResult(e, nil)
		s.mu.Unlock()
		return value, err
	}
	ch := s.refreshLocked(key, sig, compute)
	if !wait {
		if e == nil || !e.has() {
			core.ReportIncompleteDetailRows(ctx)
		}
		value, err := cacheResult(e, nil)
		s.mu.Unlock()
		return value, err
	}
	s.mu.Unlock()
	select {
	case <-ch:
	case <-ctx.Done():
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return cacheResult(s.cache[key], ctx.Err())
}

// cacheResult prefers a usable value, including stale and partial results.
func cacheResult(e *cacheEntry, fallback error) (cacheEntry, error) {
	switch {
	case e != nil && e.has():
		return *e, nil
	case e != nil && e.err != nil:
		return cacheEntry{}, e.err
	default:
		return cacheEntry{}, fallback
	}
}

func rowsKey(userID int64) string { return fmt.Sprintf("rows:%d", userID) }

type rowSignature struct {
	Positive []core.RatingKey
	Negative []core.RatingKey
	Veto     []string
	Rating   string
	Limit    int
}

func rowsSig(user *core.User, seeds, dislikes []core.Title, vetoGenres []string, limit int) string {
	keys := func(titles []core.Title) []core.RatingKey {
		out := make([]core.RatingKey, len(titles))
		for i, t := range titles {
			out[i] = t.Key
		}
		return out
	}
	sig := rowSignature{
		Positive: keys(seeds), Negative: keys(dislikes),
		Veto: append([]string(nil), vetoGenres...), Limit: limit,
	}
	if user != nil {
		sig.Rating = user.MaxContentRating
	}
	data, _ := json.Marshal(sig) // All fields have built-in JSON encodings.
	return string(data)
}

// computeRows does the blocking model call + resolution for themed rows.
func (s *Service) computeRows(ctx context.Context, user core.User, seeds, dislikes []core.Title, vetoGenres []string, limit int) ([]core.Hub, error) {
	var watched []string
	exclude := map[core.RatingKey]bool{}
	for _, t := range seeds {
		watched = append(watched, describe(t))
		exclude[t.Key] = true
	}
	var avoided []string
	for _, t := range dislikes {
		avoided = append(avoided, describe(t))
		exclude[t.Key] = true
	}
	const maxTitlesPerRow = 14
	ask := min(limit, maxTitlesPerRow-4) + 4
	format := `Return only compact JSON, without explanations or Markdown: {"rows":[{"title":"theme name","titles":[["Title",2000,"movie"]]}]}. Each title is [name, original release year, "movie" or "show"].`
	var prompt string
	if len(seeds) == 0 {
		prompt = fmt.Sprintf("Create up to 3 themed rows of widely acclaimed movies and TV shows for a new viewer, each with a short evocative theme name and %d titles. %s", ask, format)
	} else {
		prompt = fmt.Sprintf("The user recently watched and enjoyed:\n- %s\n\nCreate up to 3 hyper-specific themed recommendation rows for them, each with a sharp evocative micro-genre name (like \"Slow-burn sci-fi with a twist\" or \"Competence porn: experts under pressure\") and %d titles they have not seen. Mix iconic essentials with acclaimed deeper cuts and international gems from any era rather than only obvious top-20 blockbusters. %s",
			strings.Join(watched, "\n- "), ask, format)
	}
	if len(avoided) > 0 {
		prompt += fmt.Sprintf("\n\nThey recently abandoned, disliked or passed on:\n- %s\nAvoid recommending titles with the same flaws, tone or sub-genre as those.", strings.Join(avoided, "\n- "))
	}
	if len(vetoGenres) > 0 {
		prompt += fmt.Sprintf(" Never include titles in these disliked genres: %s.", strings.Join(vetoGenres, ", "))
	}
	if user.MaxContentRating != "" {
		prompt += fmt.Sprintf(" Only include titles rated %s or milder.", user.MaxContentRating)
	}
	msgs := []Message{{Role: "system", Content: systemPrompt}, {Role: "user", Content: prompt}}
	replyCtx, cancel := s.client.completionContext(ctx)
	defer cancel()
	cfg := s.client.config()
	provider, _ := cfg.Endpoint()
	budget, effort := themedRowsBudget(provider, cfg.Model)
	budget = ownerLimit(cfg, budget)
	generation := s.client.health.begin(cfg)
	content, err := s.client.requestThemedRows(replyCtx, cfg, msgs, budget, effort, true)
	if budget > defaultChatMaxTokens && rejectsThemedOptions(err) && replyCtx.Err() == nil {
		// Some compatible endpoints reject a request above their output cap.
		budget = defaultChatMaxTokens
		content, err = s.client.requestThemedRows(replyCtx, cfg, msgs, budget, effort, true)
	}
	if err != nil && !errors.Is(err, errTruncated) {
		s.client.health.finish(generation, err)
		return nil, err
	}
	parsed := parseRows(content, err == nil)
	hubs, complete := s.resolveThemedRows(ctx, parsed, exclude, limit)
	if retryBudget := ownerLimit(cfg, budget*2); retryBudget > budget && len(hubs) == 0 && errors.Is(err, errTruncated) && replyCtx.Err() == nil {
		// A second attempt shares the original deadline. The prompt and parser
		// still expect JSON, even without a provider-enforced format.
		retryContent, retryErr := s.client.requestThemedRows(replyCtx, cfg, msgs, retryBudget, effort, false)
		if retryErr == nil || errors.Is(retryErr, errTruncated) {
			content, err, budget = retryContent, retryErr, retryBudget
			parsed = parseRows(content, err == nil)
			hubs, complete = s.resolveThemedRows(ctx, parsed, exclude, limit)
		}
	}
	if !complete {
		s.client.health.finish(generation, err)
		return hubs, errCatalogueLookup
	}
	if len(hubs) > 0 {
		s.client.health.finish(generation, nil)
		return hubs, nil
	}
	if errors.Is(err, errTruncated) {
		failure := &themedRowsTruncated{provider: provider.ID, model: cfg.Model, budget: budget}
		s.client.health.finish(generation, failure)
		return nil, failure
	}
	s.client.health.finish(generation, nil)
	nrefs := 0
	for _, row := range parsed {
		nrefs += len(row.Titles)
	}
	return nil, s.noResolvedTitles("themed rows", content, nil, len(parsed), nrefs)
}

func (s *Service) resolveThemedRows(ctx context.Context, rows []ThemedRow, exclude map[core.RatingKey]bool, limit int) ([]core.Hub, bool) {
	var hubs []core.Hub
	complete := true
	ids := map[string]bool{}
	for _, row := range rows {
		items, rowComplete := s.resolve(ctx, row.Titles, exclude, limit)
		complete = complete && rowComplete
		if len(items) == 0 {
			continue
		}
		title := strings.TrimSpace(row.Title)
		if title == "" {
			title = "Picked for You"
		}
		base := "llm." + slug(title)
		id := base
		for suffix := 2; ids[id]; suffix++ {
			id = fmt.Sprintf("%s-%d", base, suffix)
		}
		ids[id] = true
		hubs = append(hubs, core.Hub{
			ID: id, Title: title, Context: "hub.home.llm", Style: "shelf", Promoted: true, Items: items,
		})
	}
	return hubs, complete
}

func (s *Service) noResolvedTitles(feature, content string, replyErr error, rows, refs int) error {
	s.log.Warn("llm reply produced no catalogue titles", "feature", feature,
		"truncated", errors.Is(replyErr, errTruncated), "rows", rows, "refs", refs, "resolved", 0,
		"head", textclip.Bytes(content, 300))
	return fmt.Errorf("llm %s: no resolvable titles in model output", feature)
}

func (s *Service) rowsCompute(deadline time.Time, user *core.User, seeds, dislikes []core.Title, vetoGenres []string, limit int) func(context.Context) ([]core.Hub, []core.Title, error) {
	var u core.User
	if user != nil {
		u = *user
	}
	seedsCopy := append([]core.Title(nil), seeds...)
	dislikesCopy := append([]core.Title(nil), dislikes...)
	vetoCopy := append([]string(nil), vetoGenres...)
	return func(ctx context.Context) ([]core.Hub, []core.Title, error) {
		if !deadline.IsZero() {
			// Respect the builder's budget even though refreshes are detached.
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, deadline)
			defer cancel()
		}
		hubs, err := s.computeRows(ctx, u, seedsCopy, dislikesCopy, vetoCopy, limit)
		return hubs, nil, err
	}
}

// CachedHomePickKeys reads the viewer's existing Home suggestions without
// starting generation, resolving titles or falling back to another viewer.
func (s *Service) CachedHomePickKeys(viewerID int64) map[core.RatingKey]bool {
	if viewerID <= 0 || !s.Enabled() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.cache[rowsKey(viewerID)]
	if entry == nil || !entry.has() {
		return nil
	}
	keys := make(map[core.RatingKey]bool)
	for _, hub := range entry.hubs {
		for _, title := range hub.Items {
			keys[title.Key] = true
		}
	}
	return keys
}

// ThemedRows never blocks: it returns the user's cached rows (fresh or
// stale) and kicks off a background refresh when they are missing, expired,
// or were computed from different seeds more than MinRefresh ago. This is
// the shape the Home screen wants.
func (s *Service) ThemedRows(ctx context.Context, user *core.User, seeds []core.Title, limit int) ([]core.Hub, error) {
	return s.themedRows(ctx, user, seeds, nil, nil, limit, false)
}

// ThemedRowsSync is ThemedRows that waits (until ctx is done) for a needed
// refresh — for admin previews and warm-up jobs, not request paths.
func (s *Service) ThemedRowsSync(ctx context.Context, user *core.User, seeds []core.Title, limit int) ([]core.Hub, error) {
	return s.ThemedRowsContrastiveSync(ctx, user, seeds, nil, nil, limit)
}

// ThemedRowsContrastiveSync is ThemedRowsSync with negative evidence
// (abandoned/ignored titles and disliked genres) so the model steers away
// from what the viewer bounced off.
func (s *Service) ThemedRowsContrastiveSync(ctx context.Context, user *core.User, seeds, dislikes []core.Title, vetoGenres []string, limit int) ([]core.Hub, error) {
	return s.themedRows(ctx, user, seeds, dislikes, vetoGenres, limit, true)
}

func (s *Service) themedRows(ctx context.Context, user *core.User, seeds, dislikes []core.Title, vetoGenres []string, limit int, wait bool) ([]core.Hub, error) {
	if !s.Enabled() {
		return nil, nil
	}
	if limit <= 0 {
		limit = 12
	}
	key := rowsKey(userID(user))
	sig := rowsSig(user, seeds, dislikes, vetoGenres, limit)
	var deadline time.Time
	if wait {
		deadline, _ = ctx.Deadline()
	}
	entry, err := s.readCache(ctx, key, sig, wait, s.rowsCompute(deadline, user, seeds, dislikes, vetoGenres, limit))
	hubs := slices.Clone(entry.hubs)
	for i := range hubs {
		items := hubs[i].Items
		hubs[i].Items = slices.Clone(items[:min(limit, len(items))])
	}
	return hubs, err
}

func userID(u *core.User) int64 {
	if u == nil {
		return 0
	}
	return u.ID
}

func slug(s string) string {
	return textutil.Slug(s, "row", 40)
}

// UpdateConfig applies new endpoint/model credentials and invalidates results
// computed with previous settings. An old in-flight call cannot refill them.
func (s *Service) UpdateConfig(cfg config.LLM) {
	if s == nil || s.client == nil {
		return
	}
	eff := cfg.Effective()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.client.mu.RLock()
	same := s.client.cfg == eff
	s.client.mu.RUnlock()
	if same {
		return
	}
	s.client.UpdateConfig(eff)
	s.warnedRowsTruncated = false
	s.cache = map[string]*cacheEntry{}
	s.flights = map[string]chan struct{}{}
}
