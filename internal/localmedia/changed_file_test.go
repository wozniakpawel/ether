package localmedia_test

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/store"
)

const changedFilm = "The Matrix (1999)/The Matrix (1999).mkv"

// changedFile is a film that Radarr knows, with Radarr's size and facts for it.
type changedFile struct {
	*testing.T
	db      *sql.DB
	svc     *localmedia.Service
	runner  *localmedia.Runner
	root    localmedia.Root
	now     time.Time
	size    int64 // Radarr's; 0 when it no longer lists the film
	codec   string
	managed bool
	as      string        // another name Radarr's path has in this folder
	quiet   bool          // whether it is the server's quiet time
	ended   chan struct{} // a scan has ended
	lists   atomic.Int32  // how often Radarr's list was asked for
	broken  atomic.Bool   // and whether it can't be had
	second  atomic.Bool   // Radarr has imported extraFilm
	more    atomic.Int32  // how many of manyFilms Radarr lists
	playing atomic.Bool   // somebody plays a film from this disk
	log     bytes.Buffer
}

func changedFacts(codec string) core.MediaInfo {
	return core.MediaInfo{Container: "matroska", Duration: 2 * time.Hour, Streams: []core.StreamInfo{{Type: "video", Codec: codec, Width: 1920, Height: 1080}}}
}

func newChangedFile(t *testing.T, managed bool) *changedFile {
	f := &changedFile{T: t, db: store.OpenTest(t), now: time.Now().Truncate(time.Second), managed: managed, codec: "h264", quiet: true, ended: make(chan struct{}, 16)}
	dir := t.TempDir()
	var err error
	if f.svc, err = localmedia.New(f.db, localmedia.Options{Now: func() time.Time { return f.now }}); err != nil {
		t.Fatal(err)
	}
	if f.root, err = f.svc.CreateRoot(t.Context(), 7, dir); err != nil {
		t.Fatal(err)
	}
	f.write("the film as Radarr imported it", time.Hour)
	f.size = int64(len("the film as Radarr imported it"))
	f.start()
	f.scan()
	f.plays("h264")
	return f
}

// start is a server start: nothing is remembered but the database.
func (f *changedFile) start() {
	f.runner = localmedia.NewRunner(f.svc, localmedia.RunnerOptions{
		Clock: func() time.Time { return f.now }, SettleAge: 30 * time.Second, Logger: slog.New(slog.NewTextHandler(&f.log, nil)),
		Gate:           f,
		QuietTime:      func() bool { return f.quiet },
		OnScanFinished: func(context.Context, localmedia.Root) { f.ended <- struct{}{} },
		ArrManagesRoot: func(context.Context, localmedia.Root) bool { return f.managed },
		ArrScanIndex: func(_ context.Context, _ localmedia.Root, _ func(string, string, error), w localmedia.ArrScanWriter) error {
			f.lists.Add(1)
			if f.broken.Load() {
				return errors.New("the list can't be read")
			}
			if f.second.Load() {
				if _, err := w.Title("radarr", 2, 1); err != nil {
					return err
				}
				payload, _ := json.Marshal(identify.ArrInfo{IDs: identify.IDs{TMDB: 27205}, Kind: "movie", File: &identify.ArrFile{Key: "radarr/2", Size: 7, Info: changedFacts("h264")}})
				if err := w.Add(extraFilm, localmedia.ArrScanRow{Payload: payload, IndexedFile: scan.IndexedFile{
					IndexKey: "radarr/2", IndexRevision: "1", IndexedSize: 7, DiskRelPath: extraFilm}}); err != nil {
					return err
				}
			}
			for i := range int(f.more.Load()) {
				key := "radarr/more/" + strconv.Itoa(i)
				payload, _ := json.Marshal(identify.ArrInfo{IDs: identify.IDs{TMDB: int64(5000 + i)}, Kind: "movie", File: &identify.ArrFile{Key: key, Size: 4, Info: changedFacts("h264")}})
				if err := w.Add(manyFilms(i), localmedia.ArrScanRow{Payload: payload, IndexedFile: scan.IndexedFile{
					IndexKey: key, IndexRevision: "1", IndexedSize: 4, DiskRelPath: manyFilms(i)}}); err != nil {
					return err
				}
			}
			if _, err := w.Title("radarr", 1, 1); err != nil || f.size == 0 {
				return err
			}
			payload, err := json.Marshal(identify.ArrInfo{IDs: identify.IDs{TMDB: 603}, Kind: "movie",
				File: &identify.ArrFile{Key: "radarr/1", Size: f.size, Info: changedFacts(f.codec)}})
			if err != nil {
				return err
			}
			return w.Add(cmp.Or(f.as, changedFilm), localmedia.ArrScanRow{Payload: payload, IndexedFile: scan.IndexedFile{
				IndexKey: "radarr/1", IndexRevision: "size " + strconv.FormatInt(f.size, 10), IndexedSize: f.size, DiskRelPath: changedFilm}})
		},
		ArrMedia: func(payload []byte, _ bool) (info identify.ArrInfo, err error) {
			return info, json.Unmarshal(payload, &info)
		},
		ProbeFile: func(_ context.Context, path string) (localmedia.Probe, error) {
			data, err := os.ReadFile(path)
			info := changedFacts("h264")
			if strings.HasPrefix(string(data), "converted") {
				info = changedFacts("hevc")
			}
			info.Size = int64(len(data))
			return localmedia.NewProbe(info), err
		},
	})
	f.Cleanup(f.runner.Close)
}

// Busy is the gate that a scan waits at while a film plays from its disk.
func (f *changedFile) Busy(string) bool { return f.playing.Load() }

func (f *changedFile) write(content string, age time.Duration) {
	f.Helper()
	name := filepath.Join(f.root.Path, filepath.FromSlash(changedFilm))
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		f.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		f.Fatal(err)
	}
	if err := os.Chtimes(name, f.now.Add(-age), f.now.Add(-age)); err != nil {
		f.Fatal(err)
	}
}

func (f *changedFile) scan() {
	f.Helper()
	defer func() { <-f.ended }()
	if _, err := f.runner.ScanRoot(f.Context(), strconv.FormatInt(f.root.ID, 10)); err != nil {
		f.Fatal(err)
	}
}

func (f *changedFile) file() localmedia.File {
	f.Helper()
	files, err := f.svc.ListFilesInDir(f.Context(), f.root.ID, "The Matrix (1999)")
	if err != nil || len(files) != 1 {
		f.Fatalf("files: %+v, %v", files, err)
	}
	return files[0]
}

func (f *changedFile) plays(codec string) {
	f.Helper()
	file := f.file()
	src, err := f.svc.OpenSource(f.Context(), file.ID, "")
	if err != nil {
		f.Fatalf("the film doesn't open: %v", err)
	}
	_ = src.Close()
	probe, ok := localmedia.ParseProbe(file.Probe)
	if !ok || probe.Info.Video() == nil || probe.Info.Video().Codec != codec || probe.Info.Size != file.Size {
		f.Fatalf("facts are not the ones of the %s file: %+v", codec, probe)
	}
}

func (f *changedFile) held() {
	f.Helper()
	if src, err := f.svc.OpenSource(f.Context(), f.file().ID, ""); err == nil {
		_ = src.Close()
		f.Fatal("a file that is still being written was offered")
	}
}

func bothFolders(t *testing.T, run func(*testing.T, *changedFile)) {
	for name, managed := range map[string]bool{"ordinary folder": false, "Radarr's folder": true} {
		t.Run(name, func(t *testing.T) { run(t, newChangedFile(t, managed)) })
	}
}

// What lies on the disk counts, not the size Radarr still reports.
func TestConvertedFilePlaysWithItsOwnFacts(t *testing.T) {
	bothFolders(t, func(t *testing.T, f *changedFile) {
		f.write("converted", time.Hour)
		f.scan()
		f.plays("hevc")
		// Radarr looks at the file at last. Its report changes nothing.
		f.size, f.codec = int64(len("converted")), "h264"
		f.scan()
		f.plays("hevc")
	})
}

func TestFileStillWrittenIsHeldBackUntilItIsQuiet(t *testing.T) {
	bothFolders(t, func(t *testing.T, f *changedFile) {
		f.write("converted, part", 0)
		f.scan()
		f.held()
		if n := strings.Count(f.log.String(), "still being written"); n != 1 {
			t.Fatalf("log lines about it: %d\n%s", n, f.log.String())
		}
		f.now = f.now.Add(40 * time.Second)
		f.write("converted, part and more", 0)
		f.scan()
		f.held()
		f.now = f.now.Add(40 * time.Second) // nothing was written since
		f.scan()
		f.plays("hevc")
	})
}

// Betas 9 and 10 stored the mark. Nothing in the folder changes any more.
func TestStoredMarkOfAReadableFileGoesAway(t *testing.T) {
	for name, listed := range map[string]bool{"Radarr lists it": true, "Radarr no longer lists it": false} {
		t.Run(name, func(t *testing.T) {
			bothFolders(t, func(t *testing.T, f *changedFile) {
				if !listed && f.managed {
					t.Skip("a film that Radarr drops is taken out of Radarr's folder")
				}
				old := f.file().Probe
				f.write("converted", time.Hour)
				f.scan()
				if _, err := f.db.ExecContext(t.Context(), `UPDATE local_files SET unreadable=1, probe=?`, old); err != nil {
					t.Fatal(err)
				}
				f.held()
				if !listed {
					f.size = 0
				}
				f.start()
				f.scan()
				f.plays("hevc")
			})
		})
	}
}
