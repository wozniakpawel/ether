package dvr

import (
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
)

// Reasons a job is skipped without the user asking. Only these are revived
// when the rule matches the airing again; a user's cancel stays.
const (
	ReasonCancelled       = "cancelled"
	ReasonRuleDisabled    = "rule disabled"
	ReasonNotInGuide      = "no longer in the guide"
	ReasonRuleChanged     = "no longer matches the rule"
	ReasonAlreadyRecorded = "already recorded"
)

func revivable(j Job) bool {
	return j.Status == JobSkipped && (j.Reason == ReasonRuleDisabled || j.Reason == ReasonNotInGuide || j.Reason == ReasonRuleChanged || j.Reason == ReasonAlreadyRecorded)
}

// Matches reports whether an airing belongs to the rule. Weekday and time
// slot are read in loc, the server's wall clock.
func (r Rule) Matches(p Programme, loc *time.Location) bool {
	if r.ChannelID != "" && p.ChannelID != r.ChannelID {
		return false
	}
	if loc == nil {
		loc = time.Local
	}
	local := p.Start.In(loc)
	if r.Weekdays != 0 && r.Weekdays&(1<<uint(local.Weekday())) == 0 {
		return false
	}
	if r.SlotMinute >= 0 {
		d := local.Hour()*60 + local.Minute() - r.SlotMinute
		if d < 0 {
			d = -d
		}
		if d > 12*60 {
			d = 24*60 - d
		}
		if d > 30 {
			return false
		}
	}
	switch r.Kind {
	case RuleSeries, "":
		show, hasGUID := p.ShowIdentity()
		if hasGUID {
			if r.ShowGUID != "" {
				return r.ShowGUID == show
			}
			show = NormTitle(p.Show())
		}
		title := NormTitle(r.Title)
		return title != "" && title == show
	case RuleMovie:
		kind := ClassifyProgramme(p.MediaType, p.Episode, p.Genres)
		title := NormTitle(r.Title)
		return title != "" && (kind == ProgrammeMovie || kind == ProgrammeUnknown) && NormTitle(p.Title) == title
	case RuleKeyword:
		kw := NormTitle(r.Keyword)
		hay := NormTitle(p.Title + " " + p.EpisodeTitle + " " + p.Summary)
		return kw != "" && strings.Contains(" "+hay+" ", " "+kw+" ")
	}
	return false
}

// Eligible applies the rule's filters to the facts about an airing.
func (r Rule) Eligible(p Programme, loc *time.Location) bool {
	return r.Matches(p, loc) && (!r.NewOnly || p.Premiere)
}

// Plan is what one expansion changes.
type Plan struct {
	Insert []Job
	Update []Job

	intents *scheduleIntents
}

type scheduleIntents struct {
	insert      []Job
	update      []Job
	sources     []Job // Parallel to update.
	rules       []Rule
	assignments map[int]bool
}

func (p Plan) Empty() bool { return len(p.Insert) == 0 && len(p.Update) == 0 }

// Expand matches rules against one user's guide and returns the jobs to
// create and the jobs to change. jobs are that user's stored jobs (rule
// jobs of any status, recent ones at least; pending one-offs); recorded is
// the set of episode keys the user already has. It is pure so it can be
// tested without a guide or a database.
//
//   - Each episode is scheduled once, at its earliest airing that has not
//     started (or the one in progress when no later airing is known).
//     RecordAgain allows a later airing after the previous job finishes.
//   - A pending job follows its airing when the guide moves it, by episode
//     key, or for poorly described airings by channel, title and time
//     within DriftWindow.
//   - A pending rule job whose airing left a guide that still covers that
//     time is skipped; a guide with no data for the slot changes nothing.
//   - One-offs follow drift but are never skipped by the guide.
func Expand(now time.Time, loc *time.Location, rules []Rule, guide []Programme, jobs []Job, recorded map[string]bool) Plan {
	plan := expand(now, loc, rules, guide, jobs, nil, func(key string) bool { return recorded[key] }, nil)
	plan.Insert, plan.Update = reconcileSchedule(plan.intents, jobs)
	return plan
}

func expand(now time.Time, loc *time.Location, rules []Rule, guide []Programme, jobs []Job, leased map[string]bool, recorded func(string) bool, moves MovedGuide) Plan {
	sources := jobs
	jobs = slices.Clone(jobs)
	rules = slices.Clone(rules)
	sort.SliceStable(rules, func(i, j int) bool {
		a, b := rules[i], rules[j]
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		if a.Created.UnixMilli() != b.Created.UnixMilli() {
			return a.Created.Before(b.Created)
		}
		return a.ID < b.ID
	})
	intents := &scheduleIntents{rules: rules, assignments: make(map[int]bool)}
	horizon := now.Add(Horizon)
	byChannel := map[string][]Programme{}
	for _, p := range guide {
		if !p.End.After(p.Start) {
			continue
		}
		byChannel[p.ChannelID] = append(byChannel[p.ChannelID], p)
	}
	for _, list := range byChannel {
		sort.Slice(list, func(i, j int) bool { return list[i].Start.Before(list[j].Start) })
	}
	index := indexGuide(rules, guide, now, horizon)
	covered := func(channel string, start, end time.Time) bool {
		for _, p := range byChannel[channel] {
			if p.Start.Before(end) && p.End.After(start) {
				return true
			}
		}
		return false
	}
	byRule := map[string][]int{}
	for i, j := range jobs {
		if j.RuleID != "" {
			byRule[j.RuleID] = append(byRule[j.RuleID], i)
		}
	}
	changed := map[int]bool{}
	update := func(i int) { changed[i] = true }

	assignments := map[int]bool{}

	for _, rule := range rules {
		own := byRule[rule.ID]
		if !rule.Enabled {
			for _, i := range own {
				if !leased[jobs[i].ID] && jobs[i].Status.Pending() && jobs[i].Programme.Start.After(now) {
					jobs[i].Status, jobs[i].Reason = JobSkipped, ReasonRuleDisabled
					update(i)
				}
			}
			continue
		}
		chosen := map[string]Programme{}
		var keys []string
		for _, i := range index.candidates(rule) {
			p := guide[i]
			if !rule.Eligible(p, loc) {
				continue
			}
			key := EpisodeKey(p)
			prev, seen := chosen[key]
			switch {
			case !seen:
				keys = append(keys, key)
				chosen[key] = p
			case prev.Start.Before(now) && !p.Start.Before(now):
				// A full later airing beats one already in progress.
				chosen[key] = p
			case p.Start.Before(prev.Start) && (p.Start.Before(now) == prev.Start.Before(now)):
				chosen[key] = p
			}
		}
		sort.Strings(keys)
		alreadyRecorded := func(key string) bool {
			return !rule.RecordAgain && !isAiringKey(key) && recorded(key)
		}
		byKey := map[string][]int{}
		for _, i := range own {
			j := &jobs[i]
			key := EpisodeKey(j.Programme)
			byKey[key] = append(byKey[key], i)
			if leased[j.ID] {
				continue
			}
			if j.Status.Pending() && alreadyRecorded(key) {
				j.Status, j.Reason = JobSkipped, ReasonAlreadyRecorded
				update(i)
				continue
			}
			if j.Status.Pending() && (j.PrePad != rule.PrePad || j.PostPad != rule.PostPad || j.Priority != rule.Priority) {
				j.PrePad, j.PostPad, j.Priority = rule.PrePad, rule.PostPad, rule.Priority
				update(i)
			}
		}
		// Airings that a changed plan put somewhere else. A job that the viewer
		// cancelled goes along, or its programme would be planned again.
		movedTo, taken := map[string]int{}, map[string]bool{}
		for _, i := range own {
			if _, ok := placeOf(byChannel, jobs[i]); ok {
				taken[jobs[i].Programme.ID] = true
			}
		}
		for _, i := range own {
			j := &jobs[i]
			if leased[j.ID] || !j.Status.Pending() && !goesAlong(*j) {
				continue
			}
			p, ok := movedAiring(byChannel, *j, now, moves, taken)
			if !ok {
				continue
			}
			movedTo[p.ID], taken[p.ID] = i, true
			if j.Status.Final() {
				follow(j, retainedJobKey(*j, EpisodeKey(p)), p)
				update(i)
			}
		}
		claimed := map[int]bool{}
		exact := map[string]int{}
		for _, key := range keys {
			if alreadyRecorded(key) {
				continue
			}
			p := chosen[key]
			for _, i := range byKey[key] {
				j := jobs[i]
				if j.Programme.Start.Equal(p.Start) && j.Programme.ChannelID == p.ChannelID {
					exact[key], claimed[i] = i, true
					break
				}
			}
		}
		for _, key := range keys {
			if alreadyRecorded(key) {
				continue
			}
			p := chosen[key]
			at, matched := exact[key]
			if !matched {
				at = -1
				for _, i := range byKey[key] {
					j := jobs[i]
					if claimed[i] {
						continue
					}
					// Earlier failed attempts and expired planner skips do
					// not claim a later repeat.
					if p.Start.After(j.Programme.Start) && (j.Status == JobFailed || j.Status == JobPartial ||
						rule.RecordAgain && j.Status == JobCompleted ||
						revivable(j) && !j.Programme.Start.After(now)) {
						continue
					}
					if p.Start.Equal(j.Programme.Start) {
						at = i // The store's rule/key/start must remain unique.
						break
					}
					if at < 0 || jobs[at].Status.Final() && !j.Status.Final() {
						at = i
					}
				}
				if i, ok := movedTo[p.ID]; at < 0 && ok && !claimed[i] {
					at = i
				}
				if at < 0 && isAiringKey(key) {
					at = driftMatch(jobs, own, claimed, p, now)
				}
			}
			if at >= 0 {
				claimed[at] = true
				j := jobs[at]
				if leased[j.ID] {
					continue
				}
				switch {
				case revivable(j) && j.Programme.Start.After(now):
					j.Status, j.Reason, j.CoveredByJobID = JobScheduled, "", ""
					j.PrePad, j.PostPad, j.Priority = rule.PrePad, rule.PostPad, rule.Priority
				case j.Status.Pending():
				default:
					continue
				}
				follow(&j, retainedJobKey(j, key), p)
				assignments[at] = true
				jobs[at] = j
				update(at)
				continue
			}
			intents.insert = append(intents.insert, Job{UserID: rule.UserID, RuleID: rule.ID, MatchKey: key, Programme: p, PrePad: rule.PrePad, PostPad: rule.PostPad, Priority: rule.Priority, Status: JobScheduled})
		}
		for _, i := range own {
			j := &jobs[i]
			if claimed[i] || leased[j.ID] || !j.Status.Pending() || !j.Programme.Start.After(now) || j.Programme.Start.After(horizon) {
				continue
			}
			airing := j.Programme
			if current, ok := nearbyAiring(byChannel[airing.ChannelID], *j, false); ok {
				airing = current
			}
			switch {
			case !rule.Eligible(airing, loc):
				j.Status, j.Reason = JobSkipped, ReasonRuleChanged
				update(i)
			case covered(j.Programme.ChannelID, j.Programme.Start, j.Programme.End):
				j.Status, j.Reason = JobSkipped, ReasonNotInGuide
				update(i)
			}
		}
	}

	for i := range jobs {
		j := &jobs[i]
		if j.RuleID != "" || leased[j.ID] || !returns(*j) && (!j.Status.Pending() || !j.Programme.Start.After(now)) {
			continue
		}
		p, ok := movedAiring(byChannel, *j, now, moves, nil)
		if own := moves != nil && moves.PlanMoves(j.Programme.ChannelID); own && !ok {
			// Its title isn't on that channel now, as when no copy of it is left. What
			// is there instead isn't recorded.
			if p, ok = placeOf(byChannel, *j); !ok || returns(*j) && !p.Start.After(now) {
				if j.Status.Pending() && covered(j.Programme.ChannelID, j.Programme.Start, j.Programme.End) {
					j.Status, j.Reason = JobSkipped, ReasonNotInGuide
					update(i)
				}
				continue
			}
		}
		if returns(*j) {
			if !ok {
				continue
			}
			j.Status, j.Reason, j.CoveredByJobID = JobScheduled, "", ""
			update(i)
		}
		if !ok {
			p, ok = nearbyAiring(byChannel[j.Programme.ChannelID], *j, true)
		}
		if !ok {
			continue
		}

		key := j.MatchKey
		if isAiringKey(key) {
			key = AiringKey(p)
		}
		if follow(j, key, p) {
			update(i)
		}
	}

	idx := make([]int, 0, len(changed))
	for i := range changed {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		intents.update = append(intents.update, jobs[i])
		intents.sources = append(intents.sources, sources[i])
		if assignments[i] {
			intents.assignments[len(intents.update)-1] = true
		}
	}
	return Plan{Insert: intents.insert, Update: intents.update, intents: intents}
}

// Existing jobs can have a legacy key. Keep it when following the same
// content, since an older job at the destination may already use the new key.
func retainedJobKey(j Job, key string) string {
	if j.MatchKey != "" && EpisodeKey(j.Programme) == key {
		return j.MatchKey
	}
	return key
}

// follow copies the latest guide facts, even when the slot has not moved.
func follow(j *Job, key string, p Programme) bool {
	if j.MatchKey == key && reflect.DeepEqual(normalizedProgramme(j.Programme), normalizedProgramme(p)) {
		return false
	}
	j.MatchKey, j.Programme = key, p
	return true
}

func normalizedProgramme(p Programme) Programme {
	p.Start, p.End = p.Start.UTC(), p.End.UTC()
	if len(p.Genres) == 0 {
		p.Genres = nil
	}
	return p
}

// goesAlong reports a job that isn't recorded and still stands for its airing, of
// which the guide says nothing but the time.
func goesAlong(j Job) bool {
	return j.RuleID != "" && isAiringKey(j.MatchKey) && (j.Status == JobCancelled || j.Status == JobSkipped)
}

// returns reports a one-off that is recorded when its programme is on again.
func returns(j Job) bool {
	return j.RuleID == "" && j.Status == JobSkipped && j.Reason == ReasonNotInGuide
}

// placeOf finds a job's programme where the job has it.
func placeOf(guide map[string][]Programme, j Job) (Programme, bool) {
	for _, p := range guide[j.Programme.ChannelID] {
		if p.ID == j.Programme.ID && sameContent(p, j) {
			return p, true
		}
	}
	return Programme{}, false
}

func sameContent(p Programme, j Job) bool {
	if key := EpisodeKey(p); !isAiringKey(key) {
		return key == EpisodeKey(j.Programme)
	}
	return NormTitle(p.Show()) == NormTitle(j.Programme.Show())
}

// movedAiring finds a job's programme after a channel's plan has changed: where the
// guide says it went, or else its nearest airing to come.
func movedAiring(guide map[string][]Programme, j Job, now time.Time, moves MovedGuide, taken map[string]bool) (Programme, bool) {
	list := guide[j.Programme.ChannelID]
	if moves == nil || len(list) == 0 || !moves.PlanMoves(j.Programme.ChannelID) {
		return Programme{}, false
	}
	if _, ok := placeOf(guide, j); ok {
		return Programme{}, false
	}
	if id := moves.MovedProgrammeID(j.Programme.ID); id != j.Programme.ID {
		if at := slices.IndexFunc(list, func(p Programme) bool { return p.ID == id }); at >= 0 && !taken[id] && sameContent(list[at], j) {
			return list[at], true
		}
	}
	var found Programme
	if start := j.Programme.Start; (start.After(now) || returns(j)) && start.Before(list[len(list)-1].End) {
		for _, p := range list {
			if p.Start.After(now) && !taken[p.ID] && sameContent(p, j) && (found.ID == "" || absDuration(p.Start.Sub(start)) < absDuration(found.Start.Sub(start))) {
				found = p
			}
		}
	}
	return found, found.ID != ""
}

// driftMatch finds a pending job for a poorly described airing that the
// guide moved: same channel and title, start within DriftWindow.
func driftMatch(jobs []Job, own []int, claimed map[int]bool, p Programme, now time.Time) int {
	at, best := -1, DriftWindow+1
	for _, i := range own {
		j := jobs[i]
		if claimed[i] || !isAiringKey(j.MatchKey) || j.Programme.ChannelID != p.ChannelID || NormTitle(j.Programme.Show()) != NormTitle(p.Show()) {
			continue
		}
		if !j.Status.Pending() && !(revivable(j) && j.Programme.Start.After(now)) {
			continue
		}
		if d := absDuration(j.Programme.Start.Sub(p.Start)); d <= DriftWindow && d < best {
			at, best = i, d
		}
	}
	return at
}

// nearbyAiring finds the current facts for an airing on the same channel.
// Exact episode matches beat title drift even at a greater distance.
func nearbyAiring(list []Programme, j Job, allowTitleDrift bool) (Programme, bool) {
	var out Programme
	best := DriftWindow + 1
	exact := false
	start := j.Programme.Start.Add(-DriftWindow)
	first := sort.Search(len(list), func(i int) bool { return !list[i].Start.Before(start) })
	title := NormTitle(j.Programme.Show())
	jobKey := EpisodeKey(j.Programme)
	airingKey := isAiringKey(jobKey)
	for _, p := range list[first:] {
		d := absDuration(p.Start.Sub(j.Programme.Start))
		if d > DriftWindow {
			break
		}
		key := EpisodeKey(p)
		sameEpisode := !isAiringKey(key) && (key == j.MatchKey || key == EpisodeKey(j.Programme))
		sameTitle := (d == 0 || airingKey || allowTitleDrift) && NormTitle(p.Show()) == title
		if sameEpisode && (!exact || d < best) {
			out, best, exact = p, d, true
		} else if !exact && sameTitle && d < best && (airingKey || isAiringKey(key)) {
			out, best = p, d
		}
	}
	return out, best <= DriftWindow
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// Unrestricted rules share one index of the bounded guide window. Keywords
// index their first word and still verify the full phrase in Matches.
type guideIndex struct {
	channels, series, titles, guids, keywords map[string][]int
}

func indexGuide(rules []Rule, guide []Programme, now, horizon time.Time) guideIndex {
	index := guideIndex{map[string][]int{}, map[string][]int{}, map[string][]int{}, map[string][]int{}, map[string][]int{}}
	words := map[string]bool{}
	for _, rule := range rules {
		if rule.Enabled && rule.ChannelID == "" && rule.Kind == RuleKeyword {
			word, _, _ := strings.Cut(NormTitle(rule.Keyword), " ")
			words[word] = true
		}
	}
	for i, p := range guide {
		if !p.End.After(p.Start) || !p.End.After(now) || !p.Start.Before(horizon) {
			continue
		}
		index.channels[p.ChannelID] = append(index.channels[p.ChannelID], i)
		title, show := NormTitle(p.Title), NormTitle(p.Show())
		index.titles[title] = append(index.titles[title], i)
		index.series[show] = append(index.series[show], i)
		if p.ShowGUID != "" {
			index.guids[p.ShowGUID] = append(index.guids[p.ShowGUID], i)
		}
		if len(words) != 0 {
			for word := range strings.FieldsSeq(NormTitle(p.Title + " " + p.EpisodeTitle + " " + p.Summary)) {
				matches := index.keywords[word]
				if words[word] && (len(matches) == 0 || matches[len(matches)-1] != i) {
					index.keywords[word] = append(matches, i)
				}
			}
		}
	}
	return index
}

func (i guideIndex) candidates(rule Rule) []int {
	if rule.ChannelID != "" {
		return i.channels[rule.ChannelID]
	}
	switch rule.Kind {
	case RuleKeyword:
		word, _, _ := strings.Cut(NormTitle(rule.Keyword), " ")
		return i.keywords[word]
	case RuleMovie:
		return i.titles[NormTitle(rule.Title)]
	default:
		title := i.series[NormTitle(rule.Title)]
		if rule.ShowGUID == "" {
			return title
		}
		out := append([]int(nil), title...)
		return append(out, i.guids[rule.ShowGUID]...)
	}
}
