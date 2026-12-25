package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
)

// The statistics of indexes still to be built are kept beside the database: on a
// large library they take minutes and gigabytes to make (indexStats), and the
// builds may wait for hours until nobody is watching. A restart goes on with them.
const (
	keptIndexStatsSuffix = ".index-statistics"
	// keptIndexStatsAge is how old they may be. The planner needs the order of
	// size of things, and the first maintenance takes them anew.
	keptIndexStatsAge = 7 * 24 * time.Hour
)

type keptIndexStats struct {
	Taken   time.Time                   `json:"taken"`
	Indexes map[string]keptIndexStatRow `json:"indexes"` // by name in lower case
	// PutOff is when a build first waited for viewers.
	PutOff time.Time `json:"putOff,omitzero"`
}

type keptIndexStatRow struct {
	DDL   string       `json:"ddl"`
	Stat1 [][2]*string `json:"stat1"`
	Stat4 []keptSample `json:"stat4"`
}

type keptSample struct {
	Index, NEq, NLt, NDLt *string
	Sample                []byte
}

func keptText(v any) *string {
	switch v := v.(type) {
	case string:
		return &v
	case []byte:
		s := string(v)
		return &s
	}
	return nil
}

func textValue(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func keepStatRows(ddl string, stats *statRows) keptIndexStatRow {
	kept := keptIndexStatRow{DDL: ddl}
	for _, r := range stats.stat1 {
		kept.Stat1 = append(kept.Stat1, [2]*string{keptText(r[0]), keptText(r[1])})
	}
	for _, r := range stats.stat4 {
		sample, _ := r[4].([]byte)
		kept.Stat4 = append(kept.Stat4, keptSample{keptText(r[0]), keptText(r[1]), keptText(r[2]), keptText(r[3]), sample})
	}
	return kept
}

func (k keptIndexStatRow) rows() *statRows {
	stats := &statRows{}
	for _, r := range k.Stat1 {
		stats.stat1 = append(stats.stat1, [2]any{textValue(r[0]), textValue(r[1])})
	}
	for _, r := range k.Stat4 {
		stats.stat4 = append(stats.stat4, [5]any{textValue(r.Index), textValue(r.NEq), textValue(r.NLt), textValue(r.NDLt), r.Sample})
	}
	return stats
}

func databaseFile(ctx context.Context, db *sql.DB) string {
	var path string
	_ = db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path)
	return path
}

// readKeptIndexStats returns what an earlier start kept. Whatever is wrong with
// it means that they are taken again.
func readKeptIndexStats(path string) keptIndexStats {
	var kept keptIndexStats
	if path != "" {
		data, err := os.ReadFile(path + keptIndexStatsSuffix)
		if err != nil || json.Unmarshal(data, &kept) != nil {
			return keptIndexStats{}
		}
		if time.Since(kept.Taken) > keptIndexStatsAge {
			kept.Indexes = nil // PutOff counts without them
		}
	}
	return kept
}

func writeKeptIndexStats(path string, kept keptIndexStats) {
	if path == "" {
		return
	}
	var err error
	if len(kept.Indexes) == 0 && kept.PutOff.IsZero() {
		if err = os.Remove(path + keptIndexStatsSuffix); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else {
		var data []byte
		if data, err = json.Marshal(kept); err == nil {
			err = atomicfile.Write(path+keptIndexStatsSuffix, data, 0o600)
		}
	}
	if err != nil {
		storeLog().Warn("store: could not keep the statistics of indexes to build; a restart takes them again", "err", err)
	}
}

// DropKeptIndexStats removes them once the upgrade of the database at path is over.
func DropKeptIndexStats(path string) { _ = os.Remove(path + keptIndexStatsSuffix) }

// forgetIndexStats is called once the index name is built.
func (g *writeGate) forgetIndexStats(ctx context.Context, db *sql.DB, name string) {
	name = strings.ToLower(name)
	path := databaseFile(ctx, db)
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	delete(g.swaps.indexStats, name)
	if _, was := g.swaps.kept.Indexes[name]; was {
		delete(g.swaps.kept.Indexes, name)
		writeKeptIndexStats(path, g.swaps.kept)
	}
}
