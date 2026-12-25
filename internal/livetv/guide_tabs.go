package livetv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

var _ frontend.LiveGuideTabs = liveTVHost{}

func (h liveTVHost) GuideTabLimits(ctx context.Context, u *core.User) (string, bool, error) {
	if u == nil {
		return "", false, core.ErrUnauthorized
	}
	_, pol, err := h.s.withPolicy(ctx, u)
	if err != nil {
		return "", false, err
	}
	limits, err := limitsDigest(u, pol)
	return limits, pol.needsProgramme(u), err
}

// limitsDigest changes with anything that limits what u may watch.
func limitsDigest(u *core.User, pol Policy) (string, error) {
	pol.Favorites = nil
	raw, err := json.Marshal([]any{u.IsOwner, u.PlexRestricted, u.MaxContentRating, u.AllowedLibraries, pol, pol.blockedGenres})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (h liveTVHost) GroupsAmong(ctx context.Context, u *core.User, ids []string) ([]frontend.LiveGroup, error) {
	s := h.s
	out := []frontend.LiveGroup{}
	if u == nil || len(ids) == 0 || !s.Enabled() {
		return out, nil
	}
	ctx, pol, err := s.withPolicy(ctx, u)
	if err != nil || pol.Disabled {
		return out, err
	}
	idx, err := s.cachedOwnerGroupIndex(ctx)
	if err != nil {
		return nil, err
	}
	channels, err := s.Channels(ctx)
	if err != nil {
		return nil, err
	}
	asked := make(map[string]bool, len(ids))
	for _, id := range ids {
		asked[id] = true
	}
	present := map[string]bool{}
	exceeds := pol.ratingLimit(u)
	for _, c := range channels {
		if !s.channelOpen(ctx, u, c, exceeds) {
			continue
		}
		for _, g := range idx.memberships(c.SourceID, c.Group, c.ID) {
			present[g.ID] = true
		}
	}
	groups, err := s.OwnerGroups(ctx)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		if !g.Hidden && asked[g.ID] && present[g.ID] {
			out = append(out, frontend.LiveGroup{ID: g.ID, Name: g.Name})
		}
	}
	return out, nil
}

// adultChannel reports a channel that its provider or its group's name calls
// adult. One whose source can't be read counts as adult.
func (s *Service) adultChannel(ctx context.Context, c Channel) bool {
	if c.ProviderAdult || c.adult || c.Kind == "iptv" && adultGroupName.MatchString(c.Group) {
		return true
	}
	if c.Kind != "iptv" {
		return false
	}
	e, err := s.sourceEntry(ctx, c.SourceID)
	return err != nil || e.adultGroups[normGroup(c.Group)]
}
