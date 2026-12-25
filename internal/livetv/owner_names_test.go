package livetv

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestOwnerChannelNamesSurviveRefresh(t *testing.T) {
	var suffix atomic.Value
	suffix.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		list := "#EXTM3U\n"
		for _, id := range []string{"one", "two", "three"} {
			list += "#EXTINF:-1 tvg-id=\"" + id + ".us\" tvg-name=\"US: " + id + "\",US: " + id + " FHD" + suffix.Load().(string) + "\nhttps://stream.example/" + id + ".m3u8\n"
		}
		_, _ = w.Write([]byte(list))
	}))
	defer srv.Close()
	s := testService(t, Options{HTTPClient: srv.Client()})
	ctx := t.Context()
	if _, err := s.ImportSource(ctx, Source{ID: "iptv", Name: "Provider", PlaylistURL: srv.URL + "/live.m3u"}); err != nil {
		t.Fatal(err)
	}
	refresh := func(next string) {
		t.Helper()
		suffix.Store(next)
		if _, err := s.RefreshSource(ctx, "iptv"); err != nil {
			t.Fatal(err)
		}
	}
	// The console reads whole channels and sends them back whole.
	read := func(guide string) Channel {
		t.Helper()
		var cs []Channel
		if code := ownerJSON(t, s, "GET", "/channels", "", &cs); code != 200 {
			t.Fatalf("GET /channels: %d", code)
		}
		for _, c := range cs {
			if c.ProviderGuideID == guide {
				return c
			}
		}
		t.Fatalf("no channel %s", guide)
		return Channel{}
	}
	save := func(c Channel) {
		t.Helper()
		body, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if code := ownerJSON(t, s, "PUT", "/channels/"+c.ID, string(body), &Channel{}); code != 200 {
			t.Fatalf("PUT: %d", code)
		}
	}
	expect := func(when, guide, want string) Channel {
		t.Helper()
		c := read(guide)
		if c.Name != want {
			t.Errorf("%s: %s is called %q, want %q", when, guide, c.Name, want)
		}
		return c
	}

	// Versions up to 0.4.1 stored a typed name and nothing else.
	before := func(name string) {
		t.Helper()
		c, err := s.Channel(ctx, read("three.us").ID)
		if err != nil {
			t.Fatal(err)
		}
		c.Name = name
		raw, err := marshalStoredChannel(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.o.DB.ExecContext(ctx, `UPDATE livetv_channels SET data=? WHERE id=?`, string(raw), c.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.o.DB.ExecContext(ctx, `UPDATE livetv_channel_epoch SET generation=generation+1 WHERE id=1`); err != nil {
			t.Fatal(err)
		}
	}
	before("Typed before")
	refresh("")
	if got := expect("typed before the update", "three.us", "Typed before"); got.sourceName() != "US: three FHD" {
		t.Errorf("the source's name is %q", got.sourceName())
	}
	c3 := read("three.us")
	c3.Name = c3.sourceName()
	save(c3)

	stale := read("two.us")
	c := read("one.us")
	id := c.ID
	c.Name = "My news"
	save(c)
	refresh("")
	expect("after a refresh", "one.us", "My news")

	refresh(" New")
	c = expect("the source renames it", "one.us", "My news")
	if c.ID != id || c.sourceName() != "US: one FHD New" {
		t.Errorf("the renamed channel is %q, the source calls it %q", c.ID, c.sourceName())
	}
	expect("a channel nobody renamed follows the source", "two.us", "US: two FHD New")

	// A page opened before the source's rename saves something else.
	stale.Favorite = true
	save(stale)
	if got := expect("a save from an old page", "two.us", "US: two FHD New"); !got.Favorite {
		t.Error("the save itself was lost")
	}
	refresh(" Newer")
	expect("and it still follows the source", "two.us", "US: two FHD Newer")

	c = expect("another refresh", "one.us", "My news")
	c.Favorite = true
	save(c)
	refresh(" Newer")
	c = expect("another edit keeps the name", "one.us", "My news")

	c.Name = c.sourceName()
	save(c)
	refresh(" Last")
	expect("the source's own name again", "one.us", "US: one FHD Last")

	// A change that names no earlier name, as from an assistant.
	c, err := s.Channel(ctx, read("three.us").ID)
	if err != nil {
		t.Fatal(err)
	}
	c.Name = "Third"
	if _, err := s.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	refresh(" Last")
	expect("renamed without the console", "three.us", "Third")
}
