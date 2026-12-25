package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("mediabrowser_personal_home", 1, `
CREATE TABLE mediabrowser_personal_home (
  protocol TEXT NOT NULL,
  viewer_id INTEGER NOT NULL,
  config TEXT NOT NULL,
  body TEXT NOT NULL,
  updated_ms INTEGER NOT NULL,
  PRIMARY KEY (protocol, viewer_id, config)
);`)
}

type personalHomeDisk struct{ app *App }

type personalHomeKey struct {
	protocol string
	viewerID int64
	prefix   string
}

type personalHomeHash struct {
	config  string
	content [sha256.Size]byte
}

type personalHomeWrite struct {
	config, body string
	at           int64
}

func homeDiskKey(protocol string, viewerID int64, config string) personalHomeKey {
	version, _, _ := strings.Cut(config, "\n")
	return personalHomeKey{protocol, viewerID, version + "\n"}
}

func (a *App) personalHomeDisk() personalHomeDisk { return personalHomeDisk{app: a} }

func (p personalHomeDisk) LoadPersonalHome(ctx context.Context, protocol string, viewerID int64, config string) ([]byte, error) {
	if p.app == nil || p.app.db == nil {
		return nil, nil
	}
	if q := p.app.personalHomeWrites; q != nil {
		if pending, ok := q.Pending(homeDiskKey(protocol, viewerID, config)); ok {
			if pending.config == config {
				return []byte(pending.body), nil
			}
			return nil, nil
		}
	}
	var body string
	err := p.app.db.QueryRowContext(ctx, `SELECT body FROM mediabrowser_personal_home WHERE protocol=? AND viewer_id=? AND config=?`, protocol, viewerID, config).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []byte(body), nil
}

// LoadPersonalHomes reads several viewers' saved lists in one statement, for
// a page of viewers. Viewers with nothing saved are absent from the result.
func (p personalHomeDisk) LoadPersonalHomes(ctx context.Context, protocol string, viewerIDs []int64, config string) (map[int64][]byte, error) {
	out := make(map[int64][]byte, len(viewerIDs))
	if p.app == nil || p.app.db == nil {
		return out, nil
	}
	stored := make([]int64, 0, len(viewerIDs))
	for _, id := range viewerIDs {
		if q := p.app.personalHomeWrites; q != nil {
			if pending, ok := q.Pending(homeDiskKey(protocol, id, config)); ok {
				if pending.config == config {
					out[id] = []byte(pending.body)
				}
				continue
			}
		}
		stored = append(stored, id)
	}
	if len(stored) == 0 {
		return out, nil
	}
	wanted, arg := store.IntegerKeyRows(store.DialectOf(p.app.db), stored)
	rows, err := p.app.db.QueryContext(ctx, `SELECT viewer_id, body FROM mediabrowser_personal_home
WHERE protocol=? AND config=? AND viewer_id IN (`+wanted+`)`, protocol, config, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var body string
		if err := rows.Scan(&id, &body); err != nil {
			return nil, err
		}
		out[id] = []byte(body)
	}
	return out, rows.Err()
}

func (p personalHomeDisk) SavePersonalHome(ctx context.Context, protocol string, viewerID int64, config string, body []byte) error {
	if p.app == nil || p.app.db == nil {
		return nil
	}
	key := homeDiskKey(protocol, viewerID, config)
	write := personalHomeWrite{config: config, body: string(body), at: time.Now().UnixMilli()}
	if q := p.app.personalHomeWrites; q != nil {
		hash := personalHomeHash{config, sha256.Sum256(body)}
		if pending, ok := q.Pending(key); ok {
			if pending.config == config && sha256.Sum256([]byte(pending.body)) == hash.content {
				return nil
			}
		} else if cache := p.app.personalHomeHashes; cache != nil {
			if stored, ok := cache.Get(key); ok && stored == hash {
				return nil
			}
		}
		if !q.Enqueue(key, write) {
			return core.ErrNotAvailable
		}
		return nil
	}
	return p.app.storePersonalHome(ctx, key, write)
}

func (a *App) initPersonalHomeWriter() {
	// On a shared database another node can replace a saved layout.
	if store.DialectOf(a.db) == store.SQLite {
		a.personalHomeHashes = lru.New(lru.Options[personalHomeKey, personalHomeHash]{MaxEntries: 2048})
	}
	a.personalHomeWrites = store.NewOutbox(store.OutboxOptions[personalHomeKey, personalHomeWrite]{
		SQLiteDB: a.db,
		Name:     "MediaBrowser personal Home", Logger: a.log, Cap: 2048, Timeout: time.Second,
		MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
		Apply: a.storePersonalHome,
	})
	a.closers = append(a.closers, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.personalHomeWrites.Close(ctx); err != nil {
			a.log.Warn("personal Home saves still pending at shutdown", "err", err)
		}
	})
}

func (a *App) storePersonalHome(ctx context.Context, key personalHomeKey, write personalHomeWrite) error {
	hash := personalHomeHash{write.config, sha256.Sum256([]byte(write.body))}
	var body string
	err := store.WorkDB(ctx, a.db).QueryRowContext(ctx, `SELECT body FROM mediabrowser_personal_home
		WHERE protocol=? AND viewer_id=? AND config=?`, key.protocol, key.viewerID, write.config).Scan(&body)
	if err == nil && sha256.Sum256([]byte(body)) == hash.content {
		if cache := a.personalHomeHashes; cache != nil {
			cache.Add(key, hash)
		}
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	tx, finish, err := store.BeginJoinedTx(ctx, a.db)
	if err != nil {
		return err
	}
	defer finish()
	if _, err := tx.ExecContext(ctx, `INSERT INTO mediabrowser_personal_home (protocol, viewer_id, config, body, updated_ms)
VALUES (?,?,?,?,?) ON CONFLICT(protocol, viewer_id, config) DO UPDATE SET body=excluded.body, updated_ms=excluded.updated_ms
WHERE mediabrowser_personal_home.body<>excluded.body`,
		key.protocol, key.viewerID, write.config, write.body, write.at); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mediabrowser_personal_home
WHERE protocol=? AND viewer_id=? AND substr(config, 1, length(?))=? AND config<>?`,
		key.protocol, key.viewerID, key.prefix, key.prefix, write.config); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if cache := a.personalHomeHashes; cache != nil {
		cache.Add(key, hash)
	}
	return nil
}

func (p personalHomeDisk) PersonalHomeViewers(ctx context.Context) ([]core.User, error) {
	if p.app == nil || p.app.users == nil {
		return nil, nil
	}
	return p.app.users.Users(ctx)
}

func (a *App) refreshPersonalHomes(userID int64) {
	if a == nil || a.frontends == nil || a.frontends.registry == nil || userID == 0 {
		return
	}
	for _, id := range []frontend.Protocol{"jellyfin", "emby"} {
		inst, ok := a.frontends.registry.Instance(id)
		if !ok || inst == nil {
			continue
		}
		if smallCatalogueHost() {
			if home, ok := inst.(interface{ InvalidatePersonalHome(int64) }); ok {
				home.InvalidatePersonalHome(userID)
			}
			continue
		}
		warm, ok := inst.(interface{ RefreshPersonalHome(int64) })
		if ok {
			warm.RefreshPersonalHome(userID)
		}
	}
}

// liveOffers keeps who was offered Live TV beside the viewers' saved lists.
type liveOffers struct{ disk personalHomeDisk }

const liveOfferProtocol, liveOfferConfig = "livetv-offer-", "1\n"

func (o liveOffers) LoadLiveOffers(ctx context.Context, app string, viewers []int64) (map[int64][]byte, error) {
	if len(viewers) == 1 {
		body, err := o.disk.LoadPersonalHome(ctx, liveOfferProtocol+app, viewers[0], liveOfferConfig)
		if err != nil || body == nil {
			return nil, err
		}
		return map[int64][]byte{viewers[0]: body}, nil
	}
	return o.disk.LoadPersonalHomes(ctx, liveOfferProtocol+app, viewers, liveOfferConfig)
}

func (o liveOffers) SaveLiveOffer(ctx context.Context, app string, viewer int64, body []byte) error {
	return o.disk.SavePersonalHome(ctx, liveOfferProtocol+app, viewer, liveOfferConfig, body)
}
