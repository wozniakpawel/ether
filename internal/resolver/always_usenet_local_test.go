package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// "Always Usenet" uses only Usenet releases and local files. A local file the
// owner pinned or the viewer picked by hand plays with it as without it.
func TestAlwaysUsenetKeepsChosenLocalFiles(t *testing.T) {
	file := func(id, height string, size int64) core.Release {
		r := withParsed(rel("local:"+id, "The.Signal.1999."+height+".WEB-DL.AAC2.0.H264-GRP.mkv", size))
		r.Protocol, r.GUID = "direct", "local-file:"+id
		return r
	}
	better, chosen := file("41", "1080p", 4000), file("42", "720p", 2000)
	debrid := withParsed(rel("debrid", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 5000))
	debrid.Protocol, debrid.InfoHash = core.ProtocolTorrent, "0123456789012345678901234567890123456789"
	for _, tc := range []struct {
		name    string
		release core.Release
		pin     bool
		want    string
	}{
		{name: "pinned file", release: chosen, pin: true, want: "local:42"},
		{name: "file picked by hand", release: chosen, want: "local:42"},
		{name: "pin on another source is still skipped", release: debrid, pin: true, want: "local:41"},
	} {
		for _, always := range []bool{false, true} {
			if !always && tc.release.ID == debrid.ID {
				continue
			}
			cfg := testCfg()
			if always {
				cfg.Resolver.SourcePreference, cfg.Resolver.SourceAlwaysFirst = PreferUsenet, true
			}
			remote := withParsed(rel("remote", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 6000))
			remote.Protocol = core.ProtocolUsenet
			indexer := &countedPresence{fakeIndexer: fakeIndexer{releases: []core.Release{remote}}, files: []core.Release{better, chosen}}
			s := New(indexer, fakeHealth{}, store.OpenTest(t), cfg, Options{})
			defer s.Close()
			req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: &core.User{ID: 7}}
			if tc.pin {
				if _, err := s.Pin(t.Context(), req.Title.Key, req.Title.Title, tc.release, ""); err != nil {
					t.Fatal(err)
				}
			} else {
				req.Prefer, req.PreferredOnly = tc.release.ID, true
			}
			got, err := s.Resolve(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), req)
			if err != nil {
				t.Errorf("%s, always Usenet %v: %v, want %s", tc.name, always, err, tc.want)
			} else if got.Release.ID != tc.want {
				t.Errorf("%s, always Usenet %v: plays %s, want %s", tc.name, always, got.Release.ID, tc.want)
			}
		}
	}
}
