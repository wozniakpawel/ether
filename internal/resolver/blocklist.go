package resolver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Blocklist sources.
const (
	BlockAuto  = "auto"  // health checks and playback failover (MarkBad)
	BlockOwner = "owner" // the owner blocked it
)

// BlockEntry is one blocklisted release. Manual (owner) entries are never
// expired by retention pruning.
type BlockEntry struct {
	ReleaseID string         `json:"releaseId"`
	ContentID string         `json:"-"`
	Name      string         `json:"name,omitempty"`
	Indexer   string         `json:"indexer,omitempty"`
	TitleKey  core.RatingKey `json:"titleKey,string"`
	TitleName string         `json:"titleName,omitempty"`
	Reason    string         `json:"reason"`
	Source    string         `json:"source"`
	Manual    bool           `json:"manual"`
	CreatedAt time.Time      `json:"createdAt"`
	UpdatedAt time.Time      `json:"updatedAt"`
	Health    *HealthResult  `json:"health,omitempty"`
}

// BlockFilter narrows Blocklist. Zero values match everything.
type BlockFilter struct {
	TitleKey core.RatingKey
	Source   string // BlockAuto or BlockOwner
	Query    string // substring of the release or title name
	Limit    int    // default 100, at most 500
	Offset   int
}

// blockEntryFor builds a blocklist row, naming the release and title from
// recent search results (or a pin) when known.
func (s *Service) blockEntryFor(releaseID, reason string, manual bool) BlockEntry {
	contentKeys := s.idContentKeys(releaseID)
	e := BlockEntry{
		ReleaseID: releaseID,
		ContentID: preferredContentKey(contentKeys),
		Reason:    reason,
		Source:    BlockAuto,
		Manual:    manual,
	}
	if manual {
		e.Source = BlockOwner
	}
	s.con.mu.Lock()
	if r, ok := s.con.recent[releaseID]; ok {
		e.Name, e.Indexer, e.TitleKey, e.TitleName = r.rel.Name, r.rel.Indexer, r.titleKey, r.titleName
	} else {
		for _, p := range s.con.pins {
			if p.Release.ID == releaseID {
				e.Name, e.Indexer, e.TitleKey, e.TitleName = p.Release.Name, p.Release.Indexer, p.TitleKey, p.TitleName
				break
			}
		}
	}
	if s.db == nil {
		now := s.now()
		prev, had := s.con.blocks[releaseID]
		e.CreatedAt, e.UpdatedAt = now, now
		if had { // merge as persistBad's upsert does
			e.CreatedAt = prev.CreatedAt
			if prev.Manual && !manual {
				e.Reason, e.Source, e.Manual = prev.Reason, prev.Source, true
			}
			if e.ContentID == "" {
				e.ContentID = prev.ContentID
			}
			if e.Name == "" {
				e.Name = prev.Name
			}
			if e.Indexer == "" {
				e.Indexer = prev.Indexer
			}
			if e.TitleKey == 0 {
				e.TitleKey, e.TitleName = prev.TitleKey, prev.TitleName
			}
		}
		s.con.blocks[releaseID] = e
	}
	s.con.mu.Unlock()
	return e
}

// BlockRequest describes a release the owner blocks. Name, Indexer and
// TitleName are filled from recent search results when empty.
type BlockRequest struct {
	ReleaseID string
	Name      string
	Indexer   string
	TitleKey  core.RatingKey
	TitleName string
}

// Block puts a release on the blocklist on the owner's behalf (manual).
// Resolve never picks it again until it is unblocked.
func (s *Service) Block(ctx context.Context, req BlockRequest, reason string) (BlockEntry, error) {
	return s.block(ctx, req, reason, nil)
}

// BlockAndQueueCleanup saves the block and each cache node's pending cleanup
// together so a server restart cannot lose the request after the block lands.
func (s *Service) BlockAndQueueCleanup(ctx context.Context, req BlockRequest, reason string, nodes []string) (BlockEntry, error) {
	return s.block(ctx, req, reason, nodes)
}

func (s *Service) block(ctx context.Context, req BlockRequest, reason string, nodes []string) (BlockEntry, error) {
	if req.ReleaseID == "" {
		return BlockEntry{}, fmt.Errorf("resolver: empty release id")
	}
	s.con.pinActions.Lock()
	defer s.con.pinActions.Unlock()
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "blocked by owner"
	}
	if req.TitleKey != 0 {
		if rel, ok := s.LookupRelease(req.ReleaseID); ok {
			s.rememberTitleFor(rel, req.TitleKey)
		}
	}
	if req.TitleKey == 0 {
		s.con.mu.Lock()
		recent := s.con.recent[req.ReleaseID]
		s.con.mu.Unlock()
		req.TitleKey = recent.titleKey
	}
	if req.TitleKey != 0 {
		rel, ok := s.LookupRelease(req.ReleaseID)
		if !ok {
			rel = core.Release{ID: req.ReleaseID, Name: req.Name, Indexer: req.Indexer}
		}
		if pin, ok := s.PinFor(req.TitleKey); ok && (pin.Release.ID == rel.ID || (pin.Release.EffectiveContentID() != "" && pin.Release.EffectiveContentID() == rel.EffectiveContentID())) {
			if _, err := s.Unpin(ctx, req.TitleKey); err != nil {
				return BlockEntry{}, err
			}
		}
		if err := s.RejectRelease(ctx, req.TitleKey, rel); err != nil {
			return BlockEntry{}, err
		}
	}

	contentKeys := s.idContentKeysDB(ctx, req.ReleaseID)
	mark := badMark{reason: reason, at: s.now(), manual: true}
	s.mu.Lock()
	s.bad[req.ReleaseID] = mark
	s.markBadContentLocked(contentKeys, mark)
	s.mu.Unlock()
	if err := s.forgetVerifiedWithContent(ctx, req.ReleaseID, contentKeys...); err != nil {
		return BlockEntry{}, err
	}
	e := s.blockEntryFor(req.ReleaseID, reason, true)
	if e.ContentID == "" {
		e.ContentID = preferredContentKey(contentKeys)
	}
	if e.Name == "" {
		e.Name = req.Name
	}
	if e.Indexer == "" {
		e.Indexer = req.Indexer
	}
	if req.TitleKey != 0 {
		e.TitleKey = req.TitleKey
	}
	if req.TitleName != "" {
		e.TitleName = req.TitleName
	}
	if s.db == nil {
		s.con.mu.Lock()
		s.con.blocks[req.ReleaseID] = e
		s.con.mu.Unlock()
		s.emitReleaseBlocklisted(e, BlockOwner)
		return e, nil
	}
	var err error
	if len(nodes) > 0 {
		err = s.persistBlockWithCleanup(ctx, e, nodes)
	} else {
		err = s.persistBad(ctx, e)
	}
	if err != nil {
		return BlockEntry{}, err
	}
	saved, err := s.blockEntry(ctx, req.ReleaseID)
	if err == nil {
		s.emitReleaseBlocklisted(saved, BlockOwner)
	}
	return saved, err
}

func (s *Service) blockEntry(ctx context.Context, id string) (BlockEntry, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+blockColumns+` FROM resolver_bad WHERE release_id=?`, id)
	e, err := scanBlock(row)
	if errors.Is(err, sql.ErrNoRows) {
		return BlockEntry{}, core.ErrNotFound
	}
	return e, err
}

// Unblock removes a release from the blocklist (whatever its source) and
// forgets its verified health, so the next resolution checks it afresh;
// the title's availability cool-off is cleared too. It returns the
// removed entry, or core.ErrNotFound.
//
// Unblock is the owner's action (pinning shares the rest but not this):
// the vault also forgets a rejected verdict on the content the release id
// names, so that content may be downloaded again, and resets the health of
// the stored records the id names (a Dead proved on these providers
// included), so the next Play checks them afresh from their stored bytes;
// both even without a blocklist entry.
func (s *Service) Unblock(ctx context.Context, releaseID string) (BlockEntry, error) {
	e, err := s.unblock(ctx, releaseID, nil, 0)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return e, err
	}
	changed := false
	if s.forgetRejected != nil {
		n, ferr := s.forgetRejected(ctx, releaseID)
		if ferr != nil {
			return e, ferr
		}
		changed = n > 0
	}
	if r, ok := s.vault.(vault.HealthReset); ok {
		keys, rerr := r.ResetReleaseHealth(ctx, releaseID)
		if rerr != nil {
			return e, rerr
		}
		changed = changed || len(keys) > 0
	}
	if changed && errors.Is(err, core.ErrNotFound) {
		return BlockEntry{ReleaseID: releaseID, Source: BlockAuto}, nil
	}
	return e, err
}

func (s *Service) unblock(ctx context.Context, releaseID string, contentKeys []string, titleKey core.RatingKey) (BlockEntry, error) {
	if titleKey == 0 {
		if err := s.forgetRejection(ctx, releaseID); err != nil {
			return BlockEntry{}, err
		}
	}
	for _, k := range s.idContentKeysDB(ctx, releaseID) {
		contentKeys = appendUniqueKey(contentKeys, k)
	}
	s.con.mu.Lock()
	memEntry := s.con.blocks[releaseID]
	s.con.mu.Unlock()
	keepOtherTitle := titleKey != 0 && memEntry.Manual && memEntry.TitleKey != 0 && memEntry.TitleKey != titleKey
	s.mu.Lock()
	mark, had := s.bad[releaseID]
	reason := mark.reason
	if !keepOtherTitle {
		delete(s.bad, releaseID)
	}
	for _, k := range contentKeys {
		delete(s.badContent, k)
	}
	s.mu.Unlock()
	s.con.mu.Lock()
	delete(s.con.checks, releaseID)
	e, inMem := s.con.blocks[releaseID]
	if keepOtherTitle {
		e, inMem, had = BlockEntry{}, false, false
	} else {
		delete(s.con.blocks, releaseID)
	}
	if e.ContentID != "" {
		contentKeys = appendUniqueKey(contentKeys, e.ContentID)
	}
	s.con.mu.Unlock()
	var unblockedIDs []string
	if s.db != nil {
		// Explicit blocks for another title stay in force for that title.
		where := ""
		var scoped []any
		if titleKey != 0 {
			where = " AND (manual=0 OR rating_key=0 OR rating_key=?)"
			scoped = []any{int64(titleKey)}
		}
		row := s.db.QueryRowContext(ctx, `DELETE FROM resolver_bad WHERE release_id=?`+where+` RETURNING `+blockColumns, append([]any{releaseID}, scoped...)...)
		got, err := scanBlock(row)
		switch {
		case err == nil:
			e, inMem = got, true
			if got.ContentID != "" {
				contentKeys = appendUniqueKey(contentKeys, got.ContentID)
			}
			s.notify("bad:" + releaseID)
		case !errors.Is(err, sql.ErrNoRows):
			return BlockEntry{}, err
		case titleKey != 0:
			if mark.manual {
				e, inMem, had = BlockEntry{}, false, false
				defer s.reloadBad(ctx, releaseID)
			}
		}
		for _, k := range contentKeys {
			if k == "" {
				continue
			}
			rows, derr := s.db.QueryContext(ctx, `DELETE FROM resolver_bad WHERE content_id=?`+where+` RETURNING release_id, manual`, append([]any{k}, scoped...)...)
			if derr != nil {
				return BlockEntry{}, derr
			}
			{
				var otherIDs []string
				for rows.Next() {
					var oid string
					var manual int
					if err := rows.Scan(&oid, &manual); err != nil {
						rows.Close()
						return BlockEntry{}, err
					}
					otherIDs = append(otherIDs, oid)
					if manual != 0 {
						e.Source, inMem = BlockOwner, true
					}
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return BlockEntry{}, err
				}
				if len(otherIDs) > 0 {
					s.mu.Lock()
					for _, oid := range otherIDs {
						delete(s.bad, oid)
					}
					s.mu.Unlock()
					for _, oid := range otherIDs {
						unblockedIDs = appendUniqueKey(unblockedIDs, oid)
						s.notify("bad:" + oid)
					}
				}
			}
		}
	}
	s.mu.Lock()
	for _, k := range contentKeys {
		delete(s.badContent, k)
	}
	s.mu.Unlock()
	if err := s.forgetVerifiedWithContent(ctx, releaseID, slices.Concat(contentKeys, unblockedIDs)...); err != nil {
		return e, err
	}
	s.forgetFailedGrabs(ctx, append(append([]string(nil), contentKeys...), releaseID))
	if urlKey, nzbHash, contentID := s.usenetKeysForReleaseID(releaseID, contentKeys); urlKey != "" || nzbHash != "" || contentID != "" {
		s.usenetVerdicts.Delete(urlKey, nzbHash, contentID)
	}
	if !inMem {
		if !had {
			return BlockEntry{}, core.ErrNotFound
		}
		e = BlockEntry{ReleaseID: releaseID, Reason: reason, Source: BlockAuto}
		if mark.manual {
			e.Source = BlockOwner
		}
	}
	if e.TitleKey != 0 {
		if err := s.forgetAvailability(ctx, e.TitleKey); err != nil {
			return e, err
		}
	}
	return e, nil
}

const blockColumns = `release_id, content_id, reason, created_at, name, indexer, rating_key, title_name, source, manual, updated_at`

type rowScanner interface{ Scan(...any) error }

func scanBlock(r rowScanner) (BlockEntry, error) {
	var e BlockEntry
	var created, updated, key int64
	var manual int
	if err := r.Scan(&e.ReleaseID, &e.ContentID, &e.Reason, &created, &e.Name, &e.Indexer, &key, &e.TitleName, &e.Source, &manual, &updated); err != nil {
		return BlockEntry{}, err
	}
	e.TitleKey = core.RatingKey(key)
	e.Manual = manual == 1
	e.CreatedAt = time.Unix(created, 0)
	if updated == 0 {
		updated = created
	}
	e.UpdatedAt = time.Unix(updated, 0)
	return e, nil
}

// Blocklist lists blocklisted releases, most recently marked first, with
// the total matching count.
func (s *Service) Blocklist(ctx context.Context, f BlockFilter) ([]BlockEntry, int, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	if f.Limit > 500 {
		f.Limit = 500
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	if s.db == nil {
		return s.annotateBlocklistHealth(ctx, s.memBlocklist(f)), s.memBlocklistTotal(f), nil
	}
	var where []string
	var args []any
	if f.TitleKey != 0 {
		where = append(where, "rating_key=?")
		args = append(args, int64(f.TitleKey))
	}
	if f.Source != "" {
		where = append(where, "source=?")
		args = append(args, f.Source)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		d := store.DialectOf(s.db)
		pat := likePattern(q)
		where = append(where, `(`+store.FoldLikeSQL(d, "name", pat)+` OR `+store.FoldLikeSQL(d, "title_name", pat)+` OR `+store.FoldLikeSQL(d, "release_id", pat)+`)`)
		args = append(args, pat, pat, pat)
	}
	cond := ""
	if len(where) > 0 {
		cond = " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM resolver_bad`+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+blockColumns+` FROM resolver_bad`+cond+
		` ORDER BY updated_at DESC, created_at DESC, release_id LIMIT ? OFFSET ?`, append(args, f.Limit, f.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []BlockEntry{}
	for rows.Next() {
		e, err := scanBlock(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, e)
	}
	return s.annotateBlocklistHealth(ctx, out), total, rows.Err()
}

func (s *Service) annotateBlocklistHealth(ctx context.Context, entries []BlockEntry) []BlockEntry {
	for i := range entries {
		entry := &entries[i]
		entry.Health = s.consoleHealth(ctx, core.Release{ID: entry.ReleaseID}, entry.Reason, true)
	}
	return entries
}

func (s *Service) memBlocklistAll(f BlockFilter) []BlockEntry {
	s.mu.RLock()
	now := s.now()
	ids := make(map[string]string, len(s.bad))
	for id, m := range s.bad {
		if m.live(now) {
			ids[id] = m.reason
		}
	}
	s.mu.RUnlock()
	s.con.mu.Lock()
	defer s.con.mu.Unlock()
	q := strings.ToLower(strings.TrimSpace(f.Query))
	var out []BlockEntry
	for id, reason := range ids {
		e, ok := s.con.blocks[id]
		if !ok {
			e = BlockEntry{ReleaseID: id, Reason: reason, Source: BlockAuto}
		}
		if f.TitleKey != 0 && e.TitleKey != f.TitleKey || f.Source != "" && e.Source != f.Source {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(e.Name+" "+e.TitleName+" "+e.ReleaseID), q) {
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ReleaseID < out[j].ReleaseID
	})
	return out
}

func (s *Service) memBlocklist(f BlockFilter) []BlockEntry {
	all := s.memBlocklistAll(f)
	if f.Offset >= len(all) {
		return []BlockEntry{}
	}
	all = all[f.Offset:]
	if len(all) > f.Limit {
		all = all[:f.Limit]
	}
	return all
}

func (s *Service) memBlocklistTotal(f BlockFilter) int { return len(s.memBlocklistAll(f)) }

var (
	_ core.ReleaseBlockChecker      = (*Service)(nil)
	_ core.ReleaseBatchBlockChecker = (*Service)(nil)
)

func (s *Service) ReleaseBlocked(ctx context.Context, id string) (bool, error) {
	if s.isBad(id) {
		return true, nil
	}
	if s.db == nil {
		return false, nil
	}
	e, err := s.blockEntry(ctx, id)
	if err == nil {
		if e.Manual || s.now().Sub(e.UpdatedAt) < badRetention {
			return true, nil
		}
	} else if !errors.Is(err, core.ErrNotFound) {
		return false, err
	}
	contentKeys, err := s.idContentKeysDBErr(ctx, id)
	if err != nil {
		return false, err
	}
	for _, k := range contentKeys {
		if k == "" {
			continue
		}
		var manual int
		var created, updated int64
		qerr := s.db.QueryRowContext(ctx,
			`SELECT manual, created_at, updated_at FROM resolver_bad WHERE content_id=? ORDER BY manual DESC, updated_at DESC LIMIT 1`,
			k).Scan(&manual, &created, &updated)
		if qerr == nil {
			if updated == 0 {
				updated = created
			}
			if manual == 1 || s.now().Sub(time.Unix(updated, 0)) < badRetention {
				return true, nil
			}
		} else if !errors.Is(qerr, sql.ErrNoRows) {
			return false, qerr
		}
	}
	return false, nil
}

// ReleasesBlocked checks a batch of release IDs against the in-memory bad marks
// and durable resolver_bad table (including cross-indexer content identities).
// Every non-empty input ID is populated in the returned map (true when blocked,
// false otherwise).
func (s *Service) ReleasesBlocked(ctx context.Context, ids []string) (map[string]bool, error) {
	out := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var pending []string
	contentToIDs := map[string][]string{}
	var pendingContent []string
	addContent := func(id, key string) {
		if key == "" {
			return
		}
		if len(contentToIDs[key]) == 0 {
			pendingContent = append(pendingContent, key)
		}
		contentToIDs[key] = append(contentToIDs[key], id)
	}
	for _, id := range ids {
		if _, seen := out[id]; id == "" || seen {
			continue
		}
		out[id] = s.isBad(id)
		if !out[id] && s.db != nil {
			pending = append(pending, id)
			for _, key := range s.idContentKeys(id) {
				addContent(id, key)
			}
		}
	}
	if len(pending) == 0 {
		return out, nil
	}
	now := s.now()
	reader := store.CatalogueReader(ctx, s.db)
	keys := `SELECT value FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		keys = `SELECT value FROM json_array_elements_text(CAST(? AS JSON))`
	}
	releaseIDs, _ := json.Marshal(pending)
	// A link can exist only in storage, for example after restart or when
	// another node learned it. Keep the same coverage as ReleaseBlocked.
	{
		rows, err := store.QueryRead(ctx, reader, `SELECT release_id, content_id, prefetch_id FROM resolver_content_links WHERE release_id IN (`+keys+`)`, string(releaseIDs))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, content, prefetch string
			if err := rows.Scan(&id, &content, &prefetch); err != nil {
				rows.Close()
				return nil, err
			}
			addContent(id, content)
			addContent(id, storedUploadID(prefetch))
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	{
		rows, err := store.QueryRead(ctx, reader, `SELECT release_id, manual, created_at, updated_at FROM resolver_bad WHERE release_id IN (`+keys+`)`, string(releaseIDs))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				relID            string
				manual           int
				created, updated int64
			)
			if err := rows.Scan(&relID, &manual, &created, &updated); err != nil {
				rows.Close()
				return nil, err
			}
			if updated == 0 {
				updated = created
			}
			if manual == 1 || now.Sub(time.Unix(updated, 0)) < badRetention {
				out[relID] = true
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	if len(pendingContent) > 0 {
		// Use the same top block per content key as the point lookup.
		contentIDs, _ := json.Marshal(pendingContent)
		rows, err := store.QueryRead(ctx, reader, `WITH requested(content_id) AS (`+keys+`)
			SELECT b.content_id, b.manual, b.created_at, b.updated_at
			FROM requested r JOIN resolver_bad b ON b.release_id = (
				SELECT release_id FROM resolver_bad WHERE content_id=r.content_id
				ORDER BY manual DESC, updated_at DESC LIMIT 1
			)`, string(contentIDs))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				cid              string
				manual           int
				created, updated int64
			)
			if err := rows.Scan(&cid, &manual, &created, &updated); err != nil {
				rows.Close()
				return nil, err
			}
			if updated == 0 {
				updated = created
			}
			if manual == 1 || now.Sub(time.Unix(updated, 0)) < badRetention {
				for _, origID := range contentToIDs[cid] {
					out[origID] = true
				}
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// LocalReleaseBlocked reads the in-memory snapshot without database access.
// Selection boundaries must use ReleaseBlocked for authoritative cluster checks.
func (s *Service) LocalReleaseBlocked(id string) bool { return s.isBad(id) }
