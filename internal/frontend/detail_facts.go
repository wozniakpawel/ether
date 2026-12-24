package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// ExternalRating is one provider score a client can name. Score is 0–100.
// Display is the source's own scale ("8.2", "94%"). Votes is zero when the
// provider did not report a count.
type ExternalRating struct {
	Source, Name, Display string
	Score                 float64
	Votes                 int64
}

// DetailFacts is per-viewer detail copy and provider ratings for one title.
// Header is empty when micro-reasons are off or the taste model is too thin
// to state a match. RatingsKnown means the ratings provider is on: Community
// and Critic are nil when that source has no cached value, and callers must
// not substitute the catalogue score. Community is 0–10. Critic is 0–100.
type DetailFacts struct {
	Header       string
	RatingsKnown bool
	Community    *float64
	Critic       *float64
	Sources      []ExternalRating
}

// DetailFactsSource is optional. Experience implementations that do not
// personalize detail copy leave the interface unimplemented.
type DetailFactsSource interface {
	DetailFacts(context.Context, *core.Viewer, core.Title) DetailFacts
	PageRatings(context.Context, *core.Viewer, []core.Title) map[core.RatingKey]DetailFacts
}

// WithReaderLanguage records the language a client asked for, so DetailFacts can write
// its Header in it.
func WithReaderLanguage(ctx context.Context, preference string) context.Context {
	return core.WithReaderLanguage(ctx, preference)
}

// TitleDetail is read-only, title-scoped enrichment supplied by an installed
// plugin. It is requested only while rendering an item detail page; callers
// supply categories and descriptions as structured client data without
// changing the media server's stored metadata.
type TitleDetail struct {
	Key        string                `json:"key"`
	Title      string                `json:"title"`
	Summary    string                `json:"summary,omitempty"`
	Source     string                `json:"source,omitempty"`
	UpdatedAt  string                `json:"updatedAt,omitempty"`
	Categories []TitleDetailCategory `json:"categories,omitempty"`
}

type TitleDetailCategory struct {
	Key      string            `json:"key"`
	Name     string            `json:"name"`
	Severity string            `json:"severity,omitempty"`
	Items    []TitleDetailItem `json:"items,omitempty"`
}

type TitleDetailItem struct {
	Text    string `json:"text"`
	Spoiler bool   `json:"spoiler,omitempty"`
}

// TitleDetailSource is optional and is consulted only for single-title detail
// responses. Implementations must answer immediately from stored cache state
// without waiting on plugin execution. The boolean reports whether any
// eligible provider has yet to settle its first lookup.
type TitleDetailSource interface {
	TitleDetails(context.Context, *core.Viewer, core.Title) ([]TitleDetail, bool)
}
