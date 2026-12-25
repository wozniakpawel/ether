package auth

import (
	"context"
	"slices"
)

// RefreshViewers reloads viewer state after an identity service has made an
// atomic membership change. Cluster peers receive the same invalidation.
func (s *Service) RefreshViewers(ctx context.Context) error {
	if err := s.reload(ctx); err != nil {
		return err
	}
	s.notify("caches")
	return nil
}

// RefreshViewer publishes one committed viewer change. It leaves the shared
// Plex epoch to the full reload so a concurrent peer's change is still seen.
func (s *Service) RefreshViewer(ctx context.Context, id int64) error {
	if err := s.refreshViewer(ctx, id); err != nil {
		return err
	}
	s.notify("caches")
	return nil
}

func (s *Service) refreshViewer(ctx context.Context, id int64) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	current, err := loadRow(ctx, s.db, id)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.users[id]
	if previous == nil || previous.Active != current.Active || previous.Thumb != current.Thumb ||
		previous.inheritsLanguages != current.inheritsLanguages ||
		!slices.Equal(previous.AudioLanguages, current.AudioLanguages) ||
		!slices.Equal(previous.SubtitleLanguages, current.SubtitleLanguages) {
		s.gen.Add(1)
	}
	if previous == nil || userAccessChanged(map[int64]*row{id: previous}, map[int64]*row{id: current}) {
		s.access.Add(1)
	}
	if previous != nil {
		if previous.LastSeen.After(current.LastSeen) {
			current.LastSeen = previous.LastSeen
		}
		if previous.PlexID != 0 && previous.PlexID != current.PlexID && s.byPlex[previous.PlexID] == id {
			delete(s.byPlex, previous.PlexID)
		}
	}
	if current.PlexID != 0 {
		s.byPlex[current.PlexID] = id
	}
	s.users[id] = current

	// The aggregate Plex Home flags are derived from the in-memory rows.
	s.activeHomeProfiles, s.hasCachedHome, s.ownerPlexID = 0, false, 0
	for _, u := range s.users {
		if u.IsOwner {
			s.ownerPlexID = u.PlexID
		}
		if u.isActivePlexHomeProfile() {
			s.activeHomeProfiles++
		}
		s.hasCachedHome = s.hasCachedHome || (!u.IsOwner && u.Home && u.PlexShared && u.PlexID > 0 && u.Origin != "dlna_guest")
	}
	if !current.Active {
		for hash, userID := range s.tokens {
			if userID == id && previous != nil && previous.Active {
				s.retireHashLocked(hash)
				s.tokenGen[hash]++
			}
		}
		for hash, entry := range s.pos {
			if entry.userID == id {
				delete(s.pos, hash)
				s.retireCacheLocked(hash)
			}
		}
	} else if current.PlexID != 0 {
		for hash, entry := range s.neg {
			if entry.plexID == current.PlexID {
				delete(s.neg, hash)
			}
		}
	}
	return nil
}
