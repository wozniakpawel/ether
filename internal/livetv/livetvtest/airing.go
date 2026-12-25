// Package livetvtest stores Live TV fixtures the way an import does.
package livetvtest

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// InsertAiring stores one airing of a guide channel. data is a programme as
// JSON, times in milliseconds.
func InsertAiring(ctx context.Context, q execer, source, guide string, start, end int64, data any) (sql.Result, error) {
	raw, ok := data.(string)
	if b, isBytes := data.([]byte); isBytes {
		raw, ok = string(b), true
	}
	if !ok {
		b, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		raw = string(b)
	}
	if raw == "{}" {
		raw = `{"item":{}}`
	}
	var p struct {
		Item struct {
			Title string `json:"title"`
		} `json:"item"`
	}
	_ = json.Unmarshal([]byte(raw), &p)
	key, err := hex.DecodeString(frontend.CatchUpTitleKey(p.Item.Title))
	if err != nil {
		return nil, err
	}
	if _, err := q.ExecContext(ctx, `INSERT INTO livetv_airing_channels(source_id,guide_id,longest_ms) VALUES(?,?,?)
		ON CONFLICT(source_id,guide_id) DO UPDATE SET longest_ms=excluded.longest_ms WHERE excluded.longest_ms>livetv_airing_channels.longest_ms`, source, guide, end-start); err != nil {
		return nil, err
	}
	return q.ExecContext(ctx, `INSERT INTO livetv_airings(channel,start_ms,end_ms,title_key,data)
		SELECT id,CAST(? AS BIGINT),CAST(? AS BIGINT),?,CAST(? AS TEXT) FROM livetv_airing_channels WHERE source_id=? AND guide_id=?`, start, end, key, raw, source, guide)
}
