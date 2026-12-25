package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

type TitleNameRank = core.TitleNameRank

const UnmatchedTitleName = core.UnmatchedTitleName

// TitleNameSearch applies the host's whole-title matching rules to candidates
// that an adapter combines from several search sources.
type TitleNameSearch struct {
	Matcher func(string) func(Title) TitleNameRank
	Ranker  func(string, []Title) TitleNameRank
	Leader  func(string) func(Title) bool
}

func (s *TitleNameSearch) Match(query string) func(Title) TitleNameRank {
	if s == nil || s.Matcher == nil {
		return func(Title) TitleNameRank { return UnmatchedTitleName }
	}
	return s.Matcher(query)
}

// Leads reports whether a title goes before those whose name does not answer the
// query. Within both groups the score decides.
func (s *TitleNameSearch) Leads(query string) func(Title) bool {
	if s == nil || s.Leader == nil {
		return func(Title) bool { return false }
	}
	return s.Leader(query)
}

func (s *TitleNameSearch) Rank(query string, items []Title) {
	if s != nil && s.Ranker != nil {
		s.Ranker(query, items)
	}
}

// SearchRequest keeps the term separate from browse predicates. Options.SearchView
// can name an authorized library, while the other options apply independently.
type SearchRequest struct {
	Term    string
	Options ItemQuery
}

func (r SearchRequest) Read(ctx context.Context, source Experience, viewer *Viewer, device Device) (SearchPage, error) {
	return source.Search(ctx, viewer, device, r.Term, r.Options)
}

func (r SearchRequest) ReadUnified(ctx context.Context, source UnifiedSearcher, viewer *Viewer, device Device) (UnifiedSearchPage, error) {
	return source.UnifiedSearch(ctx, viewer, device, r.Term, r.Options)
}

func (r SearchRequest) ReadTypeAhead(ctx context.Context, source TypeAheadSearcher, viewer *Viewer, device Device) (TypeAheadPage, error) {
	return source.SearchTypeAhead(ctx, viewer, device, r.Term, r.Options)
}
