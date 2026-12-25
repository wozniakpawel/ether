package localmedia

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/store"
)

// A file behind a link into the folder the owner allowed for its library is
// scanned and offered, so every way to open it must follow the link too: Play,
// the check of an indexed release, a direct read, the path given to other
// programs, the stream check on demand and its subtitles. Without the
// permission none of them does.
func TestFilesBehindAnAllowedLinkFolderOpen(t *testing.T) {
	ctx := core.WithExplicitPlay(t.Context())
	base := t.TempDir()
	library, mount := filepath.Join(base, "library"), filepath.Join(base, "mount")
	const film, subtitle = "Film (1999).mkv", "Film (1999).en.srt"
	body := bytes.Repeat([]byte("film"), 1<<18)
	folder := filepath.Join(library, "Film (1999)")
	for _, dir := range []string{folder, mount} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-72 * time.Hour)
	for name, data := range map[string][]byte{film: body, subtitle: []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n")} {
		target := filepath.Join(mount, name)
		if err := os.WriteFile(target, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(target, old, old); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(folder, name)); err != nil {
			t.Skipf("no links here: %v", err)
		}
	}

	s, err := New(store.OpenTest(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	root, err := s.CreateRoot(ctx, 1, library)
	if err != nil {
		t.Fatal(err)
	}
	probes := 0
	r := NewRunner(s, RunnerOptions{SettleAge: time.Millisecond, ProbeFile: func(_ context.Context, path string) (Probe, error) {
		probes++
		if _, err := os.Stat(path); err != nil {
			return Probe{}, err
		}
		return NewProbe(core.MediaInfo{Container: "matroska", Duration: time.Hour, Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}), nil
	}})
	defer r.Close()
	if err := s.SetLinkMount(ctx, root.ID, mount); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ScanRoot(ctx, strconv.FormatInt(root.ID, 10)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE local_files SET match_state='matched', match_kind='movie', tmdb=603, probe=NULL`); err != nil {
		t.Fatal(err)
	}
	releases, err := s.LocalReleases(ctx, TitleIdentity{TMDB: 603}, -1, 0)
	if err != nil || len(releases) != 1 {
		t.Fatalf("releases = %v, %v", releases, err)
	}
	rel := releases[0]
	id, _ := ParseGUID(rel.GUID)
	sidecars, err := s.SidecarStreams(ctx, id)
	if err != nil || len(sidecars) != 1 {
		t.Fatalf("subtitles = %v, %v", sidecars, err)
	}

	read := func(open func() (io.ReaderAt, io.Closer, error)) error {
		f, closer, err := open()
		if err != nil {
			return err
		}
		defer closer.Close()
		got := make([]byte, len(body))
		if _, err := f.ReadAt(got, 0); err != nil && err != io.EOF {
			return err
		}
		if !bytes.Equal(got, body) {
			t.Fatal("another file was opened")
		}
		return nil
	}
	ways := map[string]func() error{
		"play": func() error {
			return read(func() (io.ReaderAt, io.Closer, error) {
				src, err := s.OpenSourceGUID(ctx, rel.GUID, rel.ID)
				return src, src, err
			})
		},
		"indexed release": func() error { return s.CheckIndexedRelease(ctx, rel.GUID, rel.ID) },
		"file": func() error {
			return read(func() (io.ReaderAt, io.Closer, error) {
				f, err := s.OpenFile(ctx, id)
				return f, f, err
			})
		},
		"path": func() error {
			path, _, _, err := s.AbsolutePath(ctx, id)
			if err == nil {
				_, err = os.Stat(path)
			}
			return err
		},
		"subtitle": func() error {
			_, slot, _ := ParseSidecarRef(sidecars[0].ExternalURL[len("ether-subtitle:"):])
			_, _, err := s.OpenSidecar(ctx, id, slot)
			return err
		},
		"stream check": func() error {
			if _, err := s.db.ExecContext(ctx, `UPDATE local_files SET probe=NULL, probe_failed=0`); err != nil {
				t.Fatal(err)
			}
			probes = 0
			if err := r.EnsureProbed(ctx, id); err != nil {
				return err
			}
			if probes == 0 {
				return core.ErrNotAvailable
			}
			return nil
		},
	}
	for name, open := range ways {
		if err := open(); err != nil {
			t.Errorf("%s with the folder allowed: %v", name, err)
		}
	}

	// The links changed after the scan and lead somewhere else now.
	elsewhere := filepath.Join(base, "elsewhere")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	point := func(dir string) {
		t.Helper()
		for _, name := range []string{film, subtitle} {
			link := filepath.Join(folder, name)
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(dir, name), link); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, name := range []string{film, subtitle} {
		if err := os.WriteFile(filepath.Join(elsewhere, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	point(elsewhere)
	for name, open := range ways {
		if err := open(); err == nil {
			t.Errorf("%s follows a link out of the allowed folder", name)
		}
	}
	if why := OpenFailure(ways["play"]()); why != scan.ErrLinkOutside.Error() {
		t.Errorf("reason for a link out of the allowed folder = %q", why)
	}
	if err := os.Remove(filepath.Join(elsewhere, film)); err != nil {
		t.Fatal(err)
	}
	point(mount)
	if err := os.Rename(filepath.Join(mount, film), filepath.Join(mount, "away")); err != nil {
		t.Fatal(err)
	}
	if err := ways["play"](); OpenFailure(err) != fs.ErrNotExist.Error() || err.Error() != core.ErrNotAvailable.Error() {
		t.Errorf("a file that is gone: reason %q, text %q", OpenFailure(err), err)
	}
	if err := os.Rename(filepath.Join(mount, "away"), filepath.Join(mount, film)); err != nil {
		t.Fatal(err)
	}
	if err := ways["play"](); err != nil {
		t.Fatalf("play after the link is right again: %v", err)
	}

	if err := s.SetLinkMount(ctx, root.ID, ""); err != nil {
		t.Fatal(err)
	}
	for name, open := range ways {
		if err := open(); err == nil {
			t.Errorf("%s follows the link without permission", name)
		}
	}
}
