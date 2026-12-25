package config

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
)

// Environment variables supplying a default OpenAI-compatible language model
// for an instance whose AI settings have never been changed by the owner.
// Values stay out of config.json; once the owner disables, changes or clears
// AI settings (LLM.OwnerConfigured), the environment default is no longer used.
const (
	AIBaseURLEnv    = "ETHER_AI_BASE_URL"
	AIAPIKeyEnv     = "ETHER_AI_API_KEY"
	AIAPIKeyFileEnv = "ETHER_AI_API_KEY_FILE"
	AIModelEnv      = "ETHER_AI_MODEL"
)

// AIAnswerTokensEnv sets and locks llm.answerTokens, whoever chose the model.
const AIAnswerTokensEnv = "ETHER_AI_ANSWER_TOKENS"

// MinAnswerTokens is the smallest limit an answer still fits in.
const MinAnswerTokens = 256

const maxEnvSecretFileBytes = 64 << 10

// EnvAIDefaultSpec holds the default language-model settings from the process
// environment.
type EnvAIDefaultSpec struct {
	BaseURL string
	APIKey  string
	Model   string
}

// Valid reports whether the environment specifies a usable default AI provider.
func (e EnvAIDefaultSpec) Valid() bool {
	return e.BaseURL != "" && e.Model != ""
}

// EnvAIAPIKey returns the default AI API key from ETHER_AI_API_KEY or, when
// unset, the trimmed contents of the file named by ETHER_AI_API_KEY_FILE.
func EnvAIAPIKey() (string, error) {
	return readEnvSecret(AIAPIKeyEnv, AIAPIKeyFileEnv)
}

// EnvMetadataDefaultKey reads a metadata default, using the corresponding
// _FILE variable when no direct value is set.
func EnvMetadataDefaultKey(name string) string {
	key, _ := readEnvSecret(name, name+"_FILE")
	return key
}

func readEnvSecret(name, fileName string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v, nil
	}
	path := strings.TrimSpace(os.Getenv(fileName))
	if path == "" {
		return "", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", fileName, err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxEnvSecretFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", fileName, err)
	}
	if len(b) > maxEnvSecretFileBytes {
		return "", fmt.Errorf("%s exceeds %d bytes", fileName, maxEnvSecretFileBytes)
	}
	return strings.TrimSpace(string(b)), nil
}

// EnvAIDefault parses the environment's default AI provider variables. When
// none are set, it returns a zero spec and a nil error. When partially set or
// invalid (for example missing model, non-HTTP URL, or unreadable key file), it
// returns a zero spec and a descriptive error.
func EnvAIDefault() (EnvAIDefaultSpec, error) {
	base := strings.TrimSpace(os.Getenv(AIBaseURLEnv))
	model := strings.TrimSpace(os.Getenv(AIModelEnv))
	rawKey := strings.TrimSpace(os.Getenv(AIAPIKeyEnv))
	keyFile := strings.TrimSpace(os.Getenv(AIAPIKeyFileEnv))
	if base == "" && model == "" && rawKey == "" && keyFile == "" {
		return EnvAIDefaultSpec{}, nil
	}
	key, err := EnvAIAPIKey()
	if err != nil {
		return EnvAIDefaultSpec{}, err
	}
	if base == "" || model == "" {
		return EnvAIDefaultSpec{}, errors.New("both " + AIBaseURLEnv + " and " + AIModelEnv + " must be set")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return EnvAIDefaultSpec{}, errors.New(AIBaseURLEnv + " must be an http or https URL")
	}
	return EnvAIDefaultSpec{
		BaseURL: strings.TrimRight(base, "/"),
		APIKey:  key,
		Model:   model,
	}, nil
}

// HasOwnerChatSettings reports whether any stored chat-model field is set.
// Speech-to-text settings are independent and do not count as chat-model edits.
func (l LLM) HasOwnerChatSettings() bool {
	return l.Enabled ||
		strings.TrimSpace(l.Provider) != "" ||
		strings.TrimSpace(l.BaseURL) != "" ||
		strings.TrimSpace(l.APIKey) != "" ||
		strings.TrimSpace(l.Model) != ""
}

// LockedOff reports whether operator policy fixes llm.enabled to false in
// these live settings.
func (l LLM) LockedOff() bool { return l.lockedOff }

// UsingBuiltIn reports whether these settings are untouched by the owner and a
// valid environment default AI provider is active.
func (l LLM) UsingBuiltIn() bool {
	if l.lockedOff || l.OwnerConfigured || l.HasOwnerChatSettings() {
		return false
	}
	env, err := EnvAIDefault()
	return err == nil && env.Valid()
}

// Effective returns the live language-model settings: the environment default
// when the owner has never changed AI settings and valid ETHER_AI_* variables
// are present and operator policy does not lock AI off, otherwise the stored
// settings.
func (l LLM) Effective() LLM {
	if !l.lockedOff && !l.OwnerConfigured && !l.HasOwnerChatSettings() {
		if env, err := EnvAIDefault(); err == nil && env.Valid() {
			return LLM{
				Enabled:       true,
				Provider:      LLMProviderCustom,
				BaseURL:       env.BaseURL,
				APIKey:        env.APIKey,
				Model:         env.Model,
				AnswerTokens:  l.AnswerTokens,
				BuiltIn:       true,
				SpeechBaseURL: l.SpeechBaseURL,
				SpeechAPIKey:  l.SpeechAPIKey,
				SpeechModel:   l.SpeechModel,
			}
		}
	}
	l.BuiltIn = false
	return l
}

// applyEnvDefaultOnce records DefaultApplied the first time an untouched
// instance opens with a valid environment default AI provider. No environment
// URLs or keys are written to config.json.
func (l *LLM) applyEnvDefaultOnce() bool {
	if l.OwnerConfigured || l.DefaultApplied || l.HasOwnerChatSettings() {
		return false
	}
	env, err := EnvAIDefault()
	if err != nil || !env.Valid() {
		return false
	}
	l.DefaultApplied = true
	return true
}
