package core

import "context"

type browseScopeKey struct{}

// WithBrowseScope identifies a tokenless client's section/sort/filter sequence.
// Protocol adapters omit offsets and page sizes, and never include credentials.
func WithBrowseScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, browseScopeKey{}, scope)
}

func BrowseScope(ctx context.Context) string {
	scope, _ := ctx.Value(browseScopeKey{}).(string)
	return scope
}

type libraryVisibilityScopeKey struct{}

// WithLibraryVisibilityScope carries the section's filter through visibility checks.
func WithLibraryVisibilityScope(ctx context.Context, f Filter) context.Context {
	return context.WithValue(ctx, libraryVisibilityScopeKey{}, f)
}

// WithoutLibraryVisibilityScope reads for every library of a page at once.
func WithoutLibraryVisibilityScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, libraryVisibilityScopeKey{}, nil)
}

func LibraryVisibilityScope(ctx context.Context) (Filter, bool) {
	f, ok := ctx.Value(libraryVisibilityScopeKey{}).(Filter)
	return f, ok
}

type homeOwnedEpisodeSourcesKey struct{}

// WithHomeOwnedEpisodeSources records the admitted sources for shows that
// the viewer can reach only through owned libraries.
func WithHomeOwnedEpisodeSources(ctx context.Context, bySource map[string][]RatingKey) context.Context {
	if len(bySource) == 0 {
		return ctx
	}
	byShow := make(map[RatingKey][]string)
	for source, shows := range bySource {
		for _, show := range shows {
			byShow[show] = append(byShow[show], source)
		}
	}
	return context.WithValue(ctx, homeOwnedEpisodeSourcesKey{}, byShow)
}

func HomeOwnedEpisodeSources(ctx context.Context) map[RatingKey][]string {
	byShow, _ := ctx.Value(homeOwnedEpisodeSourcesKey{}).(map[RatingKey][]string)
	return byShow
}
