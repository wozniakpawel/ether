package subtitles

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A file whose start cannot be read is not read again by every play.
func TestFileMatchRemembersAnUnreadableFile(t *testing.T) {
	f := &polishFake{}
	svc := polishService(t, f, polishProviders{napiprojekt: true})
	budget := NewAutomaticBudget(store.OpenTest(t))
	src, reads := newStreamSource(12<<20).automatic(0), 0
	src.ReadAt = func(context.Context, []byte, int64) (int, error) { reads++; return 0, io.ErrUnexpectedEOF }
	for range 3 {
		if track, ok := svc.FileMatchTrack(t.Context(), budget, polishPlayback("pl"), src, "pl"); ok {
			t.Fatalf("track %+v", track)
		}
	}
	if reads != 1 {
		t.Fatalf("read the file %d times", reads)
	}
	// The look-up of a running play leaves that file alone as well.
	if _, err := runPolishAutomatic(t, t.Context(), svc, polishPlayback("pl"), src); err != nil || reads != 1 {
		t.Fatalf("the look-up read the file again: %d reads, %v", reads, err)
	}
	// A play that stopped says nothing about the file.
	other := polishPlayback("pl")
	other.Release = "Another.Release"
	for range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		src.ReadAt = func(ctx context.Context, _ []byte, _ int64) (int, error) { reads++; cancel(); return 0, ctx.Err() }
		svc.FileMatchTrack(ctx, budget, other, src, "pl")
	}
	if reads != 3 {
		t.Fatalf("a stopped play was remembered: %d reads", reads)
	}
}

// The list of unreadable files is the service's bounded one.
func TestUnreadableFilesStayBounded(t *testing.T) {
	svc := polishService(t, &polishFake{}, polishProviders{napiprojekt: true})
	budget := NewAutomaticBudget(store.OpenTest(t))
	src := newStreamSource(12 << 20).automatic(0)
	src.ReadAt = func(context.Context, []byte, int64) (int, error) { return 0, io.ErrUnexpectedEOF }
	svc.mu.Lock()
	for i := range 4096 {
		svc.negative["filler:"+string(rune(i))] = svc.now().Add(time.Hour)
	}
	svc.mu.Unlock()
	svc.FileMatchTrack(t.Context(), budget, polishPlayback("pl"), src, "pl")
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if len(svc.negative) != 4096 {
		t.Fatalf("%d entries, want the limit of 4096", len(svc.negative))
	}
}

// The owner's provider list decides, also when it changes during the read.
func TestFileMatchFollowsTheProviderList(t *testing.T) {
	list := func(on bool) []config.SubtitleProvider {
		return []config.SubtitleProvider{{ID: "napiprojekt", Kind: config.SubtitleProviderNapiProjekt, Enabled: on}}
	}
	for _, tc := range []struct {
		name              string
		before, meanwhile bool
		change            func(*Service)
		reads             int
	}{
		{"on", true, true, nil, 1},
		{"off", false, false, nil, 0},
		{"switched off during the read", true, false, nil, 1},
		{"settings changed during the read", true, true, func(s *Service) { s.UpdateConfig(config.OpenSubtitles{}) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &polishFake{}
			svc := polishService(t, f, polishProviders{napiprojekt: true})
			svc.UpdateProviders(list(tc.before))
			src, reads := newStreamSource(12<<20).automatic(0), 0
			read := src.ReadAt
			src.ReadAt = func(ctx context.Context, p []byte, off int64) (int, error) {
				reads++
				svc.UpdateProviders(list(tc.meanwhile))
				if tc.change != nil {
					tc.change(svc)
				}
				return read(ctx, p, off)
			}
			svc.FileMatchTrack(t.Context(), NewAutomaticBudget(store.OpenTest(t)), polishPlayback("pl"), src, "pl")
			asked := 0
			if tc.name == "on" {
				asked = 1
			}
			if got := len(f.requests()); reads != tc.reads || got != asked {
				t.Fatalf("read %d times and asked %d times, want %d and %d", reads, got, tc.reads, asked)
			}
		})
	}
}

// A failed read quotes the source's address, which stays out of the log.
func TestUnreadableFileLogHidesTheSource(t *testing.T) {
	var log strings.Builder
	svc := polishService(t, &polishFake{}, polishProviders{napiprojekt: true})
	svc.log = slog.New(slog.NewTextHandler(&log, nil))
	src := newStreamSource(12 << 20).automatic(0)
	src.ReadAt = func(context.Context, []byte, int64) (int, error) {
		return 0, errors.New(`Get "https://host.example/secret-path/film.mkv": refused`)
	}
	svc.FileMatchTrack(t.Context(), NewAutomaticBudget(store.OpenTest(t)), polishPlayback("pl"), src, "pl")
	if text := log.String(); !strings.Contains(text, "hash unavailable") || strings.Contains(text, "host.example") || strings.Contains(text, "secret-path") {
		t.Fatalf("log: %s", text)
	}
}

// Only a few files are matched at once: each match holds its source.
func TestFileMatchRunsAFewAtOnce(t *testing.T) {
	svc := polishService(t, &polishFake{}, polishProviders{napiprojekt: true})
	budget := NewAutomaticBudget(store.OpenTest(t))
	reading, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	for i := range fileMatchSlots {
		p := polishPlayback("pl")
		p.Release = polishRelease + string(rune('a'+i)) // each its own file
		src := newStreamSource(12 << 20).automatic(0)
		src.ReadAt = func(ctx context.Context, _ []byte, _ int64) (int, error) {
			reading <- struct{}{}
			<-release
			return 0, io.ErrUnexpectedEOF
		}
		go func() {
			svc.FileMatchTrack(t.Context(), budget, p, src, "pl")
			done <- struct{}{}
		}()
	}
	for range fileMatchSlots {
		<-reading
	}
	extra := polishPlayback("pl")
	extra.Release = "One.Too.Many"
	src := newStreamSource(12 << 20).automatic(0)
	src.ReadAt = func(context.Context, []byte, int64) (int, error) {
		t.Error("a match beyond the limit read its file")
		return 0, io.ErrUnexpectedEOF
	}
	if _, ok := svc.FileMatchTrack(t.Context(), budget, extra, src, "pl"); ok {
		t.Fatal("a match beyond the limit found a track")
	}
	close(release)
	for range fileMatchSlots {
		<-done
	}
	// With a slot free again, the file is read.
	read := false
	src.ReadAt = func(context.Context, []byte, int64) (int, error) { read = true; return 0, io.ErrUnexpectedEOF }
	if svc.FileMatchTrack(t.Context(), budget, extra, src, "pl"); !read {
		t.Fatal("the file was not read once a slot was free")
	}
}

// NapiProjekt's subtitle for the opened file and another provider's fetched
// offer can both arrive for one language. Whichever comes first, the owner's
// order of the providers decides which of them stays the title's subtitle.
func TestOwnerOrderDecidesBetweenFileMatchAndOffer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		providers  []string
		offerFirst bool
		want       string
	}{
		{"NapiProjekt first, its match arrives first", []string{config.SubtitleProviderNapiProjekt, config.SubtitleProviderNapisy24}, false, napiprojektTitle},
		{"NapiProjekt first, the offer arrives first", []string{config.SubtitleProviderNapiProjekt, config.SubtitleProviderNapisy24}, true, napiprojektTitle},
		{"NapiProjekt last, its match arrives first", []string{config.SubtitleProviderNapisy24, config.SubtitleProviderNapiProjekt}, false, "Napisy24"},
		{"NapiProjekt last, the offer arrives first", []string{config.SubtitleProviderNapisy24, config.SubtitleProviderNapiProjekt}, true, "Napisy24"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := newStreamSource(12 << 20)
			hash, _ := NapiHash(bytes.NewReader(stream.data), int64(len(stream.data)))
			f := &polishFake{napi: map[string][]byte{hash: []byte("{25}{50}Z pliku\r\n")}}
			svc := polishService(t, f, polishProviders{napisy24: true, napiprojekt: true})
			var list []config.SubtitleProvider
			order := map[string]int{}
			for i, kind := range tc.providers {
				list = append(list, config.SubtitleProvider{ID: kind, Kind: kind, Enabled: true})
				order[kind] = i
			}
			svc.UpdateProviders(list)
			p := polishPlayback("pl")
			src := PreparedTrackSource{ReleaseID: "copy"}
			// The other provider's offer, as its search at the start leaves it.
			offer := preparedTrackOffer{key: svc.preparedLookupKey(p, src, "pl"), viewer: p.Viewer, source: src, title: *p.Title, until: time.Now().Add(time.Hour),
				match: Candidate{FileID: 7, Language: "pl", Release: polishRelease, Provider: "Napisy24", ProviderID: config.SubtitleProviderNapisy24, providerOrder: order[config.SubtitleProviderNapisy24]}}
			id := core.PreparedSubtitleURLPrefix + "offer"
			svc.prepared.mu.Lock()
			svc.prepared.offers = map[string]preparedTrackOffer{id: offer}
			svc.prepared.mu.Unlock()
			if got, want := svc.FileMatchBeforeOffer(id), tc.want == napiprojektTitle; got != want {
				t.Errorf("the file's subtitle goes first: %t, want %t", got, want)
			}
			// The offer's file is fetched: stored, then recorded for the title.
			fetched := func() {
				file := cacheID(p.Title, "pl", offer.match.FileID)
				for _, format := range []string{"srt", "vtt"} {
					if err := os.WriteFile(filepath.Join(svc.dir, file+"."+format), []byte("1\n00:00:00,000 --> 00:00:01,000\nZ oferty\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				svc.recordPreparedSelection(offer, file)
			}
			matched := func() {
				if track, ok := svc.FileMatchTrack(t.Context(), NewAutomaticBudget(store.OpenTest(t)), p, stream.automatic(25), "pl"); !ok || track.ProviderTitle != napiprojektTitle {
					t.Fatalf("the file's subtitle was not stored: %+v", track)
				}
			}
			if tc.offerFirst {
				fetched()
				matched()
			} else {
				matched()
				fetched()
			}
			sel, ok := svc.loadSelection(p.Title, "pl", polishRelease, p.Preferences)
			if !ok || sel.ProviderTitle != tc.want {
				t.Fatalf("the title's subtitle is from %q (%t), want %s", sel.ProviderTitle, ok, tc.want)
			}
		})
	}
}
