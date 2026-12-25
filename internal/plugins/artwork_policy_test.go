package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"testing"
)

func TestArtworkNetworkPolicyAllowsPublicCoverRedirectsAndBlocksLocal(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.m.deps.IsIndexerHost = func(host, _ string) bool {
		return host == "blocked-indexer.example"
	}

	man := baseManifest()
	man.Ether.Permissions.Network = []string{
		"api.catalog.example",
		"coverartarchive.org",
		"*.archive.org",
	}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := env.m.PreviewInstall(ctx, Source{
		Kind:     "studio",
		Manifest: raw,
		Files:    map[string][]byte{"dist/plugin.js": []byte("// x")},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := env.m.Install(ctx, preview, InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}

	const initial = "https://coverartarchive.org/release-group/11111111-2222-3333-4444-555555555555/front-500"
	scope, authorize, err := env.m.ArtworkNetworkPolicy(ctx, rec.ID, initial)
	if err != nil {
		t.Fatalf("ArtworkNetworkPolicy: %v", err)
	}
	if scope == "" || authorize == nil {
		t.Fatalf("expected non-empty scope and authorizer")
	}

	allowed := []string{
		initial,
		// Cover Art Archive redirects through apex archive.org before *.archive.org.
		"https://archive.org/download/mbid-11111111/cover_thumb500.jpg",
		"https://ia001.us.archive.org/12/items/mbid-11111111/cover_thumb500.jpg",
		// API-to-CDN cover redirect and scheme upgrade on public hosts.
		"https://api.catalog.example/album/42/image",
		"https://cdn-images.media.example/images/cover/abc/500x500.jpg",
		"http://cdn-images.media.example/images/cover/abc/500x500.jpg",
	}
	for _, rawURL := range allowed {
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := authorize(ctx, u); err != nil {
			t.Errorf("expected public artwork hop %q to be allowed, got %v", rawURL, err)
		}
	}

	denied := []string{
		"http://127.0.0.1:8080/cover.jpg",
		"http://192.168.1.50/cover.jpg",
		"http://169.254.169.254/latest/meta-data",
		"http://localhost/cover.jpg",
		"http://mediaserver.local/cover.jpg",
		"http://mediaserver.lan:4533/cover.jpg",
		"http://nas/cover.jpg",
		"https://blocked-indexer.example/cover.jpg",
		"https://user:pass@cdn-images.media.example/cover.jpg",
		"file:///etc/passwd",
	}
	for _, rawURL := range denied {
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := authorize(ctx, u); !errors.Is(err, ErrPermissionDenied) {
			t.Errorf("expected %q to be denied with ErrPermissionDenied, got %v", rawURL, err)
		}
	}

	// Explicitly granted local hosts become allowed and rotate the cache scope.
	if err := env.m.SetGrants(ctx, rec.ID, Grants{LocalHosts: []string{"mediaserver.lan:4533"}}); err != nil {
		t.Fatalf("SetGrants local host: %v", err)
	}
	localScope, localAuth, err := env.m.ArtworkNetworkPolicy(ctx, rec.ID, "http://mediaserver.lan:4533/cover.jpg")
	if err != nil {
		t.Fatalf("ArtworkNetworkPolicy with local grant: %v", err)
	}
	if localScope == scope {
		t.Fatalf("expected cache scope to change when local host grants change")
	}
	grantedLocal, _ := url.Parse("http://mediaserver.lan:4533/cover.jpg")
	if _, err := localAuth(ctx, grantedLocal); err != nil {
		t.Errorf("expected granted local host to be allowed, got %v", err)
	}
	otherLocal, _ := url.Parse("http://other.lan:4533/cover.jpg")
	if _, err := localAuth(ctx, otherLocal); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("expected ungranted local host to remain denied, got %v", err)
	}

	// Revoking network permission denies ArtworkNetworkPolicy entirely.
	if err := env.m.SetGrants(ctx, rec.ID, Grants{Revoked: []string{"network"}}); err != nil {
		t.Fatalf("SetGrants revoke network: %v", err)
	}
	if _, _, err := env.m.ArtworkNetworkPolicy(ctx, rec.ID, initial); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("revoked network: err = %v, want ErrPermissionDenied", err)
	}
}
