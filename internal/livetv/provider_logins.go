package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("livetv", 19, `CREATE TABLE livetv_login_slots(source_id TEXT NOT NULL, login_id TEXT NOT NULL, slot INTEGER NOT NULL, holder TEXT NOT NULL, until_ms BIGINT NOT NULL, PRIMARY KEY(source_id,login_id,slot));
 CREATE TABLE livetv_login_streams(source_id TEXT NOT NULL, login_id TEXT NOT NULL, stream_key TEXT NOT NULL, url TEXT NOT NULL, PRIMARY KEY(source_id,login_id,stream_key));`)
	store.Register("livetv", 32, `ALTER TABLE livetv_login_slots ADD COLUMN claimed_ms BIGINT NOT NULL DEFAULT 0;`)
}

// Unknown panels and M3U accounts default to one connection, without asking
// the owner to discover or configure a provider's limits.
func loginLimit(a *ProviderAccount) int {
	if a != nil && a.MaxConnections > 0 {
		return min(a.MaxConnections, 100)
	}
	return 1
}

func (s *Service) prepareLogins(ctx context.Context, src *Source) error {
	if len(src.Logins) == 0 {
		if old, err := s.storedSourceByID(ctx, src.ID); err == nil {
			src.LoginPool = old.LoginPool || len(old.Logins) > 0
		}
		return nil
	}
	src.LoginPool = true
	if len(src.Logins) > 15 {
		return fmt.Errorf("a source supports at most 16 logins")
	}
	old, err := s.storedSourceByID(ctx, src.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	seen := map[string]bool{}
	for i := range src.Logins {
		l := &src.Logins[i]
		if l.ID == "" {
			l.ID = randomID()
		}
		if len(l.ID) > 100 || seen[l.ID] || l.ID == "primary" {
			return fmt.Errorf("logins need unique IDs")
		}
		seen[l.ID] = true
		for _, prev := range old.Logins {
			if prev.ID == l.ID {
				if l.Password == redactedSecret {
					if sourceDestination(src) != sourceDestination(&old) {
						return errSourceSecretMoved
					}
					l.Password = prev.Password
				}
				if l.PlaylistURL == redactedSecret {
					l.PlaylistURL = prev.PlaylistURL
				}
			}
		}
		l.Account, l.Error = nil, ""
		if src.Auth != nil && src.Auth.Type == "xtream" {
			l.Username = strings.TrimSpace(l.Username)
			if l.Username == "" || l.Password == "" || l.Password == redactedSecret {
				return fmt.Errorf("login %d needs a username and password", i+2)
			}
			l.PlaylistURL = ""
			if l.Username == src.Auth.Username {
				return fmt.Errorf("login %d repeats the primary username", i+2)
			}
			for j := 0; j < i; j++ {
				if src.Logins[j].Username == l.Username {
					return fmt.Errorf("login %d repeats another username", i+2)
				}
			}
		} else {
			if !validHTTP(l.PlaylistURL) {
				return fmt.Errorf("login %d needs an HTTP(S) playlist URL", i+2)
			}
			if l.PlaylistURL == src.PlaylistURL {
				return fmt.Errorf("login %d repeats the primary playlist", i+2)
			}
			for j := 0; j < i; j++ {
				if src.Logins[j].PlaylistURL == l.PlaylistURL {
					return fmt.Errorf("login %d repeats another playlist", i+2)
				}
			}
			l.Username, l.Password = "", ""
		}
		l.Label = providerNickname(*l)
	}
	return nil
}

func (s *Service) refreshLogins(ctx context.Context, src *Source, primary []Channel) error {
	if !src.LoginPool && len(src.Logins) == 0 {
		return nil
	}
	src.loginStreams = map[string]map[string]string{}
	if (src.Auth == nil || src.Auth.Type != "xtream") && src.Account == nil {
		src.Account = &ProviderAccount{Status: "Active", MaxConnections: 1, CheckedAt: s.o.Now()}
	}
	for i := range src.Logins {
		l := &src.Logins[i]
		if src.Auth != nil && src.Auth.Type == "xtream" {
			a := *src.Auth
			a.Username = l.Username
			a.Password = l.Password
			acct, _, err := newXtreamAPI(s, &a).account(ctx, s.o.Now())
			l.Account = acct
			if err != nil && l.Account == nil {
				l.Error = "login unavailable"
				l.Account = &ProviderAccount{Status: "Disabled", Inferred: true, CheckedAt: s.o.Now()}
			}
			continue
		}
		// M3U tokens belong to the URL; primary HTTP credentials are never sent
		// to the additional account's host.
		text, _, err := s.readURLWith(ctx, l.PlaylistURL, maxPlaylistBytes, nil, "playlist")
		if err != nil {
			l.Error = "could not fetch this login's playlist"
			l.Account = &ProviderAccount{Status: "Disabled", Inferred: true, CheckedAt: s.o.Now()}
			continue
		}
		cs, err := ParseM3U(strings.NewReader(text), src.ID)
		if err != nil {
			l.Error = "could not read this login's playlist"
			l.Account = &ProviderAccount{Status: "Disabled", Inferred: true, CheckedAt: s.o.Now()}
			continue
		}
		mapped, err := matchLoginLineup(primary, cs)
		if err != nil {
			return fmt.Errorf("login %d: %w", i+2, err)
		}
		src.loginStreams[l.ID] = mapped
		l.Account = &ProviderAccount{Status: "Active", MaxConnections: 1, CheckedAt: s.o.Now().UTC()}
	}
	return nil
}

// Match on stable provider IDs first, then a credential-independent URL path.
// Ambiguous IDs are rejected rather than silently tuning the wrong station.
func matchLoginLineup(primary, extra []Channel) (map[string]string, error) {
	indexes := []map[string][]Channel{{}, {}, {}}
	keys := func(c Channel) []string {
		u, _ := url.Parse(c.StreamURL)
		pattern := ""
		if u != nil {
			pattern = u.Host + u.Path
		}
		return []string{c.GuideID, streamIDOf(c.StreamURL), pattern}
	}
	for _, c := range extra {
		for i, k := range keys(c) {
			if k != "" {
				indexes[i][k] = append(indexes[i][k], c)
			}
		}
	}
	out := map[string]string{}
	used := map[string]bool{}
	for _, c := range primary {
		var match *Channel
		for i, k := range keys(c) {
			if k != "" && len(indexes[i][k]) == 1 {
				v := indexes[i][k][0]
				match = &v
				break
			}
		}
		if match == nil || used[match.ID] {
			return nil, fmt.Errorf("playlist does not match channel %q", c.Name)
		}
		used[match.ID] = true
		out[tapKey(c.StreamURL, nil)] = match.StreamURL
	}
	return out, nil
}

// writeLoginStreams makes the stored stream addresses of a source's further
// logins equal the fetched ones. Only what changed is written, new addresses
// before old ones go. Sealing is randomised, so addresses are compared opened.
func (s *Service) writeLoginStreams(ctx context.Context, write guideImportWriter, size func() int, src Source, storage string) (changed bool, err error) {
	type row struct{ login, key, sealed string }
	rows, err := s.o.DB.QueryContext(ctx, `SELECT login_id,stream_key,url FROM livetv_login_streams WHERE source_id=?`, storage)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	same := map[[2]string]bool{}
	var gone, fresh []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.login, &r.key, &r.sealed); err != nil {
			return false, err
		}
		raw, wanted := src.loginStreams[r.login][r.key]
		if !wanted {
			gone = append(gone, r)
			continue
		}
		old, _, err := config.OpenWith(s.o.Sealer, r.sealed, "livetv_login_streams", src.ID, r.login, r.key)
		same[[2]string{r.login, r.key}] = err == nil && old == raw
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	rows.Close()
	for login, streams := range src.loginStreams {
		for key, raw := range streams {
			if same[[2]string{login, key}] {
				continue
			}
			sealed, err := config.SealWith(s.o.Sealer, raw, "livetv_login_streams", src.ID, login, key)
			if err != nil {
				return false, err
			}
			fresh = append(fresh, row{login, key, sealed})
		}
	}
	written := func(int) { changed = true }
	if err := writeGuideRows(write, size, fresh, func(tx *sql.Tx, rows []row) error {
		args := make([]any, 0, len(rows)*4)
		for _, r := range rows {
			args = append(args, storage, r.login, r.key, r.sealed)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO livetv_login_streams(source_id,login_id,stream_key,url) VALUES `+batchValues("(?,?,?,?)", len(rows))+`
			ON CONFLICT(source_id,login_id,stream_key) DO UPDATE SET url=excluded.url`, args...)
		return err
	}, written); err != nil {
		return changed, err
	}
	err = writeGuideRows(write, size, gone, func(tx *sql.Tx, rows []row) error {
		args := []any{storage}
		for _, r := range rows {
			args = append(args, r.login, r.key)
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM livetv_login_streams WHERE source_id=? AND (login_id,stream_key) IN (`+batchValues("(?,?)", len(rows))+`)`, args...)
		return err
	}, written)
	return changed, err
}

type loginPool struct {
	mu       sync.Mutex
	live     map[string]*loginLease
	failed   map[string]time.Time
	full     map[string]time.Duration // the rest of a full one, which ends with a stream on it
	claiming map[string]chan struct{}
}
type loginLease struct {
	source, login, accountID, key, holder, raw string
	slot, limit, refs, number                  int
	headers                                    http.Header
	cancel                                     context.CancelFunc
	lost                                       atomic.Bool
	label                                      string
	grants                                     map[*inputGrant]struct{}
	onLost                                     context.CancelFunc
}

// One local shared input holds one database slot, however many viewers join.
// Different nodes atomically compete for the same bounded set of slots.
func (s *Service) leaseLogin(ctx context.Context, source, raw string, headers http.Header) (*loginLease, error) {
	e, err := s.sourceEntry(ctx, source)
	if err != nil {
		return nil, err
	}
	return s.leaseLoginFor(ctx, e, source, raw, headers, providerInputKey(raw, headers, nil))
}

func (s *Service) leaseLoginFor(ctx context.Context, e authEntry, source, raw string, headers http.Header, inputKey string) (*loginLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.pool == nil || (!e.pool.LoginPool && len(e.pool.Logins) == 0) {
		return nil, nil
	}
	src := e.pool
	p := &s.loginPool
	key := source + "\x00" + inputKey
	for {
		p.mu.Lock()
		if p.live == nil {
			p.live = map[string]*loginLease{}
			p.failed = map[string]time.Time{}
			p.full = map[string]time.Duration{}
			p.claiming = map[string]chan struct{}{}
		}
		if l := p.live[key]; l != nil && !l.lost.Load() {
			l.refs++
			p.mu.Unlock()
			return l, nil
		}
		if pending := p.claiming[key]; pending != nil {
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-pending:
				continue
			}
		}
		done := make(chan struct{})
		p.claiming[key] = done
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			delete(p.claiming, key)
			close(done)
			p.mu.Unlock()
		}()
		break
	}
	candidates := append([]ProviderLogin{{ID: "primary", Account: src.Account}}, src.Logins...)
	now := time.Now()
	p.mu.Lock()
	for key, until := range p.failed {
		if !now.Before(until) {
			delete(p.failed, key)
			delete(p.full, key)
		}
	}
	p.mu.Unlock()
	// inactive counts logins the provider itself reports disabled or
	// expired; other counts every other login considered (cooling off,
	// playlist unreachable, or tried). Only when every login is inactive is
	// the account the reason, and the tune says so instead of "all
	// connections in use". A playlist that could not be fetched says
	// nothing about the account.
	inactive, other := 0, 0
	for index, candidate := range candidates {
		if strings.HasPrefix(raw, "vod:") && candidate.ID != "primary" {
			continue
		}
		p.mu.Lock()
		cooling := now.Before(p.failed[source+"\x00"+candidate.ID])
		p.mu.Unlock()
		if candidate.Error != "" || cooling {
			other++
			continue
		}
		a := candidate.Account
		if a != nil && ((a.Status != "" && !strings.EqualFold(a.Status, "active")) || (a.ExpiresAt != nil && !now.Before(*a.ExpiresAt))) {
			if a.Inferred {
				other++
			} else {
				inactive++
			}
			continue
		}
		other++
		target := raw
		h := headers.Clone()
		if candidate.ID != "primary" {
			if src.Auth != nil && src.Auth.Type == "xtream" {
				// Only the primary login's exact stream path may be rewritten.
				if urlOrigin(raw) != urlOrigin(src.Auth.Server) {
					continue
				}
				prefix := strings.TrimRight(src.Auth.Server, "/") + "/live/" + url.PathEscape(src.Auth.Username) + "/" + url.PathEscape(src.Auth.Password) + "/"
				if !strings.HasPrefix(raw, prefix) {
					continue
				}
				target = strings.TrimRight(src.Auth.Server, "/") + "/live/" + url.PathEscape(candidate.Username) + "/" + url.PathEscape(candidate.Password) + "/" + strings.TrimPrefix(raw, prefix)
			} else {
				streamKey := tapKey(raw, nil)
				var sealed string
				if err := s.o.DB.QueryRowContext(ctx, `SELECT url FROM livetv_login_streams WHERE source_id=`+guideStorageParam()+` AND login_id=? AND stream_key=?`, source, candidate.ID, streamKey).Scan(&sealed); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						continue
					}
					return nil, err
				}
				var er error
				target, _, er = config.OpenWith(s.o.Sealer, sealed, "livetv_login_streams", source, candidate.ID, streamKey)
				if er != nil {
					return nil, er
				}
				h = http.Header{}
			}
		}
		identity := candidate.PlaylistURL
		if src.Auth != nil && src.Auth.Type == "xtream" {
			identity = candidate.Username
			if candidate.ID == "primary" {
				identity = src.Auth.Username
			}
		} else if candidate.ID == "primary" {
			identity = src.PlaylistURL
			if identity == "" {
				identity = "primary"
			}
		}
		slotLogin := tapKey(identity, nil)
		limit := loginLimit(a)
		unmanaged := 0
		if candidate.ID == "primary" {
			r := &s.inputRelay.taps
			r.mu.Lock()
			unmanaged = r.unmanagedInUseLocked(source) + r.external[source]
			r.mu.Unlock()
		}
		holder := randomID()
		slot, err := s.claimLoginSlot(ctx, source, slotLogin, holder, a, limit, unmanaged)
		if err != nil {
			return nil, err
		}
		if slot >= 0 {
			run, cancel := context.WithCancel(s.serviceContext())
			label := providerLoginLabel(src, candidate)
			// Several accounts can share the same host or masked prefix.
			number := 0
			for _, other := range candidates {
				if other.ID != candidate.ID && providerLoginLabel(src, other) == label {
					number = index + 1
					break
				}
			}
			l := &loginLease{number: number, source: source, login: slotLogin, accountID: candidate.ID, key: key, holder: holder, slot: slot, limit: limit, label: label, refs: 1, raw: target, headers: h, cancel: cancel, grants: map[*inputGrant]struct{}{}}
			p.mu.Lock()
			p.live[key] = l
			p.mu.Unlock()
			go s.renewLogin(run, l)
			return l, nil
		}
	}
	if inactive > 0 && other == 0 {
		return nil, ErrProviderAccountInactive
	}
	return nil, ErrProviderBusy
}

// Count and claim in the same transaction so different inputs and nodes
// cannot both consume the last slot when some capacity is reserved.
func (s *Service) claimLoginSlot(ctx context.Context, source, login, holder string, account *ProviderAccount, limit, unmanaged int) (int, error) {
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return -1, err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.o.DB), tx, "livetv-login:"+source+":"+login); err != nil {
		return -1, err
	}
	now := time.Now()
	var ours, reportedOurs int
	var reported int
	var checkedAt int64
	if account != nil {
		reported = min(account.ActiveConnections, limit)
		checkedAt = account.CheckedAt.UnixMilli()
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(CASE WHEN claimed_ms>0 AND claimed_ms<? THEN 1 END) FROM livetv_login_slots WHERE source_id=? AND login_id=? AND until_ms>?`, checkedAt, source, login, now.UnixMilli()).Scan(&ours, &reportedOurs); err != nil {
		return -1, err
	}
	// A claim made after the panel check cannot be part of its count.
	if ours+max(unmanaged, reported-reportedOurs) >= limit {
		return -1, nil
	}
	for slot := 0; slot < limit; slot++ {
		result, err := tx.ExecContext(ctx, `INSERT INTO livetv_login_slots(source_id,login_id,slot,holder,until_ms,claimed_ms) VALUES(?,?,?,?,?,?) ON CONFLICT(source_id,login_id,slot) DO UPDATE SET holder=excluded.holder,until_ms=excluded.until_ms,claimed_ms=excluded.claimed_ms WHERE livetv_login_slots.until_ms<=?`, source, login, slot, holder, now.Add(45*time.Second).UnixMilli(), now.UnixMilli(), now.UnixMilli())
		if err != nil {
			return -1, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return -1, err
		}
		if n != 0 {
			return slot, tx.Commit()
		}
	}
	return -1, nil
}

func (s *Service) renewLogin(ctx context.Context, l *loginLease) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.loginPool.mu.Lock()
			if l.onLost != nil {
				l.onLost()
			}
			s.loginPool.mu.Unlock()
			return
		case <-ticker.C:
			check, cancel := context.WithTimeout(ctx, 5*time.Second)
			result, err := s.o.DB.ExecContext(check, `UPDATE livetv_login_slots SET until_ms=? WHERE source_id=? AND login_id=? AND slot=? AND holder=? AND until_ms>?`, time.Now().Add(45*time.Second).UnixMilli(), l.source, l.login, l.slot, l.holder, time.Now().UnixMilli())
			cancel()
			n := int64(0)
			if err == nil {
				n, err = result.RowsAffected()
			}
			if err != nil || n != 1 {
				s.loginPool.mu.Lock()
				l.lost.Store(true)
				if l.onLost != nil {
					l.onLost()
				}
				for g := range l.grants {
					g.cancel()
				}
				grants := make([]*inputGrant, 0, len(l.grants))
				for g := range l.grants {
					grants = append(grants, g)
				}
				s.loginPool.mu.Unlock()
				for _, g := range grants {
					s.inputRelay.taps.release(g)
				}
				return
			}
		}
	}
}
func (s *Service) releaseLogin(l *loginLease) {
	if l == nil {
		return
	}
	p := &s.loginPool
	p.mu.Lock()
	l.refs--
	if l.refs > 0 {
		p.mu.Unlock()
		return
	}
	if p.live[l.key] == l {
		delete(p.live, l.key)
	}
	account := l.source + "\x00" + l.accountID
	room := p.full[account] > 0 && !l.lost.Load()
	if room {
		delete(p.failed, account)
		delete(p.full, account)
	}
	p.mu.Unlock()
	if room {
		s.bumpHealthRevision()
	}
	l.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A failed delete or abrupt restart leaves the holder fenced until
	// the last 45-second lease expires. No startup sweep takes live slots
	// away from another process.
	_, _ = s.o.DB.ExecContext(ctx, `DELETE FROM livetv_login_slots WHERE source_id=? AND login_id=? AND slot=? AND holder=?`, l.source, l.login, l.slot, l.holder)
}

// setLoginAside gives a sign-in the provider refused to no new stream for a
// while. Streams that run on it go on. A full one is free again as soon as one of
// them ends.
func (s *Service) setLoginAside(l *loginLease, pause time.Duration, full bool) {
	if l == nil {
		return
	}
	until := time.Now().Add(pause)
	p := &s.loginPool
	p.mu.Lock()
	account := l.source + "\x00" + l.accountID
	p.failed[account] = until
	delete(p.full, account)
	if full {
		p.full[account] = pause
	}
	l.lost.Store(true)
	for g := range l.grants {
		g.cancel()
	}
	p.mu.Unlock()
	s.bumpHealthRevision()
	s.noteHealthExpiry(until)
}

// roomSoon reports a sign-in of the source on which a stream has just ended,
// and which the provider still called full.
func (s *Service) roomSoon(source string) bool {
	p := &s.loginPool
	p.mu.Lock()
	defer p.mu.Unlock()
	for account, pause := range p.full {
		if pause == endedLoginPause && strings.HasPrefix(account, source+"\x00") && time.Now().Before(p.failed[account]) {
			return true
		}
	}
	return false
}

func (s *Service) failedLogin(l *loginLease) {
	if l == nil {
		return
	}
	s.setLoginAside(l, time.Minute, false)
	// Persist a safe status for the source card. Compare-and-swap preserves a
	// simultaneous owner edit or refresh on another node.
	ctx, cancel := context.WithTimeout(s.serviceContext(), 2*time.Second)
	defer cancel()
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if err := s.lockChannelWriter(ctx, tx); err != nil {
		return
	}
	if err := s.lockSourceEdits(ctx, tx, []string{l.source}); err != nil {
		return
	}
	var before []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id=?`, l.source).Scan(&before); err != nil {
		return
	}
	src, _, err := s.decodeSource(before)
	if err != nil {
		return
	}
	if l.accountID == "primary" {
		if src.Account == nil {
			src.Account = &ProviderAccount{}
		}
		src.Account.Status = "Disabled"
		src.Account.Inferred = true
	} else {
		for i := range src.Logins {
			if src.Logins[i].ID == l.accountID {
				src.Logins[i].Error = "login refused"
				if src.Logins[i].Account == nil {
					src.Logins[i].Account = &ProviderAccount{}
				}
				src.Logins[i].Account.Status = "Disabled"
				src.Logins[i].Account.Inferred = true
			}
		}
	}
	after, err := s.encodeSource(src)
	if err != nil {
		return
	}
	if _, err := tx.ExecContext(ctx, `UPDATE livetv_sources SET data=? WHERE id=? AND CAST(data AS TEXT)=?`, after, l.source, string(before)); err != nil {
		return
	}
	if err := tx.Commit(); err != nil {
		return
	}
	s.forgetSourceAuth(l.source)
}

// An expired primary must not disable healthy additional accounts. Keep its
// last successful lineup and guide; never import another login's channels.
func (s *Service) cachedPrimaryLineup(ctx context.Context, src *Source, cause error) (Fetched, error) {
	old, err := s.storedSourceByID(ctx, src.ID)
	same := err == nil && old.PlaylistURL == src.PlaylistURL
	if src.Auth != nil && src.Auth.Type == "xtream" {
		same = err == nil && old.Auth != nil && old.Auth.Username == src.Auth.Username && old.Auth.Password == src.Auth.Password && old.Auth.Server == src.Auth.Server
	}
	if !same {
		return Fetched{}, cause
	}
	src.ArchiveTimezone = old.ArchiveTimezone
	rows, err := s.o.DB.QueryContext(ctx, `SELECT data FROM livetv_channels WHERE `+store.JSONText(store.DialectOf(s.o.DB), "data", "sourceId")+`=?`, src.ID)
	if err != nil {
		return Fetched{}, err
	}
	var cs []Channel
	for rows.Next() {
		var b []byte
		var c Channel
		if err = rows.Scan(&b); err == nil {
			err = json.Unmarshal(b, &c)
		}
		if err != nil {
			rows.Close()
			return Fetched{}, err
		}
		cs = append(cs, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return Fetched{}, err
	}
	if len(cs) == 0 {
		return Fetched{}, cause
	}
	guide := XMLGuide{Channels: map[string]Channel{}}
	for _, c := range cs {
		guide.Channels[c.GuideID] = c
	}
	form, err := s.guideForm(ctx)
	if err != nil {
		return Fetched{}, err
	}
	rows, err = s.o.DB.QueryContext(ctx, `SELECT `+form.guide()+`,`+form.data()+` FROM `+form.sourceRows(), src.ID)
	if err != nil {
		return Fetched{}, err
	}
	for rows.Next() {
		var b []byte
		var p Programme
		var channel string
		if err = rows.Scan(&channel, &b); err == nil {
			err = decodeAiring(b, &p)
		}
		if err != nil {
			rows.Close()
			return Fetched{}, err
		}
		p.ChannelID = channel
		guide.Programmes = append(guide.Programmes, p)
	}
	err = rows.Err()
	rows.Close()
	src.Groups = old.Groups
	return Fetched{Channels: cs, Guide: guide, ProviderNumbers: true, cachedLineup: true}, err
}
