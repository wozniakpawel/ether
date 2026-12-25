package livetv

import (
	"encoding/json"
	"errors"
	"net/http"
)

const channelUnavailable = "unavailable"

// inputsSignature changes when a channel's streams do.
func inputsSignature(c Channel) string {
	if c.inputsKey != "" {
		return c.inputsKey
	}
	b, _ := json.Marshal(c.StreamSources)
	return stableID(c.StreamURL, string(b))
}

// channelHealth is channelUnavailable while every stream of the channel is gone
// for good, by what the provider last answered somebody who watched, else "".
func (s *Service) channelHealth(c Channel) string {
	s.healthMu.RLock()
	signature, gone := s.goneChannels[c.ID]
	s.healthMu.RUnlock()
	if gone && signature == inputsSignature(c) {
		return channelUnavailable
	}
	return ""
}

// streamGone reports that the provider says the stream itself is removed. Any
// other answer can come from a provider that is only busy.
func streamGone(err error) bool {
	var te *TuneError
	return errors.As(err, &te) && te.UpstreamStatus == http.StatusGone
}

// noteChannelHealth follows an open of one of the channel's streams.
func (s *Service) noteChannelHealth(channelID string, err error) {
	s.healthMu.RLock()
	_, was := s.goneChannels[channelID]
	s.healthMu.RUnlock()
	if !was && !streamGone(err) {
		return
	}
	signature, gone := "", false
	if c, ok := s.cachedChannelByID(channelID); ok {
		signature = inputsSignature(c)
		if normalizeStreamSources(&c) != nil {
			return
		}
		for _, src := range c.StreamSources {
			if !src.Enabled || !s.autoDonorActive(src.AutoFrom) {
				continue
			}
			s.sourceMu.Lock()
			gone = s.sourceHealth[sourceHealthKey(channelID, src)].gone
			s.sourceMu.Unlock()
			if !gone {
				break
			}
		}
	}
	s.healthMu.Lock()
	if gone {
		if s.goneChannels == nil {
			s.goneChannels = map[string]string{}
		}
		s.goneChannels[channelID] = signature
	} else {
		delete(s.goneChannels, channelID)
	}
	s.healthMu.Unlock()
	if was != gone {
		s.bumpHealthRevision()
		s.bumpLineup()
	}
}

// forgetGoneChannels gives every channel another chance when a provider's list
// was read again.
func (s *Service) forgetGoneChannels() {
	s.healthMu.Lock()
	clear(s.goneChannels)
	s.healthMu.Unlock()
}
