package livetv

import (
	"encoding/json"
	"strconv"
	"strings"
)

// A guide ID can describe more than one regional feed. Keep provider
// fingerprints separately from the durable channel ID and owner edits.
type playlistIdentity struct {
	Family   string `json:"family"`
	Record   string `json:"record"`
	Endpoint string `json:"endpoint,omitempty"`
	Label    string `json:"label"`
	Variants bool   `json:"variants,omitempty"`
}

func playlistIdentityOf(c Channel) *playlistIdentity {
	var headers map[string]string
	for _, input := range c.StreamSources {
		if c.ID == "" || input.ID == stableID(c.ID, "playlist") {
			c.StreamURL, headers = input.URL, input.Headers
			break
		}
	}
	identity := &playlistIdentity{Family: stableID("guide", c.ProviderGuideID)}
	if c.ProviderGuideID == "" {
		identity.Family = stableID("stream", c.StreamURL)
	}
	if c.StreamURL != "" {
		identity.Endpoint = stableID(identity.Family, c.StreamURL)
	}
	identity.Label = stableID(identity.Family, c.sourceName(), c.TvgName, normGroup(c.Group))
	input, _ := json.Marshal(struct {
		Headers map[string]string
		Archive *ChannelArchive
	}{headers, c.Archive})
	identity.Record = stableID(identity.Family, c.StreamURL, c.sourceName(), c.TvgName, c.Group, c.ProviderNumber, c.Logo, string(input))
	return identity
}

// typedBeforeUpdate reports that the owner typed the stored channel's name under
// a version that kept no ProviderName: the source still sends the row of the last
// import, and yet the names differ.
func typedBeforeUpdate(stored, row Channel) bool {
	return stored.PlaylistIdentity != nil && row.PlaylistIdentity != nil &&
		stored.PlaylistIdentity.Label == row.PlaylistIdentity.Label &&
		strings.TrimSpace(stored.Name) != strings.TrimSpace(row.Name)
}

func (c *Channel) setPlaylistID(id string) {
	c.ID = id
	c.StreamSources[0].ID = stableID(id, "playlist")
}

func markPlaylistVariants(cs []Channel) {
	count := make(map[string]int, len(cs))
	for _, c := range cs {
		count[c.PlaylistIdentity.Family]++
	}
	for _, c := range cs {
		c.PlaylistIdentity.Variants = count[c.PlaylistIdentity.Family] > 1
	}
}

func legacyPlaylistPriority(c Channel) int {
	// Preserve an edited copy when older imports created several channels for
	// the same row. Otherwise keep the original bare ID where possible.
	priority := 0
	if c.Favorite || c.OwnerNumber || c.ProviderNumber != "" && c.Number != c.ProviderNumber {
		priority += 2
	}
	base := c.ProviderGuideID
	if base == "" {
		base = c.StreamURL
	}
	if c.ID == stableID(c.SourceID, base) {
		priority++
	}
	return priority
}

// Retain existing channel IDs without assigning a previous feed's edits to
// another feed that happens to share its guide ID. Each matching pass needs
// an unambiguous key on both sides, even if other variants already matched.
func matchPlaylistChannels(cs []Channel, old map[string]Channel, history map[string]*playlistIdentity) {
	if len(cs) == 0 || cs[0].PlaylistIdentity == nil || !cs[0].playlistFresh {
		return
	}
	previous := make(map[string]*playlistIdentity, len(old)+len(history))
	for id, identity := range history {
		previous[id] = identity
	}
	legacyRecords := make(map[string]string)
	for id, c := range old {
		identity := c.PlaylistIdentity
		if identity == nil {
			identity = playlistIdentityOf(c)
			if prior := legacyRecords[identity.Record]; prior != "" {
				priority, priorPriority := legacyPlaylistPriority(c), legacyPlaylistPriority(old[prior])
				if priority < priorPriority || priority == priorPriority && id > prior {
					continue
				}
				delete(previous, prior)
			}
			legacyRecords[identity.Record] = id
		}
		previous[id] = identity
	}
	type match struct {
		id       string
		repeated bool
	}
	matched := make([]bool, len(cs))
	consumed := make(map[string]bool, len(previous))
	families := make(map[string]int, len(previous))
	for _, p := range previous {
		families[p.Family]++
	}
	// Record includes input settings so identical rows fold while distinct
	// feeds with the same metadata (or even URL) remain selectable.
	keys := []func(*playlistIdentity) string{
		func(p *playlistIdentity) string { return p.Record },
		func(p *playlistIdentity) string { return p.Endpoint },
		func(p *playlistIdentity) string { return p.Label },
		func(p *playlistIdentity) string {
			if !p.Variants && families[p.Family] == 1 {
				return p.Family
			}
			return ""
		},
	}
	for _, key := range keys {
		byKey := make(map[string]match, len(previous))
		for id, p := range previous {
			k := key(p)
			byKey[k] = match{id, byKey[k].id != ""}
		}
		count := make(map[string]int, len(cs))
		for _, c := range cs {
			count[key(c.PlaylistIdentity)]++
		}
		for i := range cs {
			c := &cs[i]
			k := key(c.PlaylistIdentity)
			m := byKey[k]
			if k == "" || count[k] != 1 || m.id == "" || m.repeated || matched[i] || consumed[m.id] {
				continue
			}
			c.setPlaylistID(m.id)
			c.PlaylistIdentity.Variants = c.PlaylistIdentity.Variants || previous[m.id].Variants
			matched[i], consumed[m.id] = true, true
		}
	}
	for i := range cs {
		c := &cs[i]
		if matched[i] {
			continue
		}
		for suffix := 0; previous[c.ID] != nil || consumed[c.ID]; suffix++ {
			c.setPlaylistID(stableID(c.SourceID, "playlist-variant", c.PlaylistIdentity.Record, strconv.Itoa(suffix)))
		}
		consumed[c.ID] = true
	}
}
