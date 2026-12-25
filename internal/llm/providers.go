package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/egress"
)

// anthropicVersion is the Messages API version header.
const anthropicVersion = "2023-06-01"

// anthropicMaxTokens bounds one reply; the features here ask for short
// JSON lists or a 150-word recap.
const anthropicMaxTokens = 4096

type anthropicMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type anthropicRequest struct {
	Model        string                 `json:"model"`
	MaxTokens    int                    `json:"max_tokens"`
	System       string                 `json:"system,omitempty"`
	Messages     []anthropicMessage     `json:"messages"`
	OutputConfig *anthropicOutputConfig `json:"output_config,omitempty"`
}

type anthropicOutputConfig struct {
	Effort string `json:"effort"`
}

type anthropicResponse struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StopReason string `json:"stop_reason"`
}

func anthropicHeaders(key string) http.Header {
	h := http.Header{}
	h.Set("x-api-key", key)
	h.Set("anthropic-version", anthropicVersion)
	return h
}

// anthropicChat speaks the native Messages API. System messages move to
// the top-level system field. No temperature is sent (current Claude
// models reject it) and no assistant prefill (also rejected), so JSON
// comes from the prompt alone; the parsers are tolerant.
func (c *Client) anthropicChat(ctx context.Context, base string, cfg config.LLM, msgs []Message) (string, error) {
	budget := anthropicMaxTokens
	if b, ok := ctx.Value(chatBudgetKey{}).(int); ok {
		budget = b
	}
	return c.anthropicChatBudget(ctx, base, cfg, msgs, budget)
}

func (c *Client) anthropicChatBudget(ctx context.Context, base string, cfg config.LLM, msgs []Message, budget int) (string, error) {
	return c.anthropicComplete(ctx, base, cfg, msgs, budget, "")
}

func (c *Client) anthropicComplete(ctx context.Context, base string, cfg config.LLM, msgs []Message, budget int, effort string) (string, error) {
	if budget <= 0 {
		budget = anthropicMaxTokens
	}
	req := anthropicRequest{Model: cfg.Model, MaxTokens: ownerLimit(cfg, budget)}
	if effort != "" {
		req.OutputConfig = &anthropicOutputConfig{Effort: effort}
	}
	var system []string
	for _, m := range msgs {
		if m.Role == "system" {
			system = append(system, m.Content)
			continue
		}
		req.Messages = append(req.Messages, anthropicMessage(m))
	}
	req.System = strings.Join(system, "\n\n")
	var retries *int
	if _, bounded := ctx.Value(chatBudgetKey{}).(int); !bounded {
		retries = new(int)
	}
	var out anthropicResponse
	if _, err := c.postJSON(ctx, base+"/messages", anthropicHeaders(cfg.APIKey), req, &out, retries); err != nil {
		return "", fmt.Errorf("llm chat: %w", err)
	}
	if out.StopReason == "refusal" {
		return "", fmt.Errorf("llm chat: the model declined the request")
	}
	var text strings.Builder
	for _, b := range out.Content {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	if out.StopReason == "max_tokens" {
		return text.String(), errTruncated
	}
	if text.Len() == 0 {
		return "", fmt.Errorf("llm chat: empty reply")
	}
	return text.String(), nil
}

// Model is one model a provider offers.
type Model struct {
	ID string `json:"id"`
	// Label is the provider's display name when it differs from the ID.
	Label string `json:"label,omitempty"`
}

// Models lists the chat models the configured provider offers, sorted by
// ID. It works whether or not the LLM is enabled, so the owner can pick a
// model before switching it on. Gemini uses its native generation methods;
// OpenAI-compatible servers use catalog metadata and fall back to model IDs.
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	cfg := c.config()
	if cfg.BuiltIn {
		ctx = egress.WithOperatorCredential(ctx)
	}
	p, base := cfg.Endpoint()
	if base == "" {
		return nil, fmt.Errorf("an endpoint URL is required")
	}
	if p.NeedsKey && cfg.APIKey == "" {
		return nil, fmt.Errorf("%s needs an API key to list models", p.Label)
	}
	var models []Model
	var err error
	switch {
	case p.API == config.LLMAPIAnthropic:
		models, err = c.anthropicModels(ctx, base, cfg.APIKey)
	case p.API == config.LLMAPIGoogle:
		models, err = c.googleModels(ctx, base, cfg.APIKey)
	default:
		models, err = c.openAIModels(ctx, base, cfg.APIKey, p)
	}
	if err != nil {
		return nil, fmt.Errorf("list models: %w", err)
	}
	out := make([]Model, 0, len(models))
	seen := map[string]bool{}
	for _, m := range models {
		if m.ID == "" || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		if m.Label == m.ID {
			m.Label = ""
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (c *Client) getJSON(ctx context.Context, url string, h http.Header, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header = h
	_, _, err = c.do(req, out)
	return err
}

// openAIModels reads GET {base}/models. Hosted services answer {"data":
// [...]}; some local servers answer {"models": [...]} keyed by name.
func (c *Client) openAIModels(ctx context.Context, base, key string, provider config.LLMProvider) ([]Model, error) {
	type entry struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		chatModelMetadata
	}
	var out struct {
		Data   []entry `json:"data"`
		Models []entry `json:"models"`
	}
	if err := c.getJSON(ctx, base+"/models", openAIHeaders(key), &out); err != nil {
		return nil, err
	}
	list := out.Data
	if len(list) == 0 {
		list = out.Models
	}
	models := make([]Model, 0, len(list))
	for _, d := range list {
		id := d.ID
		if id == "" {
			id = d.Name
		}
		if provider.ModelType != "" {
			if d.Type != provider.ModelType {
				continue
			}
		} else if !d.chatModelMetadata.allowsChat(id, provider.ID == "openai") {
			continue
		}
		models = append(models, Model{ID: id, Label: d.Name})
	}
	return models, nil
}

// googleModels reads Gemini's native model list. The key goes in a header,
// not the query string, so it stays out of proxy and access logs.
func (c *Client) googleModels(ctx context.Context, base, key string) ([]Model, error) {
	h := http.Header{}
	h.Set("x-goog-api-key", key)
	var models []Model
	token := ""
	for page := 0; page < 10; page++ {
		q := url.Values{"pageSize": {"1000"}}
		if token != "" {
			q.Set("pageToken", token)
		}
		var out struct {
			Models []struct {
				Name                       string   `json:"name"`
				DisplayName                string   `json:"displayName"`
				SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
			} `json:"models"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := c.getJSON(ctx, base+"/models?"+q.Encode(), h, &out); err != nil {
			return nil, err
		}
		for _, m := range out.Models {
			if slices.Contains(m.SupportedGenerationMethods, "generateContent") {
				models = append(models, Model{ID: strings.TrimPrefix(m.Name, "models/"), Label: m.DisplayName})
			}
		}
		if out.NextPageToken == "" {
			break
		}
		token = out.NextPageToken
	}
	return models, nil
}

// anthropicModels pages through GET /v1/models.
func (c *Client) anthropicModels(ctx context.Context, base, key string) ([]Model, error) {
	var models []Model
	after := ""
	for page := 0; page < 10; page++ {
		q := url.Values{"limit": {"1000"}}
		if after != "" {
			q.Set("after_id", after)
		}
		var out struct {
			Data []struct {
				ID          string `json:"id"`
				DisplayName string `json:"display_name"`
			} `json:"data"`
			HasMore bool   `json:"has_more"`
			LastID  string `json:"last_id"`
		}
		if err := c.getJSON(ctx, base+"/models?"+q.Encode(), anthropicHeaders(key), &out); err != nil {
			return nil, err
		}
		for _, d := range out.Data {
			models = append(models, Model{ID: d.ID, Label: d.DisplayName})
		}
		if !out.HasMore || out.LastID == "" {
			break
		}
		after = out.LastID
	}
	return models, nil
}

type chatModelMetadata struct {
	Type             any `json:"type"`
	Mode             any `json:"mode"`
	Architecture     any `json:"architecture"`
	OutputModalities any `json:"output_modalities"`
}

func (m chatModelMetadata) allowsChat(id string, openAI bool) bool {
	for _, value := range [...]any{m.Type, m.Mode} {
		kind, _ := value.(string)
		kind = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(kind)), "_", "-")
		kind = strings.TrimRight(kind, "/")
		switch {
		case kind == "chat/completions" || strings.HasSuffix(kind, "/chat/completions"):
			return true
		case strings.HasSuffix("/"+kind, "/images/generations"), strings.HasSuffix("/"+kind, "/images/edits"),
			strings.HasSuffix("/"+kind, "/images/variations"), strings.HasSuffix("/"+kind, "/videos/generations"):
			return false
		}
		kind = kind[strings.LastIndexByte(kind, '/')+1:]
		switch kind {
		case "chat", "chat-completion", "chat-completions":
			return true
		case "embed", "embedding", "embeddings", "image", "images", "image-generation", "image-editing",
			"video", "videos", "video-generation", "audio", "audio-generation", "speech", "text-to-speech", "text-to-audio",
			"tts", "stt", "asr", "speech-to-text", "transcription", "transcriptions", "translation", "translations",
			"moderation", "moderations", "rerank", "reranker", "reranking", "completion", "completions",
			"response", "responses", "message", "messages", "realtime", "text-to-image", "image-to-image", "text-to-video", "image-to-video":
			return false
		}
	}
	architecture, _ := m.Architecture.(map[string]any)
	if nonTextOutputs(m.OutputModalities) || nonTextOutputs(architecture["output_modalities"]) {
		return false
	}
	if openAI {
		return openAIChatModel(id)
	}
	return !nonChatCatalogIDRe.MatchString(id)
}

func nonTextOutputs(value any) bool {
	outputs, _ := value.([]any)
	for _, output := range outputs {
		modality, _ := output.(string)
		switch strings.ToLower(strings.TrimSpace(modality)) {
		case "image", "audio", "speech", "video", "embedding", "embeddings":
		default:
			return false
		}
	}
	return len(outputs) > 0
}

var (
	nonChatCatalogIDRe = regexp.MustCompile(`(?i)(^|[/:_. -])(embed(dings?|ders?)?|whisper|tts|stt|dall-e|moderation|transcrib(e|er)|rerank(ers?|ing)?|stable-diffusion|babbage|davinci|(image|audio|video)[-_. ](gen|generation|preview)|gpt-image|text[-_]to[-_](image|audio|video|speech))([/:_. -]|$)`)
	nonChatRe          = regexp.MustCompile(`(?i)embed|whisper|tts|audio|dall-e|image|moderation|realtime|transcribe|rerank|babbage|davinci`)
	openAINonChatRe    = regexp.MustCompile(`(?i)search|similarity|edit`)
	openAIChatRe       = regexp.MustCompile(`(?i)^(gpt-|o1|o3|o4|chatgpt)`)
)

func chatModel(id string) bool { return !nonChatRe.MatchString(id) }

// openAIChatModel keeps OpenAI's GPT and o-series chat models; the list
// also carries embedding, speech, image and legacy completion models.
func openAIChatModel(id string) bool {
	return chatModel(id) && !openAINonChatRe.MatchString(id) && openAIChatRe.MatchString(id)
}
