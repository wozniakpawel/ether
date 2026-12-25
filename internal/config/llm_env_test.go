package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func TestEnvAIDefaultParsingAndFileVariant(t *testing.T) {
	t.Setenv(AIBaseURLEnv, "")
	t.Setenv(AIAPIKeyEnv, "")
	t.Setenv(AIAPIKeyFileEnv, "")
	t.Setenv(AIModelEnv, "")

	if spec, err := EnvAIDefault(); err != nil || spec.Valid() {
		t.Fatalf("empty env: spec=%+v err=%v", spec, err)
	}

	// Missing model is rejected.
	t.Setenv(AIBaseURLEnv, "https://ai.example.com/v1/")
	if spec, err := EnvAIDefault(); err == nil || spec.Valid() {
		t.Fatalf("missing model should error: spec=%+v err=%v", spec, err)
	}

	// Invalid URL scheme is rejected.
	t.Setenv(AIModelEnv, "gpt-4o-mini")
	t.Setenv(AIBaseURLEnv, "ftp://ai.example.com/v1")
	if spec, err := EnvAIDefault(); err == nil || spec.Valid() {
		t.Fatalf("invalid URL should error: spec=%+v err=%v", spec, err)
	}

	// Valid URL + model without key is allowed (e.g. pod-identity gateway).
	t.Setenv(AIBaseURLEnv, "http://ai-gateway.internal/v1/")
	spec, err := EnvAIDefault()
	if err != nil || !spec.Valid() || spec.BaseURL != "http://ai-gateway.internal/v1" || spec.Model != "gpt-4o-mini" || spec.APIKey != "" {
		t.Fatalf("valid keyless default: spec=%+v err=%v", spec, err)
	}

	// _FILE variant supplies trimmed secret when ETHER_AI_API_KEY is unset.
	keyPath := filepath.Join(t.TempDir(), "ai-key")
	if err := os.WriteFile(keyPath, []byte("  sk-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(AIAPIKeyFileEnv, keyPath)
	spec, err = EnvAIDefault()
	if err != nil || spec.APIKey != "sk-from-file" {
		t.Fatalf("_FILE variant: spec=%+v err=%v", spec, err)
	}

	// Direct ETHER_AI_API_KEY takes precedence over _FILE.
	t.Setenv(AIAPIKeyEnv, "sk-direct")
	spec, err = EnvAIDefault()
	if err != nil || spec.APIKey != "sk-direct" {
		t.Fatalf("direct env precedence: spec=%+v err=%v", spec, err)
	}

	// Unreadable _FILE (when direct env is unset) fails cleanly.
	t.Setenv(AIAPIKeyEnv, "")
	t.Setenv(AIAPIKeyFileEnv, filepath.Join(t.TempDir(), "missing-key"))
	if spec, err := EnvAIDefault(); err == nil || spec.Valid() {
		t.Fatalf("missing key file should error: spec=%+v err=%v", spec, err)
	}
}

func TestEnvAIDefaultFirstApplyAndNotPersisted(t *testing.T) {
	t.Setenv(AIBaseURLEnv, "http://ai-gateway.internal/v1")
	t.Setenv(AIAPIKeyEnv, "sk-env-secret-value")
	t.Setenv(AIAPIKeyFileEnv, "")
	t.Setenv(AIModelEnv, "default-model")

	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	stored := s.Get().LLM
	if !stored.UsingBuiltIn() {
		t.Fatalf("expected UsingBuiltIn on fresh instance: %+v", stored)
	}
	if !stored.DefaultApplied || stored.OwnerConfigured {
		t.Fatalf("expected DefaultApplied=true OwnerConfigured=false: %+v", stored)
	}
	eff := stored.Effective()
	if !eff.Enabled || !eff.BuiltIn || eff.Provider != LLMProviderCustom ||
		eff.BaseURL != "http://ai-gateway.internal/v1" ||
		eff.APIKey != "sk-env-secret-value" ||
		eff.Model != "default-model" {
		t.Fatalf("unexpected effective built-in LLM: %+v", eff)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"ai-gateway.internal", "sk-env-secret-value", "default-model", `"builtIn"`} {
		if strings.Contains(string(raw), leaked) {
			t.Fatalf("config.json leaked %q: %s", leaked, raw)
		}
	}
}

func TestEnvAIDefaultOwnerChoiceSticksAcrossRestart(t *testing.T) {
	t.Setenv(AIBaseURLEnv, "http://ai-gateway.internal/v1")
	t.Setenv(AIAPIKeyEnv, "sk-env-secret")
	t.Setenv(AIAPIKeyFileEnv, "")
	t.Setenv(AIModelEnv, "default-model")

	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Get().LLM.UsingBuiltIn() {
		t.Fatal("expected initial built-in default")
	}

	// Owner disables AI.
	if err := s.Update(func(c *Config) error {
		c.LLM.Enabled = false
		c.LLM.OwnerConfigured = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate restart with the same environment variables still set.
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := reopened.Get().LLM
	if !got.OwnerConfigured || got.UsingBuiltIn() || got.Effective().Enabled {
		t.Fatalf("owner disable did not stick across restart: stored=%+v eff=%+v", got, got.Effective())
	}
}

func TestEnvAIDefaultDoesNotOverrideExistingOwnerConfig(t *testing.T) {
	t.Setenv(AIBaseURLEnv, "")
	t.Setenv(AIAPIKeyEnv, "")
	t.Setenv(AIAPIKeyFileEnv, "")
	t.Setenv(AIModelEnv, "")

	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Pre-existing owner config (e.g. configured OpenAI and later toggled off).
	if err := s.Update(func(c *Config) error {
		c.LLM = LLM{Enabled: false, Provider: "openai", APIKey: "sk-owner", Model: "gpt-4o"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv(AIBaseURLEnv, "http://ai-gateway.internal/v1")
	t.Setenv(AIAPIKeyEnv, "sk-env-secret")
	t.Setenv(AIModelEnv, "default-model")

	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := reopened.Get().LLM
	if got.UsingBuiltIn() || got.Effective().Enabled || got.Provider != "openai" {
		t.Fatalf("env default overwrote existing owner LLM config: %+v", got)
	}
}

func TestOpenAfterRestoreDoesNotReapplyEnvAIDefault(t *testing.T) {
	t.Setenv(AIBaseURLEnv, "http://ai-gateway.internal/v1")
	t.Setenv(AIAPIKeyEnv, "sk-env-secret")
	t.Setenv(AIAPIKeyFileEnv, "")
	t.Setenv(AIModelEnv, "default-model")

	// Restoring an older backup (no ownerConfigured or defaultApplied, AI off)
	// must keep AI off on that start and on subsequent restarts.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"setupComplete":true,"llm":{"enabled":false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenAfterRestore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Get().LLM.UsingBuiltIn() || s.Get().LLM.Effective().Enabled || !s.Get().LLM.OwnerConfigured {
		t.Fatalf("restored older backup re-applied env default: %+v", s.Get().LLM)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Get().LLM.UsingBuiltIn() || reopened.Get().LLM.Effective().Enabled {
		t.Fatalf("subsequent restart after restore re-applied env default: %+v", reopened.Get().LLM)
	}
}

func TestEnvAIDefaultHonorsEnabledLock(t *testing.T) {
	t.Setenv(AIBaseURLEnv, "http://ai-gateway.internal/v1")
	t.Setenv(AIAPIKeyEnv, "sk-env-secret")
	t.Setenv(AIAPIKeyFileEnv, "")
	t.Setenv(AIModelEnv, "default-model")

	open := func(t *testing.T, policy string) *Store {
		t.Helper()
		if policy == "" {
			t.Setenv(operatorpolicy.FileEnv, "")
			os.Unsetenv(operatorpolicy.FileEnv)
		} else {
			path := filepath.Join(t.TempDir(), "policy.json")
			if err := os.WriteFile(path, []byte(policy), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(operatorpolicy.FileEnv, path)
		}
		s, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	t.Run("locked off", func(t *testing.T) {
		s := open(t, `{"lock":{"llm.enabled":false}}`)
		got := s.Get().LLM
		if got.Enabled || got.OwnerConfigured {
			t.Fatalf("stored settings: %+v", got)
		}
		if got.UsingBuiltIn() {
			t.Fatal("built-in reported while AI is locked off")
		}
		if eff := got.Effective(); eff.Enabled || eff.BuiltIn || eff.BaseURL != "" || eff.Model != "" {
			t.Fatalf("effective settings activate the built-in model: %+v", eff)
		}
		if eff := s.Read().LLM.Effective(); eff.Enabled || eff.BuiltIn {
			t.Fatalf("live settings activate the built-in model: %+v", eff)
		}
		var subscribed LLM
		s.Subscribe(func(c Config) { subscribed = c.LLM })
		if err := s.Update(func(c *Config) error {
			c.Server.FriendlyName = "Renamed"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if eff := subscribed.Effective(); eff.Enabled || eff.BuiltIn {
			t.Fatalf("settings sent to subscribers activate the built-in model: %+v", eff)
		}
		raw, err := os.ReadFile(s.Path())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"ownerConfigured"`) {
			t.Fatalf("lock recorded an owner edit: %s", raw)
		}
	})

	t.Run("locked on", func(t *testing.T) {
		got := open(t, `{"lock":{"llm.enabled":true}}`).Get().LLM
		eff := got.Effective()
		if got.UsingBuiltIn() || !eff.Enabled || eff.BuiltIn || eff.BaseURL != "" || eff.Model != "" {
			t.Fatalf("lock on changed: built-in %v, effective %+v", got.UsingBuiltIn(), eff)
		}
	})

	t.Run("unlocked", func(t *testing.T) {
		got := open(t, "").Get().LLM
		eff := got.Effective()
		if !got.UsingBuiltIn() || !eff.Enabled || !eff.BuiltIn || eff.Model != "default-model" {
			t.Fatalf("unlocked default changed: built-in %v, effective %+v", got.UsingBuiltIn(), eff)
		}
	})
}

// The answer limit holds for the built-in model too and does not make the owner
// its chooser.
func TestAnswerTokensFromEnvironment(t *testing.T) {
	t.Setenv(AIBaseURLEnv, "http://ai-gateway.internal/v1")
	t.Setenv(AIModelEnv, "default-model")
	t.Setenv(AIAnswerTokensEnv, "8000")
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Get().LLM; !got.UsingBuiltIn() || got.Effective().AnswerTokens != 8000 {
		t.Errorf("built in %v, limit %d", got.UsingBuiltIn(), got.Effective().AnswerTokens)
	}
	if lock := s.EnvironmentLock("llm.answerTokens"); lock != AIAnswerTokensEnv {
		t.Errorf("locked by %q", lock)
	}
	for _, bad := range []string{"100", "-1", "many"} {
		t.Setenv(AIAnswerTokensEnv, bad)
		if _, err := Open(t.TempDir()); err == nil || !strings.Contains(err.Error(), AIAnswerTokensEnv) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
