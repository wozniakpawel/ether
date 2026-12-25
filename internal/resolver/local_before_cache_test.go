package resolver

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A film in the owner's folders plays from there, also when Ether still has a
// copy it fetched earlier, in whatever quality.
func TestLocalFileBeatsACachedCopy(t *testing.T) {
	for _, protocol := range []core.Protocol{"plex", "jellyfin", "vela"} {
		for _, guid := range []string{"local-file:42", "plugin:folders:file:/media/signal.mkv"} {
			for _, tc := range []struct {
				name   string
				cached int // height of the copy played before, 0 = never played
				local  int
				unfit  bool // the local file lacks the viewer's language
			}{
				{name: "never played", local: 1080},
				{name: "same quality cached", cached: 1080, local: 1080},
				{name: "better quality cached", cached: 1080, local: 720},
				{name: "file in another language", cached: 1080, local: 1080, unfit: true},
			} {
				t.Run(string(protocol)+"/"+guid[:5]+"/"+tc.name, func(t *testing.T) {
					names := map[int]string{720: "The.Signal.1999.720p.WEB-DL.AAC2.0.H264-GRP", 1080: "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP"}
					local := withParsed(rel("local", names[tc.local]+".mkv", 4000))
					local.Protocol, local.GUID = "direct", guid
					remote := withParsed(rel("remote", names[max(tc.cached, 1080)], 6000))
					remote.Protocol = core.ProtocolUsenet
					indexer := &localFirstIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{remote}}}
					now := time.Now()
					s := New(indexer, fakeHealth{}, store.OpenTest(t), testCfg(), Options{Now: func() time.Time { return now }, ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
						height, language := tc.local, "en"
						if r.ID == remote.ID {
							height = max(tc.cached, 1080)
						} else if tc.unfit {
							language = "ja"
						}
						return core.MediaInfo{Container: "mp4", Size: r.Size, FileSize: r.Size, Duration: 2 * time.Hour, BitrateKbps: 4000, Streams: []core.StreamInfo{
							{Index: 0, Type: "video", Codec: "h264", Height: height, Width: height * 16 / 9},
							{Index: 1, Type: "audio", Codec: "aac", Language: language, Channels: 2}}}, true
					}})
					defer s.Close()
					req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: &core.User{ID: 7, AudioLanguages: []string{"en"}}}
					req.Client.Protocol = protocol
					play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
					var stored *core.Resolution
					if tc.cached != 0 {
						var err error
						if stored, err = s.Resolve(play, req); err != nil || stored.Release.ID != remote.ID {
							t.Fatalf("first play = %+v, %v", stored, err)
						}
						s.SetLocalCacheStates(func(_ context.Context, ids []string) map[string]core.ReleaseCacheState {
							out := map[string]core.ReleaseCacheState{}
							for _, id := range ids {
								if id == remote.ID {
									out[id] = core.ReleaseCacheState{Bytes: remote.Size, Size: remote.Size, LastPlayed: now.Add(-time.Hour)}
								}
							}
							return out
						})
					}
					if guid[:5] == "local" {
						indexer.arr = []core.Release{local}
					} else {
						indexer.folders = []core.Release{local}
					}
					var got *core.Resolution
					var err error
					if stored != nil {
						got, err = s.RecheckPreparedAuto(play, req, stored) // as Play does with the version played last
					} else {
						got, err = s.Resolve(play, req)
					}
					if err != nil {
						t.Fatal(err)
					}
					want := local.ID
					if tc.unfit {
						want = remote.ID
					}
					if got.Release.ID != want {
						t.Errorf("plays %s (%s), want %s", got.Release.ID, got.SelectionDetail, want)
					}
					// A film begun on another copy asks for the owner's own file alone.
					own := s.ResolveOwnFile(play, req)
					if want := guid[:5] == "local" && !tc.unfit; (own != nil) != want || own != nil && own.Release.ID != local.ID {
						t.Errorf("own file %+v, want one: %v", own, want)
					}
					broken := req
					broken.Exclude = []string{local.ID}
					if own := s.ResolveOwnFile(play, broken); own != nil {
						t.Errorf("a file that broke comes again: %s", own.Release.ID)
					}
					byHand := req
					byHand.Prefer = remote.ID
					if own := s.ResolveOwnFile(play, byHand); own != nil {
						t.Errorf("a copy picked by hand gives way to %s", own.Release.ID)
					}
				})
			}
		}
	}
}

type countedPresence struct {
	fakeIndexer
	files    []core.Release
	present  atomic.Int32
	reads    atomic.Int32
	searches atomic.Int32
}

func (i *countedPresence) MayHaveLocalFile(context.Context, core.SearchRequest) bool {
	i.present.Add(1)
	return len(i.files) != 0
}

func (i *countedPresence) NativeLocalFileReleases(context.Context, core.SearchRequest) []core.Release {
	i.reads.Add(1)
	return i.files
}

func (i *countedPresence) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	i.searches.Add(1)
	return i.fakeIndexer.Search(ctx, req)
}

// What the owner or the viewer decided stays: a pinned version, one picked by
// hand, and the best of several files. Without a local file the cached copy
// still plays without a search and without looking for files.
func TestLocalFileBeforeCacheKeepsChoices(t *testing.T) {
	file := func(id, height string, size int64) core.Release {
		r := withParsed(rel(id, "The.Signal.1999."+height+".WEB-DL.AAC2.0.H264-GRP.mkv", size))
		r.Protocol, r.GUID = "direct", "local-file:"+id
		return r
	}
	small, large := file("41", "720p", 2000), file("42", "1080p", 4000)
	for _, tc := range []struct {
		name  string
		files []core.Release
		next  bool // the next episode of a show
		setup func(*testing.T, *Service, *core.ResolveRequest, core.Release)
		want  string
	}{
		{name: "no local file", want: "remote"},
		{name: "next episode", next: true, files: []core.Release{file("43", "720p", 2000)}, want: "43"},
		{name: "several files", files: []core.Release{small, large}, want: "42"},
		{name: "pinned by the owner", files: []core.Release{large}, want: "remote", setup: func(t *testing.T, s *Service, req *core.ResolveRequest, remote core.Release) {
			if _, err := s.Pin(t.Context(), req.Title.Key, req.Title.Title, remote, ""); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "picked by hand", files: []core.Release{large}, want: "remote", setup: func(_ *testing.T, _ *Service, req *core.ResolveRequest, remote core.Release) {
			req.Prefer, req.PreferredOnly = remote.ID, true
		}},
		{name: "file failed before", files: []core.Release{large}, want: "remote", setup: func(_ *testing.T, _ *Service, req *core.ResolveRequest, _ core.Release) {
			req.Exclude = []string{large.ID}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := withParsed(rel("remote", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 6000))
			remote.Protocol = core.ProtocolUsenet
			now := time.Now()
			title, files := matrixTitle(), tc.files
			if tc.next {
				title = &core.Title{Key: core.EpisodeKey(1396, 1, 2), Type: core.TypeEpisode, IDs: core.IDs{TMDB: 1396}, ShowTitle: "Boundary Bay", ShowKey: core.ShowKey(1396),
					Title: "Low Tide", Season: 1, Episode: 2, Year: 2008, Runtime: 48 * time.Minute, Released: now.AddDate(-1, 0, 0)}
				for _, r := range []*core.Release{&remote, &files[0]} {
					r.Name = strings.Replace(r.Name, "The.Signal.1999", "Boundary.Bay.S01E02", 1)
					*r = withParsed(*r)
				}
			}
			indexer := &countedPresence{fakeIndexer: fakeIndexer{releases: []core.Release{remote}}}
			s := New(indexer, fakeHealth{}, store.OpenTest(t), testCfg(), Options{Now: func() time.Time { return now }, ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
				return core.MediaInfo{Container: "mp4", Size: r.Size, FileSize: r.Size, Duration: 2 * time.Hour, BitrateKbps: 4000, Streams: []core.StreamInfo{
					{Index: 0, Type: "video", Codec: "h264", Height: r.Info.Height, Width: r.Info.Height * 16 / 9},
					{Index: 1, Type: "audio", Codec: "aac", Language: "en", Channels: 2}}}, true
			}})
			defer s.Close()
			req := core.ResolveRequest{Title: title, Client: webCaps(), User: &core.User{ID: 7, AudioLanguages: []string{"en"}}}
			play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			stored, err := s.Resolve(play, req)
			if err != nil || stored.Release.ID != remote.ID {
				t.Fatalf("first play = %+v, %v", stored, err)
			}
			s.SetLocalCacheStates(func(context.Context, []string) map[string]core.ReleaseCacheState {
				return map[string]core.ReleaseCacheState{remote.ID: {Bytes: remote.Size, Size: remote.Size, LastPlayed: now.Add(-time.Hour)}}
			})
			indexer.files = files
			if tc.setup != nil {
				tc.setup(t, s, &req, remote)
			}
			indexer.present.Store(0)
			indexer.reads.Store(0)
			indexer.searches.Store(0)
			got, err := s.RecheckPreparedAuto(play, req, stored)
			if err != nil {
				t.Fatal(err)
			}
			if got.Release.ID != tc.want {
				t.Fatalf("plays %s (%s), want %s", got.Release.ID, got.SelectionDetail, tc.want)
			}
			if len(tc.files) == 0 && (indexer.present.Load() != 1 || indexer.reads.Load() != 0 || indexer.searches.Load() != 0) {
				t.Errorf("without local files: asked %d times, read %d times, searched %d times, want 1, 0 and 0", indexer.present.Load(), indexer.reads.Load(), indexer.searches.Load())
			}
		})
	}
}
