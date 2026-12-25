package resolver

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The owner's own file comes first. Limits that choose among copies on the net
// do not shut it out. Its picture size and its language still do.
func TestOwnFileComesBeforeTheProfilesLimits(t *testing.T) {
	score := 100
	rule := func(action, field, operator, value string) []core.ReleaseRule {
		return []core.ReleaseRule{{ID: "r", Name: action, Action: action, Conditions: []core.ReleaseCondition{{Field: field, Operator: operator, Value: value}}}}
	}
	for _, tc := range []struct {
		name   string
		change func(*core.QualityProfile)
		want   string
	}{
		{"no limits", func(*core.QualityProfile) {}, "local:42"},
		{"largest size", func(p *core.QualityProfile) { p.MaxSizeMBPerMin = 20 }, "local:42"},
		{"smallest size", func(p *core.QualityProfile) { p.MinSizeMBPerMin = 200 }, "local:42"},
		{"score", func(p *core.QualityProfile) { p.MinCustomFormatScore = &score }, "local:42"},
		{"rule against its name", func(p *core.QualityProfile) { p.ReleaseRules = rule("avoid", "name", "contains", "Signal (1999)") }, "local:42"},
		{"rule it does not meet", func(p *core.QualityProfile) { p.ReleaseRules = rule("require", "name", "contains", "WEB-DL") }, "local:42"},
		{"picture too large", func(p *core.QualityProfile) { p.MaxHeight = 720 }, "small"},
		{"language it does not have", func(p *core.QualityProfile) {
			p.Language, p.AudioLanguageMode = "fr", core.AudioLanguageModeRequired
		}, "small"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := rel("local:42", "The Signal (1999).mkv", 8000)
			file.Protocol, file.GUID, file.Indexer, file.TitleIDs, file.TitleIDsEchoed = "direct", "local-file:42", "Local files", matrixTitle().IDs, true
			file = withParsed(file)
			file.Info.Height, file.Info.VideoCodec, file.Info.AudioCodec, file.Info.Container = 1080, "h264", "ac3", "mkv"
			file.Info.Languages = []string{"en"}
			small := withParsed(rel("small", "The.Signal.1999.FRENCH.720p.WEB-DL.DDP5.1.H.264-GRP", 3000))
			small.Protocol = core.ProtocolUsenet
			indexer := &countedPresence{fakeIndexer: fakeIndexer{releases: []core.Release{small}}, files: []core.Release{file}}
			cfg := testCfg()
			for i := range cfg.Quality.Profiles {
				tc.change(&cfg.Quality.Profiles[i])
			}
			s := New(indexer, fakeHealth{}, store.OpenTest(t), cfg, Options{ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
				if r.ID != file.ID {
					return core.MediaInfo{}, false
				}
				return core.MediaInfo{Container: "mkv", Size: r.Size, FileSize: r.Size, Duration: 136 * time.Minute, BitrateKbps: 8000, Streams: []core.StreamInfo{
					{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
					{Index: 1, Type: "audio", Codec: "ac3", Language: "eng", Channels: 6},
				}}, true
			}})
			defer s.Close()
			got, err := s.Resolve(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: &core.User{ID: 7}})
			if err != nil || got.Release.ID != tc.want {
				t.Fatalf("plays %v, %v; want %s", got, err, tc.want)
			}
		})
	}
}
