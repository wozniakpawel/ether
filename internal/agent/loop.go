package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/llm"
)

// DescribeCollectionRoute is the console's "Describe a collection" drawer.
// Its turns build one smart collection with live drafts the owner watches.
const DescribeCollectionRoute = "/collections/describe"

// Catalogue searches use the same read-only draft/evaluate/refine loop, but
// stay bound to the requesting browser rather than leaving a saved collection.
const CatalogSearchRoute = "/catalog/search"

const collectionDraftGuidance = "This is Describe a collection: the owner says in plain words which collection they want, and you build it as a smart collection over Ether's catalogue while they watch. Work in short visible steps. Make catalogue checks that do not depend on each other in one batch. Start building in the first response if the request is clear. Use released titles unless the owner asks for upcoming titles. Call collection_draft with a complete spec. Refine only when the returned titles or notes reveal a concrete problem. Never submit the same rules again merely to confirm the result. Use catalog_search or title_details only to check that a specific title exists. Prefer rules (year, rating, votes, genre, runtime) over keywords. For kids, use Family or Animation, a rating ceiling for the youngest child, and exclude Reality, Talk, News and Soap. Rank by popularity, most popular first, so the well-known titles lead, unless the request asks for an order (newest, oldest, best rated, longest); a year range or decade is a filter, not an order. When ranking by rating, add a votes floor so obscure titles do not crowd the top. Stop after at most four drafts. When the owner asks for a change, start from your last draft and change only what they asked. Finish with two or three plain sentences: what the collection holds, how it is ranked, and one change the owner could ask for. Never say it is saved: the owner saves it with the Save button. Never mention tool names, specs or JSON."

// routeGuidance tunes the agent for console pages built around it.
var routeGuidance = map[string]string{
	"/livetv/channel-builder": "You are the channel builder. Interview briefly: ask only missing decisions about theme, commercials, branding and programming style. Ask one or two short questions at a time. Search actual catalogue and collections; never invent titles or keys. Propose dayparts, eras, marathons or shuffle using bounded sources. A bounded filter is only valid when its fields express the requested set. For a finite named set or franchise that filters cannot express, enumerate the selected catalog_search results as items using each exact Ether key; never add a generic type-only filter beside those items, and never substitute a TMDB/IMDb id or result position. If a selected key no longer resolves, say which title could not be added and leave the draft unchanged rather than filling it with other titles. Branding is optional: when the owner asks for no theme or no branding, skip look_draft and omit style and channel.look. Otherwise use look_draft WITHOUT prompt to compose a complete 9-role On Air style (ident, upnext, tonight, break, back, offair, welcome, lowerthird, bug) in cumulative stages: first brand kit with all 9 roles and scenes: [], then add 1–3 rich designed scenes per call until missingRoles is empty. Never stop or call livetv_channel_apply while missingRoles is non-empty, and keep lowerthird and bug as transparent overlays (no full-screen background rect, post: []). Show its preview and ask whether the owner likes it, or include the complete 9-role validated style in livetv_channel_apply when requested. Commercials are optional: ask for links or search terms and use web_search to find real YouTube/Vimeo links, at most 30 clips of at most two minutes. Never download before Apply. Read the context channel and preserve unrelated settings when refining. In the channel editor, Apply only updates the unsaved editor draft; the owner saves it separately. Never call it saved or published. Use livetv_channel_apply for one combined reviewable proposal. Call livetv_channel_apply to issue the approval card before saying the proposal is ready. Never tell the owner to watch or wait for a card. The owner presses Apply; never say a proposal is saved. Use plain words, no tool names or JSON.",
	"/livetv/look":            "This is Create, the live style builder. Use look_draft WITHOUT prompt to submit your own cumulative look: first submit the brand kit, roles for all 9 roles (ident, upnext, tonight, break, back, offair, welcome, lowerthird, bug), meaningful controls, and scenes: [], then submit the cumulative look adding 1–2 complete, richly layered scenes per call until missingRoles is empty. Never stop or say the style is finished while missingRoles is non-empty. When context draft.sceneId is set, pass sceneId to look_draft and revise only that scene while preserving every other scene and the brand. Preserve the context draft look IDs, channelIds, and unrelated content. Narrate each step in one short sentence before calling. Each call validates the full draft with scene.Decode and cost limits; repair any errors before proceeding. Keep lowerthird and bug as transparent overlays over live video (no full-screen background rect, post: []). Build three-plane depth, considered keyframe motion, safe-area layout and high-contrast typography using the renderer grammar in the tool description. Never invent assets. Finish with a complete 9-role style, never save: the owner chooses Keep this then Save. Never mention tools or JSON.",
	"/plugins/studio":         "This is Studio, where the owner builds plugins that extend Ether by describing them. Start with studio_project_create using the closest starter. Use content_kind for a new library and list for Home rows and collections. Use the page starter when the owner explicitly asks for a console page. For a request that depends on a real service, use web_search and web_fetch as needed to verify its API, then replace example data and hosts with the requested source. Build a working draft straight away from the closest template instead of asking clarifying questions, keep real data sources (never typed-in sample titles or channels), check that it saves without diagnostics, preview problems or install-check errors, then summarise in two or three plain sentences what it adds and where it will appear, and offer one or two refinements. Talk to the owner in plain words: never mention plugin ids, runtimes, shadow mode, routes or tool names. Installing is the owner's choice through the install approval. Native hosted code reads non-secret settings with ether.settings.get() (a synchronous object); use defaults for missing values. Settings controls require both ether.settings: {\"$ref\": \"settings.schema.json\"} in manifest.json and that file with {\"fields\": [{\"key\": \"maxItems\", \"kind\": \"number\", \"label\": \"$t:max_items\"}]}. Define label text in i18n/en.json, read the value in the actual handler, and validate POST /ether/configure body fields with {status:200,body:{errors:{field:message}}}. Do not claim settings exist unless the referenced schema and consuming code are saved and validated. ether.kv.get(key) returns string or null; put(key,string), delete(key), and list(prefix) are synchronous. JSON-stringify objects before put and parse get results. Never probe guessed globals or private host calls; use the public APIs, and explain any remaining limitation instead of repeating checks. When the open draft was made from a Stremio add-on (template addon), it is the owner's real add-on as native code: read it with studio_project_read, then change it in place. Ether offers exactly the catalogues listed in manifest.json catalogs, so to drop catalogues save one edit to manifest.json with a JSON patch that removes their entries, using the paths in manifestOutline (highest index first); never resend the manifest whole. Reshape results in editCatalog, editMeta, editStreams or editSubtitles; it reaches the add-on only through ether.addon.get, whose link Ether keeps sealed. Never rewrite it from a template or add network permissions for the add-on.",
	DescribeCollectionRoute:   collectionDraftGuidance,
	CatalogSearchRoute:        collectionDraftGuidance + " This is a temporary catalogue search, not the collection editor. Return matching titles through the same drafts and previews. Call collection_draft in the first response when the request is clear. If the request is an unrecognised name or cannot be turned into meaningful rules, return no matches. Do not draft a popularity list to fill an empty search. Do not offer to save or edit a collection, and do not ask the owner to choose filters. Explain how the results fit their request. Keep the final explanation about the titles and their tone, without discussing drafts, rules or internal steps.",
}

// routeTools narrows the catalogue on pages with one job. Studio builds and
// installs drafts; the plugin_* developer tools exist for external AI apps
// and only send a model in circles here.
var routeTools = map[string]map[string]bool{
	"/livetv/channel-builder": {"livetv_channel_apply": true, "look_draft": true, "catalog_search": true, "title_details": true, "collection_list": true, "collection_preview": true, "web_search": true, "channel_summary": true, "livetv_channels": true},
	"/livetv/look":            {"look_draft": true, "catalog_search": true, "channel_summary": true},
	"/plugins/studio": {
		"studio_project_create": true, "studio_project_read": true, "studio_project_save": true,
		"plugin_install": true, "web_search": true, "web_fetch": true,
		"catalog_search": true, "title_details": true, "livetv_channels": true, "navigate": true,
	},
	DescribeCollectionRoute: {"collection_draft": true, "catalog_search": true, "title_details": true},
	CatalogSearchRoute:      {"collection_draft": true, "catalog_search": true, "title_details": true},
}

// deadlineNote is the stored, visible reason a turn ran out of time.
func deadlineNote(took time.Duration) string {
	return fmt.Sprintf("I stopped because this ran in the background for %d minutes. Send a message to continue from here.", max(1, int(took.Round(time.Minute).Minutes())))
}

const cutOffNote = "This step was cut off and left out."

// answerLimitNote ends an answer at the owner's limit. What was found and any
// approval card stay.
const answerLimitNote = "This answer reached the token limit in Language model settings."

func answerLimitOf(model Model) int {
	if m, ok := model.(interface{ AnswerLimit() int }); ok {
		return m.AnswerLimit()
	}
	return 0
}

// Promises of immediate work must be backed by a tool result in this turn.
// Questions and explanations may still end normally without invoking tools.
var actionAnnouncement = regexp.MustCompile(`(?i)((?:^|\b(?:now|am|i’m|i'm)\s+)(?:creating|drafting|submitting|proceeding|building|generating|applying|saving)\b|\b(?:i(?:'|’)?ll|i will|let me|i(?:'|’)?m going to|i am going to|i(?:'|’)?m about to)\s+(?:now\s+)?(?:create|draft|submit|build|generate|apply|save|call)\b|\b(?:watch|wait(?:ing)?|ready|sent|submit(?:ted|ting)?|creat(?:ed|ing))[^.!?\n]{0,100}\b(?:approval|review) card\b)`)

func announcesAction(text string) bool { return actionAnnouncement.MatchString(text) }

var errMissingToolCall = errors.New("model did not complete its promised tool call")

const missingToolNote = "The model could not finish the requested step. Try again."

type turnOutcome struct {
	reason         string
	workLimitSteps int
	note           string
	err            error
	parts          []part
	took           time.Duration
}

// loop runs the tool-calling loop for one turn.
func (s *Service) loop(ctx context.Context, p tools.Principal, threadID, turnID, ownerPrompt string, tc TurnContext, extra []llm.StreamMessage, emit func(Chunk) error) (outcome turnOutcome) {
	started := time.Now()
	iterations := 0
	defer func() {
		s.log.Debug("agent loop timings", "route", tc.Route, "iterations", iterations, "duration", time.Since(started))
	}()
	var parts []part
	defer func() { outcome.parts = parts }()
	persistProgress := func() error {
		return s.saveTurnParts(ctx, turnID, append(parts, part{"type": "step-start", "turnStatus": "pending"}))
	}
	tokensUsed, previousInput := 0, 0
	textSeq := 0

	p.Route = tc.Route
	if err := ctx.Err(); err != nil {
		return turnOutcome{err: err}
	}
	visible := s.catalogue.Visible(ctx, p)
	defs := make([]llm.ToolDef, 0, len(visible))
	byName := map[string]tools.Tool{}
	allow := routeTools[tc.Route]
	for _, t := range visible {
		if allow != nil && !allow[t.Name] {
			continue
		}
		defs = append(defs, llm.ToolDef{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
		byName[t.Name] = t
	}
	webLinks := newTurnWebLinks(ownerPrompt)
	stored, err := s.store.AllMessages(ctx, threadID)
	if err != nil {
		return turnOutcome{err: err}
	}
	// Exclude this turn's own placeholder, even if another writer appended.
	for i, msg := range stored {
		if msg.ID == turnID {
			stored = stored[:i]
			break
		}
	}
	if len(stored) > 100 {
		stored = stored[len(stored)-100:]
	}
	for len(stored) > 0 && stored[0].Role != "user" {
		stored = stored[1:]
	}
	book := &resultBook{off: s.headlessDescribe || tc.Route == DescribeCollectionRoute || tc.Route == CatalogSearchRoute}
	limits := modelRoom(ctx, s.model)
	if limits.context > 0 {
		// A quarter of a small model's room, at four bytes a token.
		book.part = min(maxToolOutputBytes, max(smallestPart, limits.context))
	}
	if !book.off {
		read := book.tool()
		defs = append(defs, llm.ToolDef{Name: read.Name, Description: read.Description, InputSchema: read.InputSchema})
		byName[read.Name] = read
	}
	messages := historyToModel(stored, book)
	if tc.Route == DescribeCollectionRoute || tc.Route == CatalogSearchRoute {
		var requests []string
		for _, message := range messages {
			if message.Role == "user" {
				requests = append(requests, message.Content)
			}
		}
		ctx = collections.WithDescribeAudience(ctx, requests)
		if tc.Route == DescribeCollectionRoute && len(tc.ContentScope) != 0 {
			ctx = collections.WithDescribeScope(ctx, tc.MediaType, tc.ContentScope)
		}
	}
	messages = append(messages, extra...)

	draftSceneID := ""
	if len(tc.Draft) > 0 && len(tc.Draft) <= 64<<10 {
		var dc struct {
			SceneID string `json:"sceneId"`
		}
		if json.Unmarshal(tc.Draft, &dc) == nil {
			draftSceneID = strings.TrimSpace(dc.SceneID)
		}
	}

	system := systemPrompt
	if tc.Route == "/problems" || strings.HasPrefix(tc.Route, "/problems/") {
		system += s.problemGuidance()
	}
	if tc.Route != "" {
		system += "\n\nThe owner is currently on console route " + tc.Route + "."
		if g := routeGuidance[tc.Route]; g != "" {
			system += " " + g
		}
		if (tc.Route == "/livetv/look" || tc.Route == "/livetv/channel-builder") && len(tc.Draft) > 0 && len(tc.Draft) <= 64<<10 {
			system += " Current unsaved look and selected channel: " + string(tc.Draft)
		}
		if tc.Record != nil && tc.Record.Type != "" {
			system += fmt.Sprintf(" They are looking at a %s (id %s).", tc.Record.Type, tc.Record.ID)
		}
		switch tc.MediaType {
		case "movie":
			system += " The owner asked for movies only."
		case "show":
			system += " The owner asked for TV shows only."
		case "mixed":
			system += " The owner asked for movies and TV shows together."
		}
	}

	question := max(0, len(messages)-1)
	for question > 0 && messages[question].Role != "user" {
		question--
	}
	request := llm.ToolRequest{System: system, Tools: defs, Temperature: 0.3}
	tooLong := 0
	// written is what all steps of this answer wrote, for the owner's limit.
	written, answerLimit := 0, answerLimitOf(s.model)
	var guard circleGuard
	circling := false
	missingCalls := 0
	toolChoice := ""
	pendingRepairs := map[string]int{}
	var incompleteLookRoles []string
	var stageMu sync.Mutex
	lastStage := ""
	if tc.Route == DescribeCollectionRoute && !s.headlessDescribe {
		ctx = core.WithDescribeStage(ctx, func(stage string) {
			stageMu.Lock()
			defer stageMu.Unlock()
			if stage != lastStage {
				lastStage = stage
				_ = emit(Chunk{"type": "data-collection-progress", "data": stage, "transient": true})
			}
		})
	}
	incompleteLookTool := ""
	issuedApproval := false
	for step := 0; s.maxSteps <= 0 || step < s.maxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return turnOutcome{err: err}
		}
		if time.Since(started) >= longestTurn {
			return turnOutcome{reason: "stop", note: stillThere}
		}
		if answerLimit > 0 {
			if request.AnswerLeft = answerLimit - written; request.AnswerLeft < config.MinAnswerTokens {
				return turnOutcome{reason: "stop", note: answerLimitNote}
			}
		}
		if err := emit(chunkStartStep()); err != nil {
			return turnOutcome{err: err}
		}
		if err := ctx.Err(); err != nil {
			_ = emit(chunkFinishStep())
			return turnOutcome{err: err}
		}
		iterations++
		modelStarted := time.Now()
		streamCtx, stopStream := context.WithCancel(ctx)
		request.Messages, request.ToolChoice = messages, toolChoice
		book.fit(&request, &question, limits)
		messages = request.Messages
		estimate := llm.EstimateTokens(request)
		ch, err := s.model.StreamTools(streamCtx, request)
		if err != nil {
			stopStream()
			s.log.Debug("agent model step timings", "route", tc.Route, "step", step+1, "duration", time.Since(modelStarted), "tool_calls", 0)
			_ = emit(chunkFinishStep())
			return turnOutcome{err: err}
		}
		var text strings.Builder
		textID := ""
		stepInput, stepCachedInput, stepOutput := 0, 0, 0
		var calls []llm.ToolCall
		var streamErr error
		for ev := range ch {
			switch ev.Kind {
			case llm.EventTextDelta:
				if textID == "" {
					textSeq++
					textID = fmt.Sprintf("txt_%d", textSeq)
					if err := emit(chunkTextStart(textID)); err != nil {
						streamErr = err
					}
				}
				text.WriteString(ev.Text)
				if emitErr := emit(chunkTextDelta(textID, ev.Text)); emitErr != nil {
					streamErr = emitErr
				}
			case llm.EventToolCallStart:
				_ = emit(chunkToolInputStart(ev.ToolCallID, ev.ToolName))
			case llm.EventToolCallDelta:
				_ = emit(chunkToolInputDelta(ev.ToolCallID, ev.InputDelta))
			case llm.EventToolCallDropped:
				_ = emit(chunkToolOutputError(ev.ToolCallID, cutOffNote))
			case llm.EventToolCall:
				calls = append(calls, llm.ToolCall{ID: ev.ToolCallID, Name: ev.ToolName, Input: ev.Input, Signature: ev.Signature})
				var in any
				_ = json.Unmarshal(ev.Input, &in)
				if in == nil {
					in = map[string]any{}
				}
				_ = emit(chunkToolInputAvailable(ev.ToolCallID, ev.ToolName, in))
			case llm.EventUsage:
				if ev.InputTokens > 0 {
					stepInput = ev.InputTokens
					stepCachedInput = ev.CachedInputTokens
				}
				if ev.OutputTokens > 0 {
					stepOutput = ev.OutputTokens
				}
			case llm.EventError:
				streamErr = ev.Err
			}
			if streamErr != nil {
				break
			}
		}
		stopStream()
		// A cancelled provider can close the channel without sending its
		// last event. Keep received text, then stop before dispatching tools.
		if err := ctx.Err(); err != nil {
			streamErr = err
		}
		s.log.Debug("agent model step timings", "route", tc.Route, "step", step+1, "duration", time.Since(modelStarted), "tool_calls", len(calls))
		if textID != "" {
			_ = emit(chunkTextEnd(textID))
		}
		// Keep reported usage for each side. When output usage is missing,
		// estimate it from text and completed calls, never streamed fragments.
		if stepOutput == 0 {
			outputBytes := text.Len()
			for _, call := range calls {
				outputBytes += len(call.Name) + len(call.Input)
			}
			stepOutput = (outputBytes + 3) / 4
		}
		limits.learn(estimate, stepInput)
		if stepInput > 0 {
			inputAdded := max(0, stepInput-previousInput)
			if stepCachedInput > 0 {
				// Uncached work includes any new input that missed the cache.
				// Charge the larger amount so that overlap is counted once.
				inputAdded = max(inputAdded, stepInput-stepCachedInput)
			}
			tokensUsed += inputAdded
			previousInput = stepInput
		}
		tokensUsed += stepOutput
		written += stepOutput
		budgetExhausted := s.budget > 0 && tokensUsed >= s.budget
		if text.Len() > 0 || (streamErr == nil && len(calls) > 0) {
			parts = append(parts, part{"type": "step-start"})
		}
		if text.Len() > 0 {
			parts = append(parts, part{"type": "text", "text": text.String()})
		}
		if errors.Is(streamErr, llm.ErrQuestionTooLong) && text.Len() == 0 && len(calls) == 0 && tooLong < maxTooLong {
			// The service knows better how much fits. Try again with less.
			tooLong++
			limits.tooLong(ctx, s.model, estimate)
			_ = emit(chunkFinishStep())
			continue
		}
		if streamErr != nil {
			// They were shown as begun and will not run.
			for _, call := range calls {
				_ = emit(chunkToolOutputError(call.ID, cutOffNote))
			}
		}
		if errors.Is(streamErr, llm.ErrAnswerLimit) {
			_ = emit(chunkFinishStep())
			return turnOutcome{reason: "stop", note: answerLimitNote}
		}
		if streamErr != nil {
			_ = emit(chunkFinishStep())
			return turnOutcome{err: streamErr}
		}
		tooLong = 0
		if circling {
			for _, call := range calls {
				_ = emit(chunkToolOutputError(call.ID, circleNote))
			}
			_ = emit(chunkFinishStep())
			if text.Len() == 0 {
				return turnOutcome{reason: "stop", note: circleNote}
			}
			return turnOutcome{reason: "stop"}
		}
		if len(calls) == 0 {
			_ = emit(chunkFinishStep())
			if len(defs) > 0 && (toolChoice != "" || len(pendingRepairs) > 0 || len(incompleteLookRoles) > 0 || (!issuedApproval && announcesAction(text.String()))) {
				if missingCalls >= 2 || step+1 == s.maxSteps || budgetExhausted {
					return turnOutcome{err: errMissingToolCall}
				}
				if err := persistProgress(); err != nil {
					return turnOutcome{err: err}
				}
				missingCalls++
				toolChoice = "required"
				nudge := "You announced an action but did not call a tool, or left a tool validation error unresolved. Call the appropriate tool now with valid arguments. Correct the exact field named in any error. Do not announce an approval card before the tool returns pending_approval. Do not respond with another promise."
				if len(pendingRepairs) > 0 {
					toolChoice = slices.Min(slices.Collect(maps.Keys(pendingRepairs)))
				} else if len(incompleteLookRoles) > 0 && incompleteLookTool != "" && byName[incompleteLookTool].Name != "" {
					toolChoice = incompleteLookTool
					nudge = fmt.Sprintf("The style draft is still missing required roles (%s). Do not say the style is finished while roles are missing. Call %s now with the cumulative look and add enabled, non-empty scenes for the remaining roles.", strings.Join(incompleteLookRoles, ", "), incompleteLookTool)
				} else if tc.Route == "/livetv/look" && byName["look_draft"].Name != "" {
					toolChoice = "look_draft"
				} else if tc.Route == "/livetv/channel-builder" && strings.Contains(strings.ToLower(text.String()), "approval") && byName["livetv_channel_apply"].Name != "" {
					toolChoice = "livetv_channel_apply"
				}
				messages = append(messages, llm.StreamMessage{Role: "assistant", Content: text.String()}, llm.StreamMessage{Role: "user", Content: nudge})
				continue
			}
			return turnOutcome{reason: "stop"}
		}
		toolChoice = ""
		assistantMsg := llm.StreamMessage{Role: "assistant", Content: text.String(), ToolCalls: calls}
		messages = append(messages, assistantMsg)
		var results, whole []llm.ToolResult
		// Describe tools are read-only and independent within a model batch.
		// Bound concurrency and replay transcript outputs in model order.
		type execution struct {
			result llm.ToolResult
			output part
			chunks []Chunk
		}
		parallel := (s.headlessDescribe || tc.Route == DescribeCollectionRoute) && len(calls) > 1
		executions := make([]execution, len(calls))
		if parallel {
			var wg sync.WaitGroup
			// A fixed worker pool also bounds goroutine count for a large model batch.
			next := make(chan int)
			for worker := 0; worker < min(4, len(calls)); worker++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for idx := range next {
						if ctx.Err() != nil {
							return
						}
						collect := func(c Chunk) error { executions[idx].chunks = append(executions[idx].chunks, c); return nil }
						executions[idx].result, executions[idx].output = s.executeTool(ctx, p, threadID, turnID, byName, webLinks, calls[idx], collect)
					}
				}()
			}
		dispatch:
			for idx := range calls {
				select {
				case next <- idx:
				case <-ctx.Done():
					break dispatch
				}
			}
			close(next)
			wg.Wait()
		}
		// Each call can retry one failed call for the same tool from an
		// earlier step. Calls in the same batch are independent.
		retries := maps.Clone(pendingRepairs)
		var searchLinks []map[string]string
		for idx, call := range calls {
			if parallel && executions[idx].output == nil {
				continue
			}
			if !parallel && ctx.Err() != nil {
				break
			}
			// Editor proposals carry the owner's current unsaved channel through
			// approval replay, rather than rebuilding from the saved channel.
			if tc.Route == "/livetv/channel-builder" && call.Name == "livetv_channel_apply" {
				var draft struct {
					Channel json.RawMessage `json:"channel"`
					Editor  bool            `json:"editor"`
				}
				var input map[string]any
				if json.Unmarshal(call.Input, &input) == nil && input != nil {
					// Fail closed if the editor context is missing or too large.
					input["editorChannel"] = map[string]any{}
					if len(tc.Draft) <= 64<<10 && json.Unmarshal(tc.Draft, &draft) == nil && draft.Editor && len(draft.Channel) > 0 {
						input["editorChannel"] = draft.Channel
					}
					call.Input = json.RawMessage(mustJSON(input))
				}
			}
			var res llm.ToolResult
			var outPart part
			if parallel {
				res, outPart = executions[idx].result, executions[idx].output
				for _, c := range executions[idx].chunks {
					if err := emit(c); err != nil {
						return turnOutcome{err: err}
					}
				}
			} else {
				res, outPart = s.executeTool(ctx, p, threadID, turnID, byName, webLinks, call, emit)
			}
			if call.Name == "web_search" && !res.IsError {
				if output, ok := outPart["output"].(map[string]any); ok {
					links, _ := output["results"].([]map[string]string)
					searchLinks = append(searchLinks, links...)
				}
			}
			parts = append(parts, outPart)
			// Approval / secret parts are appended right after their tool part.
			if extra, ok := outPart["__extraPart"]; ok {
				delete(outPart, "__extraPart")
				if ep, isPart := extra.(part); isPart {
					issuedApproval = ep["type"] == "approval-request" || issuedApproval
					parts = append(parts, ep)
				}
			}
			retry := retries[call.Name] > 0
			if retry {
				retries[call.Name]--
			}
			if res.IsError {
				if _, available := byName[call.Name]; available && call.Name != "web_fetch" && !retry {
					pendingRepairs[call.Name]++
				}
			} else {
				missingCalls = 0
				if retry {
					pendingRepairs[call.Name]--
					if pendingRepairs[call.Name] == 0 {
						delete(pendingRepairs, call.Name)
					}
				}
				if draftSceneID == "" && (call.Name == "look_draft" || call.Name == "livetv_look_draft") {
					if outMap, ok := outPart["output"].(map[string]any); ok {
						if complete, hasComplete := outMap["complete"].(bool); hasComplete {
							if complete {
								incompleteLookRoles = nil
								incompleteLookTool = ""
								missingCalls = 0
							} else {
								nextMissing := stringSliceFromAny(outMap["missingRoles"])
								if len(incompleteLookRoles) == 0 || len(nextMissing) < len(incompleteLookRoles) {
									missingCalls = 0
								}
								incompleteLookRoles = nextMissing
								incompleteLookTool = call.Name
							}
						}
					}
				}
			}
			whole = append(whole, res)
			results = append(results, book.show(res))
			if err := persistProgress(); err != nil {
				_ = emit(chunkFinishStep())
				return turnOutcome{err: err}
			}
		}
		for _, link := range searchLinks {
			webLinks.add(link["url"])
		}
		messages = append(messages, llm.StreamMessage{Role: "tool", ToolResults: results})
		if err := emit(chunkFinishStep()); err != nil {
			return turnOutcome{err: err}
		}
		if err := ctx.Err(); err != nil {
			return turnOutcome{err: err}
		}
		if budgetExhausted {
			if len(pendingRepairs) > 0 || len(incompleteLookRoles) > 0 {
				return turnOutcome{err: errMissingToolCall}
			}
			if s.headlessDescribe {
				return turnOutcome{reason: "tool-calls"}
			}
			return turnOutcome{reason: "other", workLimitSteps: iterations}
		}
		var pause time.Duration
		if pause, circling = guard.step(calls, whole, time.Now()); circling {
			s.log.Info("agent turn goes in circles; asking for the answer", "route", tc.Route, "rounds", iterations)
			messages = append(messages, llm.StreamMessage{Role: "user", Content: circleMessage})
			toolChoice = llm.ToolChoiceNone
		} else if pause > 0 {
			select {
			case <-time.After(pause):
			case <-ctx.Done():
				return turnOutcome{err: ctx.Err()}
			}
		}
	}
	if len(pendingRepairs) > 0 || len(incompleteLookRoles) > 0 {
		return turnOutcome{err: errMissingToolCall}
	}
	if s.headlessDescribe {
		return turnOutcome{reason: "tool-calls"}
	}
	return turnOutcome{
		reason:         "tool-calls",
		workLimitSteps: iterations,
	}
}

func stringSliceFromAny(v any) []string {
	switch xs := v.(type) {
	case []string:
		return append([]string(nil), xs...)
	case []any:
		out := make([]string, 0, len(xs))
		for _, item := range xs {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// executeTool validates, runs, audits and renders one tool call. It returns
// the model-facing result and the stored UI part. A proposal or secret
// request adds an extra part under the "__extraPart" key (stripped by caller).
func (s *Service) executeTool(ctx context.Context, p tools.Principal, threadID, turnID string, byName map[string]tools.Tool, webLinks turnWebLinks, call llm.ToolCall, emit func(Chunk) error) (llm.ToolResult, part) {
	started := time.Now()
	defer func() {
		s.log.Debug("agent tool timings", "tool", call.Name, "call_id", call.ID, "duration", time.Since(started))
	}()
	toolPart := part{
		"type": "tool-" + call.Name, "toolCallId": call.ID, "state": "input-available",
	}
	if call.Signature != "" {
		// Replayed history must return the provider's signature with the call.
		toolPart["callSignature"] = call.Signature
	}
	var input map[string]any
	var inputErr error
	if call.Name == "studio_project_save" && json.Valid(call.Input) {
		// Patch values may contain numbers that cannot round-trip through float64.
		dec := json.NewDecoder(bytes.NewReader(call.Input))
		dec.UseNumber()
		inputErr = dec.Decode(&input)
	} else {
		inputErr = json.Unmarshal(call.Input, &input)
	}
	if inputErr != nil || input == nil {
		input = map[string]any{}
		toolPart["input"] = input
		if len(call.Input) > 0 && string(call.Input) != "{}" {
			return s.toolError(ctx, p, threadID, call, toolPart, emit,
				tools.Userf("Tool input was not a JSON object."))
		}
	} else {
		toolPart["input"] = input
	}
	tool, ok := byName[call.Name]
	if !ok {
		return s.toolError(ctx, p, threadID, call, toolPart, emit,
			tools.Userf("Tool %q is not available.", call.Name))
	}
	if err := validateInput(tool.InputSchema, input); err != nil {
		return s.toolError(ctx, p, threadID, call, toolPart, emit,
			tools.Userf("Invalid tool input: %v", err))
	}
	if call.Name == "web_fetch" && !webLinks.allows(input["url"]) {
		_, output := s.toolError(ctx, p, threadID, call, toolPart, emit,
			tools.Userf("Invalid tool input: %v", "url"))
		output["modelErrorText"] = "Use an exact link from the owner's message or a previous web search in this turn."
		return modelToolResult(call.ID, call.Name, output, nil), output
	}
	start := time.Now()
	if call.Name == "catalog_search" || call.Name == "title_details" {
		core.ReportDescribeStage(ctx, "find")
	}
	result, err := tool.Execute(ctx, p, input)
	dur := time.Since(start)
	if err != nil {
		_ = s.store.Audit(ctx, threadID, call.Name, principalLabel(p), "error", tools.SafeMessage(err), dur)
		s.log.Debug("agent tool failed", "tool", call.Name, "err", err)
		msg := tools.SafeMessage(err)
		toolPart["state"] = "output-error"
		toolPart["errorText"] = msg
		_ = emit(chunkToolOutputError(call.ID, msg))
		return modelToolResult(call.ID, call.Name, toolPart, nil), toolPart
	}

	output := map[string]any{}
	for k, v := range result.Data {
		output[k] = v
	}
	status := "ok"

	if result.Proposal != nil {
		prop := result.Proposal
		details, _ := json.Marshal(prop.Details)
		if prop.Details == nil {
			details = json.RawMessage(`[]`)
		}
		approvalInput := input
		if len(prop.Input) > 0 {
			approvalInput = prop.Input
		}
		appr, aerr := s.store.CreateApproval(ctx, Approval{
			ThreadID: threadID, MessageID: turnID, ToolName: call.Name, Input: approvalInput,
			Category: prop.Category, Description: prop.Description, Details: details,
		})
		status = "proposal"
		if aerr == nil {
			toolPart["__extraPart"] = part{
				"type": "approval-request", "approvalId": appr.ID,
				"categoryLabel": prop.Category, "description": prop.Description,
				"details": json.RawMessage(details), "status": "pending",
			}
			output["status"] = "pending_approval"
			output["approvalId"] = appr.ID
			output["message"] = "This change is waiting for the owner's approval on an approval card. It has not been applied. Tell the owner it is waiting for approval."
		} else {
			s.log.Warn("agent approval store failed", "tool", call.Name, "err", aerr)
			return s.toolError(ctx, p, threadID, call, toolPart, emit,
				tools.Userf("Could not create the approval card. Try again."))
		}
	}
	if result.Secret != nil {
		sec := result.Secret
		req, serr := s.store.CreateSecret(ctx, SecretReq{
			ThreadID: threadID, MessageID: turnID,
			ProviderLabel: sec.ProviderLabel, CredentialLabel: sec.CredentialLabel,
			Purpose: sec.Purpose, HelpURL: sec.HelpURL,
		})
		status = "secret_request"
		if serr == nil {
			s.keepSecret(ctx, req, sec.Store)
			sp := part{
				"type": "secret-request", "requestId": req.ID,
				"providerLabel": sec.ProviderLabel, "credentialLabel": sec.CredentialLabel,
				"purpose": sec.Purpose, "status": "pending",
			}
			if sec.HelpURL != "" {
				sp["helpUrl"] = sec.HelpURL
			}
			toolPart["__extraPart"] = sp
			output["status"] = "secret_requested"
			output["message"] = "A secret request card is waiting for the owner. The value goes straight to sealed storage and will never be shown in chat. Tell the owner to use the card."
		} else {
			output["status"] = "secret_request_failed"
			s.log.Warn("agent secret store failed", "tool", call.Name, "err", serr)
		}
	}
	if result.Navigate != "" {
		output["navigate"] = result.Navigate
	}
	if len(result.Links) > 0 {
		output["links"] = result.Links
	}
	if tool.Summarize != nil && len(result.Data) == 0 {
		output["summary"] = tool.Summarize(result)
	}
	_ = s.store.Audit(ctx, threadID, call.Name, principalLabel(p), status, "", dur)
	toolPart["state"] = "output-available"
	toolPart["output"] = output
	_ = emit(chunkToolOutputAvailable(call.ID, output))
	return modelToolResult(call.ID, call.Name, toolPart, nil), toolPart
}

func (s *Service) toolError(ctx context.Context, p tools.Principal, threadID string, call llm.ToolCall, toolPart part, emit func(Chunk) error, err error) (llm.ToolResult, part) {
	msg := tools.SafeMessage(err)
	_ = s.store.Audit(ctx, threadID, call.Name, principalLabel(p), "error", msg, 0)
	toolPart["state"] = "output-error"
	toolPart["errorText"] = msg
	_ = emit(chunkToolOutputError(call.ID, msg))
	return modelToolResult(call.ID, call.Name, toolPart, nil), toolPart
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// DecideApproval approves or rejects a stored proposal. Approval re-runs the
// tool's Execute with the stored input to rebuild the proposal closure, then
// applies it. The stored part is patched to the final status.
func (s *Service) DecideApproval(ctx context.Context, p tools.Principal, id, decision, note string) (Approval, error) {
	appr, ok, err := s.store.GetApproval(ctx, id)
	if err != nil {
		return appr, err
	}
	if !ok {
		return appr, fmt.Errorf("approval not found")
	}
	if appr.Status != "pending" {
		return appr, fmt.Errorf("approval is already %s", appr.Status)
	}
	if decision != "approved" && decision != "rejected" {
		return appr, fmt.Errorf("decision must be approved or rejected")
	}
	claimed, err := s.store.ClaimApproval(ctx, id)
	if err != nil {
		return appr, err
	}
	if !claimed {
		return appr, fmt.Errorf("approval is already being decided")
	}
	appr.DecisionNote = note
	switch decision {
	case "rejected":
		appr.Status = "rejected"
	case "approved":
		err = s.applyApproval(ctx, p, &appr)
		if err != nil {
			appr.Status = "failed"
			appr.FailureReason = tools.SafeMessage(err)
		} else {
			appr.Status = "approved"
		}
	default:
		return appr, fmt.Errorf("decision must be approved or rejected")
	}
	// Persist the outcome even if the caller disconnects after claiming it.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.store.UpdateApproval(finishCtx, appr); err != nil {
		return appr, err
	}
	s.patchPart(finishCtx, appr.ThreadID, appr.MessageID, "approval-request", "approvalId", appr.ID, map[string]any{
		"status": appr.Status, "decisionNote": appr.DecisionNote, "failureReason": appr.FailureReason,
	})
	return appr, nil
}

func (s *Service) applyApproval(ctx context.Context, p tools.Principal, appr *Approval) error {
	replayCtx := tools.WithApprovalReplay(ctx)
	tool, ok := s.catalogue.Lookup(replayCtx, p, appr.ToolName)
	if !ok {
		return tools.Userf("The tool for this change is no longer available.")
	}
	input := appr.Input
	if input == nil {
		input = map[string]any{}
	}
	// Older prompt-only collection proposals persisted an empty optional enum.
	if appr.ToolName == "collection_create_from_prompt" && input["mediaType"] == "" {
		input = maps.Clone(input)
		delete(input, "mediaType")
	}
	if err := validateInput(tool.InputSchema, input); err != nil {
		return tools.Userf("The stored change no longer validates: %v", err)
	}
	start := time.Now()
	result, err := tool.Execute(replayCtx, p, input)
	if err != nil {
		_ = s.store.Audit(ctx, appr.ThreadID, appr.ToolName, principalLabel(p), "error", tools.SafeMessage(err), time.Since(start))
		return err
	}
	if result.Secret != nil {
		sec := result.Secret
		if sec.Store == nil {
			return tools.Userf("The secret request is no longer available.")
		}
		req, err := s.store.CreateSecret(ctx, SecretReq{ThreadID: appr.ThreadID, MessageID: appr.MessageID, ProviderLabel: sec.ProviderLabel, CredentialLabel: sec.CredentialLabel, Purpose: sec.Purpose, HelpURL: sec.HelpURL})
		if err != nil {
			return err
		}
		s.keepSecret(ctx, req, sec.Store)
		parts := []map[string]any{{"type": "secret-request", "requestId": req.ID, "providerLabel": sec.ProviderLabel, "credentialLabel": sec.CredentialLabel, "purpose": sec.Purpose, "status": "pending"}}
		raw, err := json.Marshal(parts)
		if err != nil {
			return err
		}
		message, err := s.store.AppendMessage(ctx, appr.ThreadID, "assistant", raw)
		if err != nil {
			return err
		}
		return s.store.linkSecretMessage(ctx, req.ID, message.ID)
	}
	if result.Proposal == nil || result.Proposal.Apply == nil {
		_ = s.store.Audit(ctx, appr.ThreadID, appr.ToolName, principalLabel(p), "error", "proposal could not be rebuilt", time.Since(start))
		return tools.Userf("The change could not be rebuilt. Ask again to create a fresh proposal.")
	}
	applied, err := result.Proposal.Apply(ctx)
	if err == nil {
		appr.Result = applied.Data
		appr.ConsoleInviteURL = applied.ConsoleInviteURL
		appr.Undo = applied.Undo
		if len(appr.Undo) > 0 {
			appr.Result["canUndo"] = true
		}
	}
	status := "approved"
	mapErr := ""
	if err != nil {
		status = "apply_failed"
		mapErr = tools.SafeMessage(err)
	}
	_ = s.store.Audit(ctx, appr.ThreadID, appr.ToolName, principalLabel(p), status, mapErr, time.Since(start))
	return err
}

const secretRetention = 30 * 24 * time.Hour

var (
	errSecretNotFound = errors.New("secret request not found")
	errSecretExpired  = errors.New("secret request has expired")
	errSecretStoring  = errors.New("secret request is already being stored")
)

type secretLifetime struct {
	thread string
	timer  *time.Timer
}

func (s *Service) keepSecret(ctx context.Context, req SecretReq, fn func(context.Context, string) error) {
	s.mu.Lock()
	s.secrets[req.ID] = fn
	s.secretLifetimes[req.ID] = secretLifetime{thread: req.ThreadID, timer: time.AfterFunc(secretRetention, func() {
		s.mu.Lock()
		s.dropSecretLocked(req.ID)
		s.mu.Unlock()
	})}
	s.mu.Unlock()
	// A thread delete may have committed while the tool was building the card.
	if _, exists, err := s.store.GetSecret(ctx, req.ID); err == nil && !exists {
		s.mu.Lock()
		s.dropSecretLocked(req.ID)
		s.mu.Unlock()
	}
}

func (s *Service) dropSecretLocked(id string) {
	if lifetime, ok := s.secretLifetimes[id]; ok {
		lifetime.timer.Stop()
		delete(s.secretLifetimes, id)
	}
	delete(s.secrets, id)
}

func (s *Service) dropThreadSecrets(thread string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, lifetime := range s.secretLifetimes {
		if lifetime.thread == thread {
			s.dropSecretLocked(id)
		}
	}
}

// SubmitSecret stores a submitted credential through the request's Store
// closure. The value is never logged, stored in a message or returned.
func (s *Service) SubmitSecret(ctx context.Context, id, value string) error {
	req, ok, err := s.store.GetSecret(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return errSecretNotFound
	}
	switch req.Status {
	case "stored":
		return nil
	case "storing":
		return errSecretStoring
	case "pending":
	default:
		return errSecretExpired
	}
	claimed, err := s.store.claimSecret(ctx, id)
	if err != nil {
		return err
	}
	if !claimed {
		latest, found, err := s.store.GetSecret(ctx, id)
		if err != nil {
			return err
		}
		if !found {
			return errSecretNotFound
		}
		if latest.Status == "expired" {
			return errSecretExpired
		}
		if latest.Status == "stored" {
			return nil
		}
		return errSecretStoring
	}
	s.mu.Lock()
	storeFn := s.secrets[id]
	s.mu.Unlock()
	if storeFn == nil {
		// The closure expired or did not survive a restart.
		_ = s.store.UpdateSecretStatus(ctx, id, "expired")
		s.patchPart(ctx, req.ThreadID, req.MessageID, "secret-request", "requestId", id, map[string]any{"status": "expired"})
		return errSecretExpired
	}
	if err := storeFn(ctx, value); err != nil {
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = s.store.UpdateSecretStatus(finishCtx, id, "pending")
		cancel()
		s.log.Warn("agent secret store failed", "request", id, "err", tools.SafeMessage(err))
		return fmt.Errorf("could not store the secret")
	}
	s.mu.Lock()
	s.dropSecretLocked(id)
	s.mu.Unlock()
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.store.UpdateSecretStatus(finishCtx, id, "stored"); err != nil {
		return err
	}
	s.patchPart(finishCtx, req.ThreadID, req.MessageID, "secret-request", "requestId", id, map[string]any{"status": "stored"})
	return nil
}

// patchPart updates fields of one stored part identified by type + id key.
func (s *Service) patchPart(ctx context.Context, threadID, messageID, partType, idKey, id string, fields map[string]any) {
	raw, err := s.store.messageParts(ctx, threadID, messageID)
	if err != nil {
		s.log.Warn("agent card lookup failed", "message", messageID, "type", partType, "err", err)
		return
	}
	var parts []map[string]any
	if err := json.Unmarshal(raw, &parts); err != nil {
		s.log.Warn("agent card could not be read", "message", messageID, "type", partType, "err", err)
		return
	}
	changed := false
	for _, pt := range parts {
		if pt["type"] == partType && pt[idKey] == id {
			for k, v := range fields {
				if s, isStr := v.(string); isStr && s == "" {
					continue
				}
				pt[k] = v
			}
			changed = true
		}
	}
	if changed {
		b, _ := json.Marshal(parts)
		if err := s.store.UpdateParts(ctx, messageID, b); err != nil {
			s.log.Warn("agent card update failed", "message", messageID, "type", partType, "err", err)
		}
	}
}
