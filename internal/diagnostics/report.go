package diagnostics

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

type Finding struct {
	Code      string `json:"code"`
	Text      string `json:"text"`
	Lines     []int  `json:"journalLines"`
	Truncated bool   `json:"truncated,omitempty"`
}
type reportRow struct {
	line      int
	event     exportEvent
	home      bool
	directory string
	hubs      []reportHub
}

type reportHub struct {
	identifier       string
	continueWatching bool
	otherHero        bool
	itemCount        *int
}

func newReportRow(line int, e exportEvent) reportRow {
	row := reportRow{line: line, event: e}
	if e.Kind != KindRequest {
		return row
	}
	switch strings.ToLower(e.Route) {
	case "/hubs", "/hubs/promoted":
		row.home = true
	}
	if e.Response == nil {
		return row
	}
	q, _ := url.ParseQuery(e.Query)
	row.directory = q.Get("contentDirectoryID")
	for _, h := range e.Response.Hubs {
		continueWatching := strings.Contains(strings.ToLower(h.Identifier), "continue")
		fact := reportHub{
			identifier:       h.Identifier,
			continueWatching: continueWatching,
			otherHero:        !continueWatching && strings.EqualFold(h.Style, "hero"),
		}
		if !e.Response.incompleteBody() {
			fact.itemCount = h.ItemCount
		}
		row.hubs = append(row.hubs, fact)
	}
	return row
}

// analyzeJournal consumes the same already-redacted JSONL that is written to
// the ZIP. References therefore point to actual lines, even when a record was
// dropped by the redaction check.
func analyzeJournal(body string) ([]reportRow, []Finding) {
	var rows []reportRow
	for i, line := range strings.Split(strings.TrimSuffix(body, "\n"), "\n") {
		if line == "" {
			continue
		}
		var e exportEvent
		if json.Unmarshal([]byte(line), &e) == nil {
			rows = append(rows, newReportRow(i+1, e))
		}
	}
	var findings []Finding
	type occurrence struct {
		directory string
		line      int
	}
	seen := map[string][]occurrence{}
	var errors, slow, empty, hero, playbackFailures, genericAdmissions, unattributedPlayback []int
	failureLines := map[int]bool{}
	addFailure := func(line int) {
		if !failureLines[line] {
			failureLines[line] = true
			playbackFailures = append(playbackFailures, line)
		}
	}
	for _, row := range rows {
		e := row.event
		if e.Kind == KindRequestStarted && e.Uncorrelated {
			unattributedPlayback = append(unattributedPlayback, row.line)
		}
		if e.Kind == KindClientCapabilities && e.Client != nil && e.Client.Registry == "generic" && !e.Client.ExplicitMaxHeight && e.Client.MaxHeight == e.Client.RegistryMaxHeight {
			genericAdmissions = append(genericAdmissions, row.line)
		}
		httpError := e.Status >= 400 && !(e.Status == 499 && e.Cancelled)
		if e.Kind == KindRequest && httpError && (strings.Contains(strings.ToLower(e.Route), "/decision") || strings.Contains(strings.ToLower(e.Route), "playback")) {
			addFailure(row.line)
		}
		if e.Kind != KindRequest {
			continue
		}
		if httpError {
			errors = append(errors, row.line)
		}
		if e.DurationMS > 2000 || e.DBTimeMS > 500 || e.DBQueries > 300 {
			slow = append(slow, row.line)
		}
		if e.Response == nil {
			continue
		}
		if e.Response.ErrorCode != "" {
			addFailure(row.line)
		}
		for _, h := range row.hubs {
			if h.continueWatching && h.itemCount != nil && *h.itemCount == 0 {
				if len(empty) == 0 || empty[len(empty)-1] != row.line {
					empty = append(empty, row.line)
				}
			}
			if h.otherHero && (len(hero) == 0 || hero[len(hero)-1] != row.line) {
				hero = append(hero, row.line)
			}
			directory := row.directory
			if e.Route == "/hubs/promoted" && directory != "" && directory != "[redacted]" && !strings.Contains(directory, ",") && h.identifier != "" {
				seen[h.identifier] = append(seen[h.identifier], occurrence{directory, row.line})
			}
		}
	}

	add := func(code, text string, lines []int) {
		if len(lines) > 0 {
			findings = append(findings, Finding{Code: code, Text: text, Lines: lines})
		}
	}
	add("empty_continue_watching", "A Continue Watching hub contained no items.", empty)
	add("other_hero", "A hero row other than Continue Watching was returned.", hero)
	add("slow_request", "A request exceeded a wall-time or database budget.", slow)
	add("http_error", "A request returned an HTTP error.", errors)
	add("unattributed_playback", "Ether saw playback requests it could not link to a device.", unattributedPlayback)
	add("generic_client_admission", "Playback admission used the generic client profile resolution ceiling. See the recorded identity and capability stages; this does not prove the device cannot play higher resolutions.", genericAdmissions)
	if len(playbackFailures) >= 2 {
		add("repeated_playback_failures", "Multiple playback decision requests failed.", playbackFailures)
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	const findingLimit = 128
	var duplicates []Finding
	omitted := false
	for _, id := range ids {
		occ := seen[id]
		dirs := map[string]bool{}
		lines := map[int]bool{}
		for _, o := range occ {
			dirs[o.directory] = true
			lines[o.line] = true
		}
		if len(dirs) < 2 {
			continue
		}
		if len(findings)+len(duplicates) == findingLimit {
			omitted = true
			break
		}
		nums := make([]int, 0, len(lines))
		for n := range lines {
			nums = append(nums, n)
		}
		sort.Ints(nums)
		duplicates = append(duplicates, Finding{Code: "duplicate_hub_across_directories", Text: fmt.Sprintf("Hub %q appeared in promoted responses for multiple content directories.", id), Lines: nums})
	}
	findings = append(duplicates, findings...)
	if omitted {
		findings = append(findings, Finding{Code: "findings_truncated", Text: "Additional findings were omitted to keep the report bounded.", Truncated: true})
	}
	for i := range findings {
		if len(findings[i].Lines) > 64 {
			findings[i].Lines = findings[i].Lines[:64]
			findings[i].Truncated = true
		}
	}
	return rows, findings
}

func reportMarkdown(rows []reportRow, findings []Finding, extra []archived) []byte {
	var b bytes.Buffer
	b.WriteString("# Recording report\n\n## What happened\n\n")
	b.WriteString(strings.Join(reportOverview(rows, findings), " "))
	b.WriteString("\n\nRequest numbers refer to lines in events.jsonl. Times are UTC. The server cannot see what the client displayed.\n\n## Findings\n\n")
	if len(findings) == 0 {
		b.WriteString("No automated rule matched the retained requests.\n")
	}
	byLine := make(map[int]exportEvent, len(rows))
	for _, row := range rows {
		byLine[row.line] = row.event
	}
	for _, f := range findings {
		if f.Code == "slow_request" {
			for _, line := range f.Lines {
				if e, ok := byLine[line]; ok {
					fmt.Fprintf(&b, "- Request #%d exceeded a budget: %s.\n", line, reportBudget(e))
				}
			}
			if f.Truncated {
				b.WriteString("- Additional budget references were omitted.\n")
			}
			continue
		}
		fmt.Fprintf(&b, "- %s (%s)", f.Text, reportRefs(f.Lines))
		if f.Truncated {
			b.WriteString(" (additional detail omitted)")
		}
		b.WriteByte('\n')
	}
	writeReleaseSearch(&b, extra)
	b.WriteString("\n## Request timeline\n\n| Time (UTC) | Client | Request | Status | Duration | Response |\n| --- | --- | --- | --- | --- | --- |\n")
	count := 0
	for _, row := range rows {
		e := row.event
		if e.Kind != KindRequest && e.Kind != KindRequestStarted {
			continue
		}
		if count >= 200 || b.Len() > 200<<10 {
			b.WriteString("\nTimeline shortened; see events.jsonl for the remaining requests.\n")
			break
		}
		request := e.Method + " " + e.Route
		if q := reportKeyParams(e.Query); q != "" {
			request += "?" + q
		}
		status, duration, response := strconv.Itoa(e.Status), reportDuration(e.DurationMS), reportResponse(e)
		if e.Kind == KindRequestStarted {
			status, duration, response = "", "", "Request received"
		}
		if e.BeforeRecording {
			response += " (before recording started)"
		}
		fmt.Fprintf(&b, "| #%d %s | %s | %s | %s | %s | %s |\n", row.line, e.At.UTC().Format("15:04:05.000"), reportCell(reportClient(e)), reportCell(request), status, duration, reportCell(response))
		count++
	}
	wroteSignals := false
	for _, row := range rows {
		e := row.event
		if e.Kind != KindServerSignal || !e.BeforeRecording {
			continue
		}
		if !wroteSignals {
			b.WriteString("\n## Server signals before recording started\n\n")
			wroteSignals = true
		}
		fmt.Fprintf(&b, "- %s %s", e.At.UTC().Format("15:04:05.000"), reportCell(e.Signal))
		for _, detail := range []string{e.Phase, e.Outcome} {
			if detail != "" {
				fmt.Fprintf(&b, " · %s", reportCell(detail))
			}
		}
		if e.DurationMS > 0 {
			fmt.Fprintf(&b, " · %s", reportDuration(e.DurationMS))
		}
		b.WriteByte('\n')
	}
	b.WriteString("\n## Playback request receipts and capabilities\n\nStarts are recorded before streaming. A start does not prove response completion. Admission rows show the capabilities actually passed to playback; request rows show declarations only.\n\n| Event | Stage | Attribution | Registry | Registry / owner override / declaration / effective max resolution | Video codecs |\n| --- | --- | --- | --- | --- | --- |\n")
	capCount := 0
	for _, row := range rows {
		e := row.event
		if e.Client == nil || (e.Kind != KindRequestStarted && e.Kind != KindClientCapabilities) {
			continue
		}
		if capCount >= 64 || b.Len() > 240<<10 {
			b.WriteString("\nAdditional capability observations are in events.jsonl.\n")
			break
		}
		c := e.Client
		attribution := e.Device
		if e.Uncorrelated {
			attribution = "selected viewer; device unknown"
		}
		fmt.Fprintf(&b, "| #%d %s | %s | %s | %s | %d / %d / %d / %d | %s |\n", row.line, e.Kind, reportCell(c.Stage), reportCell(attribution), reportCell(c.Registry), c.RegistryMaxHeight, c.OwnerMaxHeight, c.DeclaredMaxHeight, c.MaxHeight, reportCell(strings.Join(c.VideoCodecs, ", ")))
		capCount++
	}
	var viewer *ViewerFacts
	for _, file := range extra {
		if file.name == "viewer.json" {
			var v ViewerFacts
			if json.Unmarshal(file.body, &v) == nil {
				viewer = &v
			}
			break
		}
	}
	b.WriteString("\n## Viewer snapshot\n\n")
	if viewer == nil {
		b.WriteString("No viewer snapshot was available.\n")
	} else {
		v := viewer
		selected := 0
		for _, candidate := range v.Candidates {
			if candidate.Included {
				selected++
			}
		}
		b.WriteString("This snapshot was taken when the archive was built; counts may overlap and may have changed since the requests.\n\n| Measure | Result |\n| --- | --- |\n")
		fmt.Fprintf(&b, "| Watch states sampled | %d%s |\n", v.WatchSample, reportTruncated(v.WatchSampleTruncated))
		fmt.Fprintf(&b, "| In progress / watched in sample | %d / %d |\n", v.InProgress, v.Watched)
		fmt.Fprintf(&b, "| Candidates / selected | %d / %d%s |\n", len(v.Candidates), selected, reportTruncated(v.CandidatesTruncated))
		fmt.Fprintf(&b, "| Visible sections | %d%s |\n", len(v.Sections), reportTruncated(v.SectionsTruncated))
		fmt.Fprintf(&b, "| Home layout policies | %d%s |\n", len(v.Layout), reportTruncated(v.LayoutTruncated))
		for _, note := range v.Notes {
			fmt.Fprintf(&b, "\n%s\n", reportCell(note))
		}
		b.WriteString("\n### Viewer candidates\n\n")
		if len(v.Candidates) == 0 {
			b.WriteString("No candidates were included in this snapshot.\n")
		}
		for _, c := range v.Candidates {
			if b.Len() > 300<<10 {
				b.WriteString("Additional candidates are in viewer.json.\n")
				break
			}
			fmt.Fprintf(&b, "- %s (key %d, offset %s, included: %t)\n", reportCell(c.Reason), c.Key, reportDuration(c.OffsetMS), c.Included)
			if c.Title != "" {
				fmt.Fprintf(&b, "  - item: %s\n", strconv.Quote(c.Title))
			}
		}
	}
	b.WriteString("\n## Response details\n\n")
	for _, row := range rows {
		if b.Len() > 400<<10 {
			b.WriteString("\nReport shortened; see events.jsonl for remaining details.\n")
			break
		}
		e := row.event
		if e.Kind != KindRequest || e.Response == nil {
			continue
		}
		fmt.Fprintf(&b, "- Request #%d: %s %s, HTTP %d, %s, %s; %d database statements in %s.\n", row.line, reportCell(e.Method), reportCell(e.Route), e.Status, reportDuration(e.DurationMS), reportBytes(e.Bytes), e.DBQueries, reportDuration(e.DBTimeMS))
		if e.Response.Decision != "" {
			fmt.Fprintf(&b, "  - Playback decision: %s.\n", strconv.Quote(e.Response.Decision))
		}
		if e.Response.ErrorCode != "" {
			fmt.Fprintf(&b, "  - Error code: %s.\n", strconv.Quote(e.Response.ErrorCode))
		}
		if e.Response.Error != "" {
			fmt.Fprintf(&b, "  - Error: %s.\n", strconv.Quote(e.Response.Error))
		}
		details := append(reportResponseCounts(e.Response), reportSampleLimits(e.Response)...)
		if len(details) > 0 {
			fmt.Fprintf(&b, "  - %s.\n", strings.Join(details, ", "))
		}
		for _, h := range e.Response.Hubs {
			fields := []string{fmt.Sprintf("style %q", h.Style), fmt.Sprintf("type %q", h.Type)}
			fields = appendReportCount(fields, h.Size, "size %d")
			fields = appendReportCount(fields, h.ItemCount, "%d items")
			fields = append(fields, fmt.Sprintf("more %t", h.More))
			if h.TitlesTruncated {
				fields = append(fields, "some item titles were omitted")
			}
			fmt.Fprintf(&b, "  - Hub %q: %s.\n", h.Identifier, strings.Join(fields, ", "))
			for _, title := range h.Items {
				fmt.Fprintf(&b, "  - item: %s\n", strconv.Quote(title))
			}
		}
		for _, title := range e.Response.Items {
			fmt.Fprintf(&b, "  - item: %s\n", strconv.Quote(title))
		}
	}
	for _, file := range extra {
		switch file.name {
		case "server.json":
			var server struct {
				Version     string `json:"version"`
				Commit      string `json:"commit"`
				CommitDate  string `json:"commitDate"`
				Platform    string `json:"platform"`
				Container   string `json:"container"`
				InstallType string `json:"installType"`
				Uptime      int64  `json:"uptimeSeconds"`
			}
			if json.Unmarshal(file.body, &server) == nil {
				fmt.Fprintf(&b, "\n## Server\n\nVersion %s, commit %s, commit date %s, platform %s, install type %s, container %s, uptime %s. Empty values were not available.\n", strconv.Quote(server.Version), strconv.Quote(server.Commit), strconv.Quote(server.CommitDate), strconv.Quote(server.Platform), strconv.Quote(server.InstallType), strconv.Quote(server.Container), reportUptime(server.Uptime))
			}
		case "storage.json":
			var storage StorageFact
			if json.Unmarshal(file.body, &storage) == nil {
				fmt.Fprintf(&b, "\n## Storage\n\nDatabase %s; WAL %s; filesystem %s; free space %s.\nCache filesystem %s; free space %s; configured budget %s.\n", reportOptionalBytes(storage.DatabaseBytes, storage.DatabaseKnown), reportOptionalBytes(storage.WALBytes, storage.WALKnown), strconv.Quote(storage.Filesystem), reportOptionalBytes(storage.DiskFreeBytes, storage.DiskFreeKnown), strconv.Quote(storage.CacheFilesystem), reportOptionalBytes(storage.CacheFreeBytes, storage.CacheFreeKnown), reportBytes(storage.CacheBudgetBytes))
				if storage.DatabaseAllocationStatus == "complete" {
					fmt.Fprintf(&b, "SQLite allocated pages: %s; free pages retained for reuse: %s (%d pages). Free pages exclude unused space inside occupied pages. These figures are a snapshot, not a growth history.\n", reportBytes(storage.DatabasePageCount*storage.DatabasePageSize), reportBytes(storage.DatabaseFreePages*storage.DatabasePageSize), storage.DatabaseFreePages)
				}
				if storage.DatabaseObjectsStatus == "complete" {
					b.WriteString("\nLargest database tables/indexes (up to 20):\n")
					for _, object := range storage.DatabaseObjects {
						fmt.Fprintf(&b, "- %s: %s\n", strconv.Quote(object.Name), reportBytes(object.Bytes))
					}
				} else if storage.DatabaseEngine == "sqlite" {
					b.WriteString("Database object allocation was unavailable within the bounded collection window.\n")
				}
				writeStorageDetail(&b, storage)

			}
		case "logs/capture.log":
			printed := 0
			for i, line := range bytes.Split(file.body, []byte("\n")) {
				var entry exportLog
				if json.Unmarshal(line, &entry) != nil || (!serverLogSignal(entry.Msg) &&
					!strings.EqualFold(entry.Level, "WARN") && !strings.EqualFold(entry.Level, "ERROR")) {
					continue
				}
				if printed == 0 {
					b.WriteString("\n## Server log highlights\n\n")
				}
				if printed == 64 {
					b.WriteString("Additional log records are in logs/capture.log.\n")
					break
				}
				fmt.Fprintf(&b, "- %s: %s", entry.At.UTC().Format("15:04:05.000"), strconv.Quote(entry.Msg))
				if entry.Route != "" {
					fmt.Fprintf(&b, " on %s", strconv.Quote(entry.Route))
				}
				if entry.Phase != "" {
					fmt.Fprintf(&b, " — %s", entry.Phase)
				}
				if entry.Outcome != "" {
					fmt.Fprintf(&b, ": %s", entry.Outcome)
				}
				if entry.Dur != "" {
					fmt.Fprintf(&b, " (%s)", strconv.Quote(entry.Dur))
				}
				if entry.Region != "" {
					fmt.Fprintf(&b, " in region %s", entry.Region)
				}
				if entry.Requests != "" {
					fmt.Fprintf(&b, ", requests in the last minute: %s", entry.Requests)
				}
				fmt.Fprintf(&b, " (logs/capture.log line %d).\n", i+1)
				printed++
			}
		}
	}
	return b.Bytes()
}
