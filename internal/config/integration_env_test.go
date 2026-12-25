package config

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestIntegrationEnvironmentLocksKeepConsoleSettings(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *Config) error {
		c.Trakt.ClientSecret = "saved-secret"
		c.Prowlarr.URL = "https://saved.example.com"
		c.Server.Port = 32499
		c.Frontends = map[string]Frontend{"jellyfin": {Enabled: true, PublishedAddresses: []string{"https://saved-jf.example.com"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, variable := range integrationEnvironment {
		value := "override-value"
		if variable == "ETHER_PROWLARR_URL" {
			value = "https://prowlarr.example.com"
		}
		t.Setenv(variable, value)
	}
	t.Setenv(PublishedAddressesEnv, "jellyfin=https://JF.example.com/,vela=https://vela.example.com,plex=http://192.168.1.5:32400")
	t.Setenv("ETHER_PORT", "32566")
	t.Setenv("ETHER_SEEK_PREVIEWS", "off")
	t.Setenv(PlexMediaDirEnv, "/plex/Media")
	store, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := store.Get()
	if got.Transcode.PlexMediaDir != "/plex/Media" || got.Transcode.SeekPreviews || store.EnvironmentLock("transcode.seekPreviews") != "ETHER_SEEK_PREVIEWS" || got.Server.Port != 32566 || !got.Trakt.Enabled || !got.Simkl.Enabled ||
		got.Trakt.ClientSecret != "override-value" || got.Markers.SkipDBAPIKey != "override-value" ||
		got.Frontends["jellyfin"].EffectivePublishedAddresses()[0] != "https://jf.example.com" ||
		!slices.Equal(got.Plex.EffectiveCustomURLs(), []string{"http://192.168.1.5:32400"}) {
		t.Fatalf("missing effective environment values")
	}
	if got := len(store.EnvironmentLocks()); got != len(integrationEnvironment)+8 {
		t.Fatalf("reported %d environment locks", got)
	}
	err = store.Update(func(c *Config) error {
		c.Trakt.Enabled = false
		return nil
	})
	var lock *OperatorLockError
	if !errors.As(err, &lock) || lock.Path != "trakt.enabled" {
		t.Fatalf("changed a locked switch: %v", err)
	}
	if err := store.Update(func(c *Config) error {
		c.Server.FriendlyName = "Saved name"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"override-value", "https://jf.example.com", "https://vela.example.com", "https://prowlarr.example.com"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatal("an override was persisted")
		}
	}
	for _, variable := range store.EnvironmentLocks() {
		t.Setenv(variable, "")
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got = reopened.Get()
	if !got.Transcode.SeekPreviews || got.Server.Port != 32499 || got.Prowlarr.URL != "https://saved.example.com" || got.Trakt.Enabled ||
		got.Trakt.ClientSecret != "saved-secret" || got.Server.FriendlyName != "Saved name" ||
		got.Frontends["jellyfin"].EffectivePublishedAddresses()[0] != "https://saved-jf.example.com" {
		t.Fatalf("saved values did not return after removing overrides")
	}
	if _, ok := got.Frontends["vela"]; ok {
		t.Fatal("environment-only frontend entry was persisted")
	}
}

func TestMaintenanceEnvironmentLocks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ETHER_MAINTENANCE_START", "23:00")
	t.Setenv("ETHER_MAINTENANCE_END", "02:00")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := s.Get().Updates
	if cfg.MaintenanceStart != "23:00" || cfg.MaintenanceEnd != "02:00" {
		t.Fatalf("wrong effective window: %+v", cfg)
	}
	if s.EnvironmentLock("updates.maintenanceStart") != "ETHER_MAINTENANCE_START" {
		t.Fatal("missing lock source")
	}
	if err := s.Update(func(c *Config) error {
		c.Updates.MaintenanceStart = "03:00"
		return nil
	}); err == nil {
		t.Fatal("changed a locked time")
	}
	t.Setenv("ETHER_MAINTENANCE_START", "26:00")
	if _, err := Open(dir); err == nil {
		t.Fatal("accepted an invalid clock time")
	}
}

func TestPlexLANViewerEnvironmentOverride(t *testing.T) {
	dir := t.TempDir()
	saved, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := saved.Update(func(c *Config) error {
		c.Plex.LANViewerID = 42
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(PlexLANViewerEnv, "0")
	locked, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := locked.Read().Plex.LANViewerID; got != 0 {
		t.Fatalf("environment did not disable the saved viewer: %d", got)
	}
	if err := locked.Update(func(c *Config) error {
		c.Server.FriendlyName = "Updated server name"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(PlexLANViewerEnv, "")
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.Read().Plex.LANViewerID; got != 42 {
		t.Fatalf("saved viewer after unsetting the variable = %d, want 42", got)
	}
	t.Setenv(PlexLANViewerEnv, "-1")
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), PlexLANViewerEnv) {
		t.Fatalf("invalid environment ID was accepted: %v", err)
	}
}

func TestJellyfinWebEnvironmentPreservesSavedLook(t *testing.T) {
	t.Setenv("ETHER_JELLYFIN_WEB_THEME", "mochi")
	t.Setenv("ETHER_JELLYFIN_CUSTOM_CSS", "")
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	raw := Config{Frontends: map[string]Frontend{"jellyfin": {
		Enabled:  true,
		Settings: map[string]any{"webTheme": "index", "customCss": "body {}"},
	}}}
	effective := store.effectiveConfig(raw).Frontends["jellyfin"].Settings
	if effective["webTheme"] != "mochi" || effective["customCss"] != "" {
		t.Fatalf("missing effective Jellyfin overrides: %v", effective)
	}
	next, err := store.prepareUpdate(raw, func(c *Config) error {
		c.Frontends["jellyfin"].Settings["discovery"] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	saved := next.Frontends["jellyfin"].Settings
	if saved["webTheme"] != "index" || saved["customCss"] != "body {}" || saved["discovery"] != true {
		t.Fatalf("wrong saved settings: %v", saved)
	}
}

func TestLogLevelEnvironmentLockSurvivesConfigEdit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(LogLevelEnv, "")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update(func(c *Config) error {
		c.Server.LogLevel = "error"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv(LogLevelEnv, " DEBUG+1 ")
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	const want = "debug+1"
	if level, lock := s.Read().Server.LogLevel, s.EnvironmentLocks()["server.logLevel"]; level != want || lock != LogLevelEnv {
		t.Fatalf("effective level = %q, environment lock = %q", level, lock)
	}
	var liveLevel string
	s.Subscribe(func(c Config) { liveLevel = c.Server.LogLevel })
	if err := s.Update(func(c *Config) error {
		c.Server.FriendlyName = "Edited server"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if liveLevel != want {
		t.Fatalf("subscriber level = %q, want %q", liveLevel, want)
	}
	err = s.Update(func(c *Config) error {
		c.Server.LogLevel = "info"
		return nil
	})
	var lock *OperatorLockError
	if !errors.As(err, &lock) || lock.Path != "server.logLevel" {
		t.Fatalf("changing the locked level returned %v", err)
	}

	t.Setenv(LogLevelEnv, "")
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if level, lock := reopened.Read().Server.LogLevel, reopened.EnvironmentLock("server.logLevel"); level != "error" || lock != "" {
		t.Fatalf("saved level = %q, environment lock = %q", level, lock)
	}
}
