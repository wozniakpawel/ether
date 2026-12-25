package livetv

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// OfferStore keeps, for each app, the last answer to whether a viewer is
// offered Live TV, so that the first answer after a start is right.
type OfferStore interface {
	LoadLiveOffers(ctx context.Context, app string, viewers []int64) (map[int64][]byte, error)
	SaveLiveOffer(ctx context.Context, app string, viewer int64, body []byte) error
}

// offerDays is how long an allowed programme keeps Live TV offered: about as
// far as a guide reaches. What airs changes by the hour, and Live TV must not
// come and go with it.
const offerDays = 7

// liveOffer is the last answer for a viewer.
type liveOffer struct {
	Rating  string `json:"rating"` // the account's age limit it was worked out for
	Limits  string `json:"limits"` // digest of all limits
	Offered bool   `json:"offered"`
	Allowed int64  `json:"allowed"` // the last day (Unix) with something allowed
}

func (s *Service) loadOffers(ctx context.Context, app string, viewers []int64) (map[int64]*liveOffer, error) {
	if s.o.Offers == nil || len(viewers) == 0 {
		return nil, nil
	}
	saved, err := s.o.Offers.LoadLiveOffers(ctx, app, viewers)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]*liveOffer, len(saved))
	for id, body := range saved {
		var offer liveOffer
		if json.Unmarshal(body, &offer) == nil {
			out[id] = &offer
		}
	}
	return out, nil
}

// pendingAvailability is what a viewer gets until the check answers: the last
// answer, or without one Live TV only for an account without an age limit.
func pendingAvailability(u *core.User, last *liveOffer) appAvailability {
	visible := strings.TrimSpace(u.MaxContentRating) == ""
	if last != nil && last.Rating == u.MaxContentRating {
		visible = last.Offered
	}
	return appAvailability{visible: visible, pending: true}
}

// nextOffer works out whether u is offered Live TV. shown is the present
// answer, allowedNow whether something u may watch is on now, and waiting
// whether a channel was left out only because its schedule isn't ready yet:
// then nothing is worked out and the present answer stays. The offer is nil
// for an owner without limits.
func (s *Service) nextOffer(ctx context.Context, app string, u *core.User, pol Policy, last *liveOffer, shown, allowedNow, waiting bool) (bool, *liveOffer, error) {
	if u.IsOwner && last == nil && !pol.needsProgramme(u) {
		return allowedNow, nil, nil
	}
	if !allowedNow && waiting {
		if !shown {
			return false, last, nil
		}
		open, err := s.anyChannelOpen(ctx, u, pol)
		return open, last, err
	}
	// Another node, or this one before a restart, may know a later day.
	saved, err := s.loadOffers(ctx, app, []int64{u.ID})
	if err != nil {
		return false, nil, err
	}
	if known := saved[u.ID]; known != nil {
		last = known
	}
	limits, err := limitsDigest(u, pol)
	if err != nil {
		return false, nil, err
	}
	next := liveOffer{Rating: u.MaxContentRating, Limits: limits, Offered: allowedNow}
	today := s.o.Now().Unix() / int64((24 * time.Hour).Seconds())
	switch {
	case allowedNow:
		next.Allowed = today
	case last != nil && last.Limits == limits && last.Allowed > 0:
		next.Allowed = last.Allowed
		if today-last.Allowed < offerDays && !pol.Disabled {
			next.Offered, err = s.anyChannelOpen(ctx, u, pol)
			if err != nil {
				return false, nil, err
			}
		}
	}
	if saved[u.ID] == nil || *saved[u.ID] != next {
		if body, err := json.Marshal(next); err == nil && s.o.Offers != nil {
			if err := s.o.Offers.SaveLiveOffer(ctx, app, u.ID, body); err != nil {
				s.o.Logger.Debug("keep the Live TV offer", "err", err)
			}
		}
	}
	return next.Offered, &next, nil
}

// anyChannelOpen reports whether u's rights leave a channel, whatever is on.
func (s *Service) anyChannelOpen(ctx context.Context, u *core.User, pol Policy) (bool, error) {
	channels, err := s.Channels(ctx)
	if err != nil {
		return false, err
	}
	exceeds := pol.ratingLimit(u)
	for _, c := range channels {
		if s.channelOpen(ctx, u, c, exceeds) {
			return true, nil
		}
	}
	return false, nil
}

// channelOpen reports whether u may see channel c, without asking what is on.
// exceeds is u's age limit, nil without one: it leaves out an adult channel, and
// one that the owner rated above it, by itself, its group or its source.
func (s *Service) channelOpen(ctx context.Context, u *core.User, c Channel, exceeds func(string) bool) bool {
	if !s.audienceAllowed(ctx, u, c) {
		return false
	}
	if exceeds == nil {
		return true
	}
	if s.adultChannel(ctx, c) {
		return false
	}
	rating := s.channelContentRating(ctx, c, nil)
	return rating == "" || !exceeds(rating)
}
