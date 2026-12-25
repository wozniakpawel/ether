package plex

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const publishedHubRevisionParam = "etherRowRevision"

type publishedHubPresentation struct {
	Hub        frontend.Hub
	Key        string
	Section    int
	Plain      bool
	Included   bool
	NoPromoted bool
}

// hubShelfContext binds the ordinary shelf snapshot to the hub's listing URL
// and to the same presentation used by its continuation handler.
func hubShelfContext(hs hubSpec, hc hubCtx) (frontend.Hub, hubCtx, bool) {
	h := hs.Hub
	listing := hs.key
	if listing == "" {
		listing = hubItemsKey(h, hc)
	}
	link, err := url.Parse(listing)
	if err != nil {
		return h, hc, false
	}
	id, ok := strings.CutPrefix(link.Path, "/hubs/items/")
	if !ok || h.Key != 0 {
		return h, hc, false
	}
	h.ID = id
	if section, _ := strconv.Atoi(link.Query().Get("contentDirectoryID")); section > 0 {
		hc.section = section
	}
	row := h
	row.Items, row.Backfill, row.PublishedItems, row.More = nil, nil, nil, false
	hc.publication = &publishedHubPresentation{Hub: row, Key: hs.key, Plain: hs.plain, Included: hs.included, NoPromoted: hs.noPromoted}
	if hs.renderSec != nil {
		hc.publication.Section = hs.renderSec.ID
	}
	hc.shelfPath = link.Path
	return h, hc, true
}

type routedHubShelfKey struct{}

type routedHubShelf struct {
	generation string
	source     shelfGeneration
	total      int
}

// Older links include the time the publisher offered the generation. They
// still resolve by content hash after the rollout.
func hubRevisionGeneration(revision string) string {
	_, generation, found := strings.Cut(revision, ".")
	if found {
		return generation
	}
	return revision
}

func (s *Server) localPublishedHub(scope, id, generation string, parent frontend.RatingKey, sections []int) emittedHub {
	now := s.now()
	section := 0
	if len(sections) == 1 {
		section = sections[0]
	}
	s.emittedHubMu.Lock()
	defer s.emittedHubMu.Unlock()
	if generation != "" {
		return s.emittedHubs[scope+"|"+id+"|"+generation]
	}
	var entry emittedHub
	for key, current := range s.emittedHubs {
		if !current.spec.publishedMembership || !strings.HasPrefix(key, scope+"|") ||
			current.spec.ID != id || !now.Before(current.expires) || (parent != 0 && current.related != parent) ||
			(current.section != 0 && len(sections) > 0 && !containsInt(sections, current.section)) {
			continue
		}
		sameSection := current.section == section
		entrySameSection := entry.section == section
		if entry.serial == 0 || sameSection && !entrySameSection || sameSection == entrySameSection && current.serial > entry.serial {
			entry = current
		}
	}
	return entry
}

func (s *Server) authorizePublishedHub(ctx context.Context, pr *Request, section int, parent, requestedParent frontend.RatingKey, hub frontend.Hub, sections []int) bool {
	return (section == 0 || (len(sections) == 0 || containsInt(sections, section)) && s.canSeeSectionCtx(ctx, pr.User, section)) &&
		(requestedParent == 0 || parent == requestedParent) &&
		(parent == 0 || s.relatedSourceVisible(ctx, pr, parent)) &&
		(section != 0 || s.hubInSections(ctx, hub, sections))
}

func (s *Server) readPublishedHub(ctx context.Context, pr *Request, id, revision, metadataID string, sections []int, paging bool) (hubSpec, bool, error) {
	scope, valid := s.shelfAuthorizationScope(ctx, pr)
	if !valid {
		return hubSpec{}, false, frontend.ErrNotFound
	}
	generation := hubRevisionGeneration(revision)
	parent, _ := frontend.ParseRatingKey(metadataID)
	var g shelfGeneration
	var total int
	if generation != "" {
		var ok bool
		if routed, matched := ctx.Value(routedHubShelfKey{}).(routedHubShelf); matched && routed.generation == generation {
			g, total, ok = routed.source, routed.total, true
		} else {
			g, total, ok = s.shelfPageSource(ctx, generation)
		}
		if !ok || g.hub.id == "" {
			return hubSpec{}, false, nil
		}
		if g.hub.id != id || g.scope != scope {
			return hubSpec{}, false, frontend.ErrNotFound
		}
	} else {
		db := s.runtimeDB()
		if db == nil {
			entry := s.localPublishedHub(scope, id, "", parent, sections)
			if entry.spec.publishedMembership {
				return s.pageLocalPublishedHub(ctx, pr, entry, parent, sections, paging)
			}
			return hubSpec{}, false, nil
		}
		query := `SELECT generation, hub_section, hub_parent, hub_presentation, member_count
 FROM plex_shelf_generations WHERE scope=? AND hub_id=? AND hub_id<>'' AND expires_at>=?`
		args := []any{scope, id, s.now().Unix()}
		if parent != 0 {
			query += " AND hub_parent=?"
			args = append(args, parent)
		}
		if len(sections) > 0 {
			query += " AND (hub_section=0 OR hub_section IN (" + strings.TrimSuffix(strings.Repeat("?,", len(sections)), ",") + "))"
			for _, section := range sections {
				args = append(args, section)
			}
		}
		preferred := 0
		if len(sections) == 1 {
			preferred = sections[0]
		}
		query += " ORDER BY CASE WHEN hub_section=? THEN 0 ELSE 1 END, hub_published_at DESC, generation DESC LIMIT 1"
		args = append(args, preferred)
		err := db.QueryRowContext(ctx, query, args...).Scan(&generation, &g.hub.section, &g.hub.parent, &g.presentation, &total)
		if errors.Is(err, sql.ErrNoRows) {
			return hubSpec{}, false, nil
		}
		if err != nil {
			return hubSpec{}, false, err
		}
		if total < 0 {
			recovered, ok := s.recoverShelf(ctx, generation)
			if !ok {
				return hubSpec{}, false, nil
			}
			g.items, g.keys, total = recovered.items, recovered.keys, len(recovered.keys)
		}
	}

	var presentation publishedHubPresentation
	if err := json.Unmarshal([]byte(g.presentation), &presentation); err != nil {
		return hubSpec{}, false, err
	}
	if !s.authorizePublishedHub(ctx, pr, g.hub.section, g.hub.parent, parent, presentation.Hub, sections) {
		return hubSpec{}, false, frontend.ErrNotFound
	}
	hs := hubSpec{
		Hub: presentation.Hub, key: presentation.Key, plain: presentation.Plain, included: presentation.Included,
		noPromoted: presentation.NoPromoted, membershipChecked: true, publishedMembership: true, publishedParent: g.hub.parent,
	}
	renderSection := presentation.Section
	if renderSection == 0 {
		renderSection = g.hub.section
	}
	if renderSection != 0 {
		sec, ok := s.sectionByIDCtx(ctx, renderSection)
		if !ok || !s.canSeeSectionCtx(ctx, pr.User, sec.ID) {
			return hubSpec{}, false, frontend.ErrNotFound
		}
		hs.renderSec = &sec
		ctx = s.withSectionVisibilityScope(ctx, sec, pr.User)
	}
	start, end := 0, total
	if paging {
		start, end = pr.window(total)
		hs.listingTotal = &total
	}
	if len(g.items) == total {
		hs.Items = slices.Clone(g.items[start:end])
		return hs, true, nil
	}
	keys, err := s.shelfPageKeys(ctx, generation, g, start, end)
	if errors.Is(err, frontend.ErrNotAvailable) {
		// A new publication can prune a superseded cut between the header
		// and ordinal reads. Use the current source in that case.
		return hubSpec{}, false, nil
	}
	if err != nil {
		return hubSpec{}, false, err
	}
	items, ok := s.publishedHubTitles(ctx, pr, keys)
	if !ok {
		return hubSpec{}, false, nil
	}
	hs.Items = items
	return hs, true, nil
}

func (s *Server) pageLocalPublishedHub(ctx context.Context, pr *Request, entry emittedHub, parent frontend.RatingKey, sections []int, paging bool) (hubSpec, bool, error) {
	hs := entry.spec
	if !s.authorizePublishedHub(ctx, pr, entry.section, entry.related, parent, hs.Hub, sections) {
		return hubSpec{}, false, frontend.ErrNotFound
	}
	if paging {
		total := len(hs.Items)
		start, end := pr.window(total)
		hs.Items, hs.listingTotal = hs.Items[start:end], &total
	}
	hs.Items = slices.Clone(hs.Items)
	return hs, true, nil
}

func (s *Server) publishedHubTitles(ctx context.Context, pr *Request, keys []frontend.RatingKey) ([]frontend.Title, bool) {
	var catalogue, kinds []frontend.RatingKey
	for _, key := range keys {
		if s.isExpKindKey(key) {
			kinds = append(kinds, key)
		} else {
			catalogue = append(catalogue, key)
		}
	}
	items, ok := s.shelfTitles(ctx, pr, shelfGeneration{}, catalogue)
	if !ok {
		return nil, false
	}
	if len(kinds) == 0 {
		return items, true
	}
	byKey := s.kindItemsBatch(frontend.WithNoContainerExpand(ctx), pr, kinds)
	if len(byKey) != len(kinds) {
		return nil, false
	}
	out := make([]frontend.Title, 0, len(keys))
	for _, key := range keys {
		if title, ok := byKey[key]; ok {
			out = append(out, title)
		} else {
			out = append(out, items[0])
			items = items[1:]
		}
	}
	return out, true
}

func (s *Server) resolvePublishedHub(ctx context.Context, pr *Request, id, revision, metadataID string, sections []int, paging bool) (hubSpec, bool, error) {
	if hs, ok, err := s.readPublishedHub(ctx, pr, id, revision, metadataID, sections, paging); ok || err != nil {
		return hs, ok, err
	}
	if revision != "" {
		// A content address missing from both caches can be served by
		// recomputing the row. Equal content reproduces the linked slice;
		// changed content gets its own total and order.
		return s.currentHubPage(ctx, pr, id, sections, metadataID, paging)
	}
	// Promoted rows also expose a library-suffixed identifier. Its key may
	// still have been published under the producer ID for the same section.
	if base, library, scoped := strings.Cut(id, "@"); scoped {
		if lib, err := strconv.ParseInt(library, 10, 64); err == nil {
			if sec, ok := s.sectionForLibraryCtx(ctx, frontend.LibraryID(lib)); ok &&
				(len(sections) == 0 || containsInt(sections, sec.ID)) {
				sections = []int{sec.ID}
				if hs, ok, err := s.readPublishedHub(ctx, pr, base, "", metadataID, sections, paging); ok || err != nil {
					return hs, ok, err
				}
			}
		}
	}
	// A legacy direct link may precede the first publication of a row.
	return s.currentHubPage(ctx, pr, id, sections, metadataID, paging)
}
