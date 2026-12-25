package localmedia

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// lengthLibrary has series of a hundred episodes with one file each.
func lengthLibrary(t *testing.T, series int) (*Service, []core.RatingKey) {
	t.Helper()
	svc, err := New(store.OpenTest(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := svc.CreateRoot(t.Context(), core.LibraryID(1), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tx, err := svc.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	info := core.MediaInfo{Container: "mkv", BitrateKbps: 4000, Size: 1 << 30}
	for i := range 8 {
		info.Streams = append(info.Streams, core.StreamInfo{Index: i, Type: "audio", Codec: "eac3", Language: "eng", Title: "Surround 5.1 with a title", Channels: 6})
	}
	var keys []core.RatingKey
	for i := range series * 100 {
		show, episode := int64(i/100+1), i%100+1
		info.Duration = time.Duration(40*60+episode) * time.Second
		probe, err := json.Marshal(Probe{Version: ProbeVersion, Info: info})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO local_files(id,root_id,relpath,kind,title_key,tmdb,match_state,match_kind,season,probe,created_at,updated_at) VALUES(?,?,?,?,?,?,'matched','episode',1,?,1000,1000)`,
			i+1, root.ID, fmt.Sprintf("%d/%d.mkv", show, episode), int(KindVideo), int64(core.ShowKey(show)), show, string(probe)); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO local_file_episodes(file_id,season,episode) VALUES(?,1,?)`, i+1, episode); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, core.EpisodeKey(show, 1, episode))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return svc, keys
}

func TestTitleLengths(t *testing.T) {
	svc, keys := lengthLibrary(t, 3)
	change := func(query string, args ...any) {
		t.Helper()
		if _, err := svc.db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	look := func(since time.Time) (map[core.RatingKey][]time.Duration, []core.RatingKey) {
		t.Helper()
		lengths, unmeasured, err := svc.TitleLengths(t.Context(), keys, since)
		if err != nil {
			t.Fatal(err)
		}
		return lengths, unmeasured
	}
	change(`UPDATE local_files SET probe=NULL WHERE id=2`)                                    // never read
	change(`UPDATE local_files SET probe=NULL,probe_failed=1 WHERE id=3`)                     // can't be read
	change(`UPDATE local_files SET missing_since=1000 WHERE id=4`)                            // away
	change(`INSERT INTO local_file_episodes(file_id,season,episode) VALUES(5,1,6)`)           // two episodes
	change(`INSERT INTO local_file_parts(file_id,ord,relpath) VALUES(7,1,'second half.mkv')`) // in parts
	change(`UPDATE local_files SET probe='{}' WHERE id=8`)                                    // read by an old version
	lengths, unmeasured := look(time.Time{})
	if got := lengths[keys[0]]; len(lengths) != 294 || !slices.Equal(got, []time.Duration{40*time.Minute + time.Second}) {
		t.Fatalf("%d lengths, the first %v", len(lengths), got)
	}
	if want := []core.RatingKey{keys[1], keys[7]}; !slices.Equal(unmeasured, want) {
		t.Fatalf("%v are to be measured, want %v", unmeasured, want)
	}

	// Later looks read the series of which a file has changed.
	if lengths, unmeasured = look(time.Unix(2000, 0)); len(lengths)+len(unmeasured) != 0 {
		t.Fatalf("%d lengths and %d files to measure without a change", len(lengths), len(unmeasured))
	}
	change(`UPDATE local_files SET updated_at=2500 WHERE id=150`)
	if lengths, _ = look(time.Unix(2000, 0)); len(lengths) != 100 || lengths[keys[149]] == nil {
		t.Fatalf("%d lengths after a change in the second series", len(lengths))
	}
}
