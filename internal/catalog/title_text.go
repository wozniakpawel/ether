package catalog

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// The catalogue stores one language: the server's. A viewer can read titles
// and descriptions in another one, whose text is kept here, one row per
// title and language. A row with empty text records that TMDB has no
// translation, so the title is not asked for again until the row is old.
//
// Browsable movies and shows get their rows from the translations block every
// sync and detail fetch already downloads (syncedTitleTexts).
// title_text_fill.go fetches the rest, and records what has no translation.
func init() {
	store.RegisterAfter("title_text", "catalog")
	store.Register("title_text", 1, `CREATE TABLE title_text (
		language TEXT NOT NULL,
		key BIGINT NOT NULL,
		title TEXT NOT NULL,
		summary TEXT NOT NULL,
		tagline TEXT NOT NULL,
		checked_at BIGINT NOT NULL,
		PRIMARY KEY(language,key)
	);`)
}

// SetViewerLanguages names the languages viewers read beyond the server's.
// Nil, or an empty list, stores and fetches nothing.
func (c *Catalog) SetViewerLanguages(languages func(context.Context) []string) {
	c.titleText.languages.Store(&languages)
}

func (c *Catalog) viewerLanguages(ctx context.Context) []string {
	if fn := c.titleText.languages.Load(); fn != nil && *fn != nil {
		return (*fn)(ctx)
	}
	return nil
}

// TitleTextGeneration changes when stored text in a viewer's language does.
func (c *Catalog) TitleTextGeneration() uint64 {
	if c == nil {
		return 0
	}
	return c.titleText.gen.Load()
}

// What a node tells the others about stored text: that some changed, or that
// the name of a film or show did, which search reads.
const (
	titleTextHint  = "text"
	titleTextNames = "names"
)

// SetTitleTextBus connects the nodes of a cluster: text one of them stores
// changes the generation on all of them, so none keeps the pages it cached,
// and a changed name makes each read the names it searches again. Nil
// disconnects.
func (c *Catalog) SetTitleTextBus(bus clusterbus.Bus) {
	if c == nil {
		return
	}
	s := &c.titleText
	iv := clusterbus.NewInvalidator(bus, "title_text", c.log, func(_ context.Context, hints []string, all bool) {
		s.gen.Add(1)
		if all || slices.Contains(hints, titleTextNames) {
			c.translatedNamesChanged()
		}
	})
	s.mu.Lock()
	old := s.bus
	s.bus = iv
	s.mu.Unlock()
	old.Close()
}

// titleTextChanged follows a committed change of stored text, here and on
// the other nodes. names says that the name of a film or show changed.
func (c *Catalog) titleTextChanged(names bool) {
	s := &c.titleText
	s.gen.Add(1)
	hint := titleTextHint
	if names {
		hint = titleTextNames
		c.translatedNamesChanged()
	}
	s.mu.Lock()
	bus := s.bus
	s.mu.Unlock()
	bus.Notify(hint)
}

// translatedText picks one language out of TMDB's translations. The locale's
// own country wins field by field, then any other country of the language. A
// field TMDB leaves empty stays empty: the server's text is shown there.
func translatedText(translations *tmdb.Translations, locale string) core.TitleText {
	out := core.TitleText{Language: locale}
	if translations == nil {
		return out
	}
	primary, country, _ := strings.Cut(locale, "-")
	want := tmdb.MetadataLanguage(primary)
	for _, sameCountry := range []bool{true, false} {
		for _, tr := range translations.Translations {
			if !strings.EqualFold(tmdb.MetadataLanguage(tr.Language), want) || strings.EqualFold(tr.Country, country) != sameCountry {
				continue
			}
			name := strings.TrimSpace(tr.Data.Title)
			if name == "" {
				name = strings.TrimSpace(tr.Data.Name)
			}
			if len(name) > maxAltTitleLen {
				name = ""
			}
			fill(&out.Title, name)
			fill(&out.Summary, strings.TrimSpace(tr.Data.Overview))
			fill(&out.Tagline, strings.TrimSpace(tr.Data.Tagline))
		}
	}
	return out
}

func fill(field *string, value string) {
	if *field == "" {
		*field = value
	}
}

// viewerTexts is the text of one fetched title in every viewer language.
func (c *Catalog) viewerTexts(ctx context.Context, translations *tmdb.Translations) []core.TitleText {
	if translations == nil {
		return nil
	}
	var out []core.TitleText
	for _, language := range c.viewerLanguages(ctx) {
		out = append(out, translatedText(translations, language))
	}
	return out
}

type titleTextRow struct {
	key core.RatingKey
	core.TitleText
}

func titleTextRows(titles []core.Title) []titleTextRow {
	var rows []titleTextRow
	for _, t := range titles {
		for _, text := range t.Texts {
			rows = append(rows, titleTextRow{t.Key, text})
		}
	}
	return rows
}

// syncedTitleTexts is what a sync stores of the text it brought. A sync
// touches every title of the catalogue, so it adds a row only for a title
// that is browsable (catalog_titles.browsable, read after the sync's own
// write of the title), and only one with text in it. A row that is already
// there is kept up to date whatever it holds. The rows without text, which
// say that TMDB has no translation, come from the fill and the queue: they
// are the ones that would ask again.
func syncedTitleTexts(ctx context.Context, tx *sql.Tx, rows []titleTextRow) ([]titleTextRow, error) {
	var keys []any
	seen := map[core.RatingKey]bool{}
	languages := map[string]bool{}
	for _, row := range rows {
		languages[row.Language] = true
		if !seen[row.key] {
			seen[row.key] = true
			keys = append(keys, int64(row.key))
		}
	}
	browsable := map[core.RatingKey]bool{}
	stored := map[string]map[core.RatingKey]bool{}
	for part := range slices.Chunk(keys, 400) {
		found, err := queryKeys(ctx, tx, `SELECT key FROM catalog_titles WHERE browsable=1 AND key IN (`+marks(len(part))+`)`, part...)
		if err != nil {
			return nil, err
		}
		for _, key := range found {
			browsable[key] = true
		}
		for language := range languages {
			found, err := queryKeys(ctx, tx, `SELECT key FROM title_text WHERE language=? AND key IN (`+marks(len(part))+`)`, append([]any{language}, part...)...)
			if err != nil {
				return nil, err
			}
			if stored[language] == nil {
				stored[language] = map[core.RatingKey]bool{}
			}
			for _, key := range found {
				stored[language][key] = true
			}
		}
	}
	var kept []titleTextRow
	for _, row := range rows {
		empty := row.Title == "" && row.Summary == "" && row.Tagline == ""
		if stored[row.Language][row.key] || (browsable[row.key] && !empty) {
			kept = append(kept, row)
		}
	}
	return kept, nil
}

// titleTextBatch keeps one statement well under every driver's parameter cap.
const titleTextBatch = 100

// titleTextWrite says what a write changed: any text, and the name of a film
// or show, which search reads.
type titleTextWrite struct{ text, names bool }

// writeTitleTexts stores rows inside the caller's transaction and reports
// what changed.
func writeTitleTexts(ctx context.Context, tx *sql.Tx, rows []titleTextRow, now int64) (titleTextWrite, error) {
	// The last row of a key wins, and keys lock in one order on PostgreSQL.
	seen := map[string]map[core.RatingKey]bool{}
	unique := make([]titleTextRow, 0, len(rows))
	for _, row := range slices.Backward(rows) {
		if seen[row.Language] == nil {
			seen[row.Language] = map[core.RatingKey]bool{}
		}
		if !seen[row.Language][row.key] {
			seen[row.Language][row.key] = true
			unique = append(unique, row)
		}
	}
	slices.SortFunc(unique, func(a, b titleTextRow) int {
		if a.Language != b.Language {
			return strings.Compare(a.Language, b.Language)
		}
		return int(min(max(a.key-b.key, -1), 1))
	})
	var wrote titleTextWrite
	for part := range slices.Chunk(unique, titleTextBatch) {
		if !wrote.names {
			var err error
			if wrote.names, err = titleNamesChange(ctx, tx, part); err != nil {
				return titleTextWrite{}, err
			}
		}
		args := make([]any, 0, len(part)*6)
		for _, row := range part {
			args = append(args, row.Language, int64(row.key), row.Title, row.Summary, row.Tagline, int64(0))
		}
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?),", len(part)), ",")
		result, err := tx.ExecContext(ctx, `INSERT INTO title_text(language,key,title,summary,tagline,checked_at) VALUES `+values+`
			ON CONFLICT(language,key) DO UPDATE SET title=excluded.title,summary=excluded.summary,tagline=excluded.tagline
			WHERE title_text.title<>excluded.title OR title_text.summary<>excluded.summary OR title_text.tagline<>excluded.tagline`, args...)
		if err != nil {
			return titleTextWrite{}, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return titleTextWrite{}, err
		}
		wrote.text = wrote.text || n > 0
		for language, keys := range groupKeys(part) {
			args := append([]any{now, language}, keys...)
			if _, err := tx.ExecContext(ctx, `UPDATE title_text SET checked_at=? WHERE language=? AND key IN (`+marks(len(keys))+`)`, args...); err != nil {
				return titleTextWrite{}, err
			}
		}
	}
	return wrote, nil
}

// titleNamesChange reports whether rows would change the stored name of a
// film or show: the names search is asked for. It reads them before the
// write, one statement a language.
func titleNamesChange(ctx context.Context, tx *sql.Tx, rows []titleTextRow) (bool, error) {
	names := map[string]map[core.RatingKey]string{}
	for _, row := range rows {
		if kind := row.key.Kind(); kind != core.KindMovie && kind != core.KindShow {
			continue
		}
		if names[row.Language] == nil {
			names[row.Language] = map[core.RatingKey]string{}
		}
		names[row.Language][row.key] = row.Title
	}
	changed := false
	for language, wanted := range names {
		args := make([]any, 0, len(wanted)+1)
		args = append(args, language)
		for key := range wanted {
			args = append(args, int64(key))
		}
		stored, err := tx.QueryContext(ctx, `SELECT key,title FROM title_text WHERE language=? AND key IN (`+marks(len(wanted))+`)`, args...)
		if err != nil {
			return false, err
		}
		for stored.Next() {
			var key int64
			var name string
			if err := stored.Scan(&key, &name); err != nil {
				stored.Close()
				return false, err
			}
			changed = changed || wanted[core.RatingKey(key)] != name
			delete(wanted, core.RatingKey(key))
		}
		err = stored.Err()
		stored.Close()
		if err != nil {
			return false, err
		}
		// What is left is new. A new row without a name changes nothing a
		// search could find.
		for _, name := range wanted {
			changed = changed || name != ""
		}
		if changed {
			return true, nil
		}
	}
	return false, nil
}

func groupKeys(rows []titleTextRow) map[string][]any {
	out := map[string][]any{}
	for _, row := range rows {
		out[row.Language] = append(out[row.Language], int64(row.key))
	}
	return out
}

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

type storedTitleText struct {
	core.TitleText
	checked int64
}

// titleTexts reads one language for many keys: one statement per 400 keys,
// through the reader the other page reads use, not the writer's pool. A
// field the owner edited is left out, so the owner's wording stands for
// every viewer.
func (c *Catalog) titleTexts(ctx context.Context, language string, keys []core.RatingKey) (map[core.RatingKey]storedTitleText, error) {
	out := make(map[core.RatingKey]storedTitleText, len(keys))
	for part := range slices.Chunk(keys, 400) {
		args := make([]any, 0, len(part)+1)
		args = append(args, language)
		for _, key := range part {
			args = append(args, int64(key))
		}
		column := func(name string) string {
			return `CASE WHEN EXISTS (SELECT 1 FROM catalog_title_overrides o WHERE o.key=x.key AND o.field='` + name + `') THEN '' ELSE x.` + name + ` END`
		}
		err := func() error {
			rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `SELECT x.key,`+column("title")+`,`+column("summary")+`,`+column("tagline")+`,x.checked_at
				FROM title_text x WHERE x.language=? AND x.key IN (`+marks(len(part))+`)`, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var key int64
				text := storedTitleText{TitleText: core.TitleText{Language: language}}
				if err := rows.Scan(&key, &text.Title, &text.Summary, &text.Tagline, &text.checked); err != nil {
					return err
				}
				out[core.RatingKey(key)] = text
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// LocalizeTitles returns titles with their name, description and tagline in
// language, and the names of the series and season an episode belongs to.
// Anything without a translation keeps the server's text and is queued for a
// background fetch. The sort name and the original title never change. The
// input is not modified.
func (c *Catalog) LocalizeTitles(ctx context.Context, language string, titles []core.Title) []core.Title {
	if c == nil || language == "" || len(titles) == 0 {
		return titles
	}
	var keys []core.RatingKey
	seen := map[core.RatingKey]bool{}
	want := func(key core.RatingKey) {
		if hasTitleText(key) && !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	for _, t := range titles {
		want(t.Key)
		want(titleTextShow(t))
		want(titleTextSeason(t))
	}
	if len(keys) == 0 {
		return titles
	}
	texts, err := c.titleTexts(ctx, language, keys)
	if err != nil {
		c.log.Debug("catalog: viewer language text", "language", language, "err", err)
		return titles
	}
	c.queueTitleTexts(language, keys, texts)
	if len(texts) == 0 {
		return titles
	}
	out := slices.Clone(titles)
	for i := range out {
		t := &out[i]
		if t.SortTitle == "" {
			t.SortTitle = t.Title
		}
		if text, ok := texts[t.Key]; ok {
			if t.Type == core.TypeSeason || t.Type == core.TypeEpisode {
				t.Title = translatedPart(t.Title, text.Title)
			} else if text.Title != "" {
				t.Title = text.Title
			}
			if text.Summary != "" {
				t.Summary, t.SummaryLanguage = text.Summary, tmdb.MetadataLanguage(language)
			}
			if text.Tagline != "" {
				t.Tagline, t.TaglineLanguage = text.Tagline, tmdb.MetadataLanguage(language)
			}
		}
		if t.Type != core.TypeSeason && t.Type != core.TypeEpisode {
			continue
		}
		if text, ok := texts[titleTextShow(*t)]; ok && text.Title != "" {
			t.ShowTitle = text.Title
		}
		if text, ok := texts[titleTextSeason(*t)]; ok {
			t.SeasonTitle = translatedPart(t.SeasonTitle, text.Title)
		}
	}
	return out
}

// hasTitleText reports the keys TMDB text can belong to.
func hasTitleText(key core.RatingKey) bool {
	if key == 0 || key.Allocated() || key.IsPluginKey() || key.TMDB() <= 0 {
		return false
	}
	switch key.Kind() {
	case core.KindMovie, core.KindShow, core.KindSeason, core.KindEpisode:
		return true
	}
	return false
}

func titleTextShow(t core.Title) core.RatingKey {
	if t.Type != core.TypeSeason && t.Type != core.TypeEpisode {
		return 0
	}
	if t.ShowKey != 0 {
		return t.ShowKey
	}
	if hasTitleText(t.Key) {
		return core.ShowKey(t.Key.TMDB())
	}
	return 0
}

func titleTextSeason(t core.Title) core.RatingKey {
	switch {
	case t.Type == core.TypeSeason:
		return t.Key
	case t.Type == core.TypeEpisode && hasTitleText(t.Key):
		return core.SeasonKey(t.Key.TMDB(), t.Key.Season())
	}
	return 0
}

// translatedPart names a season or episode, and keeps a real name over a
// numbered one. For a season or episode nobody translated, TMDB answers with a
// generated name ("Odcinek 5"), which would hide the name the server has.
func translatedPart(stored, translated string) string {
	if translated == "" || (numberedName(translated) && stored != "" && !numberedName(stored)) {
		return stored
	}
	return translated
}

// numberedName reports a name that is one number and at most one word:
// "Episode 5", "Sezon 1", "第 5 話".
func numberedName(name string) bool {
	numbers := strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsDigit(r) })
	words := strings.FieldsFunc(name, func(r rune) bool { return unicode.IsDigit(r) || unicode.IsSpace(r) || r == '.' })
	if len(numbers) != 1 {
		return false
	}
	// Chinese and Japanese put the number between two characters.
	if len(words) == 2 {
		return len([]rune(words[0])) == 1 && len([]rune(words[1])) == 1
	}
	return len(words) <= 1
}
