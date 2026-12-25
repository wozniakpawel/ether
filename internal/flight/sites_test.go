package flight

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Only inspect channel gates in the packages on Keep's search path.
// Raw singleflight fields require an explicit decision everywhere.
func TestKeepWaitSites(t *testing.T) {
	data, err := os.ReadFile("testdata/keep_sites.txt")
	if err != nil {
		t.Fatal(err)
	}
	registered := map[string]bool{}
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] == "#" {
			continue
		}
		if len(fields) < 3 || registered[fields[0]] {
			t.Fatal(line)
		}
		registered[fields[0]] = true
	}
	root := "../.."
	scope := map[string]bool{}
	for _, name := range strings.Fields("resolver newznab debrid cardigann stremio animemap tmdb tvdb livetv catalog plugins/adapters plugins/catalogue") {
		scope["internal/"+name] = true
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		dir, _ := filepath.Rel(root, filepath.Dir(path))
		scoped := scope[filepath.ToSlash(dir)]
		if !scoped && !bytes.Contains(src, []byte("sync/singleflight")) {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		aliases := map[string]bool{}
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, "\"") == "golang.org/x/sync/singleflight" {
				name := "singleflight"
				if imp.Name != nil {
					name = imp.Name.Name
				}
				aliases[name] = true
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			spec, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			st, ok := spec.Type.(*ast.StructType)
			if !ok {
				return true
			}
			for _, field := range st.Fields.List {
				typ := field.Type
				if ptr, ok := typ.(*ast.StarExpr); ok {
					typ = ptr.X
				}
				if m, ok := typ.(*ast.MapType); ok && scoped {
					typ = m.Value
				}
				raw := false
				if sel, ok := typ.(*ast.SelectorExpr); ok {
					if id, ok := sel.X.(*ast.Ident); ok {
						raw = aliases[id.Name] && sel.Sel.Name == "Group"
					}
				}
				ch, channel := typ.(*ast.ChanType)
				if !raw {
					if !scoped || !channel {
						continue
					}
					empty, ok := ch.Value.(*ast.StructType)
					if !ok || len(empty.Fields.List) != 0 {
						continue
					}
				}
				names := field.Names
				if len(names) == 0 {
					names = []*ast.Ident{ast.NewIdent("Group")}
				}
				for _, name := range names {
					key := f.Name.Name + "." + spec.Name.Name + "." + name.Name
					if !registered[key] {
						t.Errorf("unclassified %s", key)
					}
					delete(registered, key)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for key := range registered {
		t.Errorf("stale %s", key)
	}
}

// These selects keep the registry's catalogue and Live TV decisions true.
// Each set of cases must belong to one select so an unrelated cancellation
// or default elsewhere in the function cannot satisfy the check.
func TestKeepWaitSiteCancellation(t *testing.T) {
	for _, check := range []struct {
		file, function string
		cases          []string
	}{
		{"catalog/write_generation.go", "Add", []string{"g.folds <- struct{}{}", "default"}},
		{"catalog/browse_tally.go", "foldLibraryTalliesLoop", []string{"<-c.writeGen.folds", "<-ctx.Done()", "<-release.C"}},
		{"livetv/app_availability.go", "enqueueLocked", []string{"c.wake <- struct{}{}", "default"}},
		{"livetv/app_availability.go", "runAppAvailabilityChecks", []string{"<-s.appAvailability.wakeAwaited", "<-s.appAvailabilityContext.Done()"}},
		{"livetv/app_availability.go", "WaitForAppAvailability", []string{"<-check.done", "<-ctx.Done()", "<-s.appAvailabilityDone"}},
		{"livetv/auth.go", "loadSourceEntry", []string{"r := <-ch", "<-ctx.Done()"}},
		{"livetv/broadcast_registry.go", "awaitLimit", []string{"<-change.done", "<-wait.Done()"}},
		{"livetv/broadcast_quality.go", "watchPicture", []string{"<-change.done", "<-ctx.Done()"}},
	} {
		t.Run(check.function, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "../"+check.file, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if ok && fn.Name.Name == check.function && hasSelectCases(t, fset, fn.Body, check.cases) {
					return
				}
			}
			t.Errorf("%s must select on %q together", check.file, check.cases)
		})
	}
}

func hasSelectCases(t *testing.T, fset *token.FileSet, body *ast.BlockStmt, want []string) bool {
	t.Helper()
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		stmt, ok := n.(*ast.SelectStmt)
		if found || !ok {
			return !found
		}
		cases := make(map[string]bool, len(stmt.Body.List))
		for _, item := range stmt.Body.List {
			clause := item.(*ast.CommClause)
			if clause.Comm == nil {
				cases["default"] = true
				continue
			}
			var formatted bytes.Buffer
			if err := format.Node(&formatted, fset, clause.Comm); err != nil {
				t.Fatal(err)
			}
			cases[formatted.String()] = true
		}
		for _, required := range want {
			if !cases[required] {
				return true
			}
		}
		found = true
		return false
	})
	return found
}

// The paths that carry decisions even without an explicit wait field.
// Keep the trace tied to real declarations as the implementation moves.
func TestKeepSearchPaths(t *testing.T) {
	data, err := os.ReadFile("testdata/keep_paths.txt")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] == "#" {
			continue
		}
		file, name, ok := strings.Cut(fields[0], ":")
		if !ok || len(fields) < 4 || seen[fields[0]] {
			t.Fatal(line)
		}
		seen[fields[0]] = true
		f, err := parser.ParseFile(token.NewFileSet(), "../"+file+".go", nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == name {
				found = true
				checkSearchContract(t, fn, fields[1])
				break
			}
		}
		if !found {
			t.Errorf("stale path %s", fields[0])
		}
	}
	if len(seen) != len(searchContracts) {
		t.Error("incomplete treatment registry")
	}
}

// The first word is the approved treatment. Check its implementation
// markers too, so a surviving declaration alone cannot satisfy the trace.
var searchContracts = map[string]string{
	"numberedRequest":             "cached episodeNumbering cachedOnly NoteKeepEvidenceGap",
	"ReleasePreference":           "cached QueryRowContext",
	"SearchNumbering":             "cached group cachedOnly",
	"LookupCached":                "cached canonical lookup !fetch",
	"ReleaseEpisodeLayout":        "cached readEpisodeLayout canonicalReleaseEpisodeLayout",
	"libraryCandidates":           "cached Search bypass NotePrivate",
	"rankingSession":              "lane NewResolve",
	"verifiedReleases":            "shared verifiedAmong",
	"verifiedAmongAt":             "shared verificationEpoch NoteKeepEvidenceGap",
	"subtitleVerdicts":            "shared subMiss NoteKeepEvidenceGap",
	"seriesYearConflict":          "lane KeepWork SearchTVByYear",
	"SearchAll":                   "outside searchWithOpts",
	"hydrateSlice":                "outside hydrateTitleFacts",
	"FillPosters":                 "outside TMDBConfigured",
	"SeriesNamesake":              "cached QueryContext !SearchAll",
	"movieTitleCheck":             "cached movieTitleConflict KeepWork NoteKeepEvidenceGap",
	"prepareTitleIDVerifications": "lane verifyTitleIDs NoteKeepEvidenceGap",
	"LookupCour":                  "lane load lookupCour",
	"seaDexForRank":               "lane KeepWork enqueueSeaDexJob NoteKeepEvidenceGap",
	"LookupSpecial":               "cached KeepWork NoteSearchIncomplete",
	"RankBatch":                   "lane KeepWork hotFor",
	"CondMatch":                   "lane KeepWork hotFor",
	"CallDetailed":                "lane KeepWork keepSvc",
	"callOnce":                    "lane KeepWork recordFailure",
	"Call":                        "outside KeepWork ErrSourceUnavailable",
}

func checkSearchContract(t *testing.T, fn *ast.FuncDecl, treatment string) {
	t.Helper()
	terms := strings.Fields(searchContracts[fn.Name.Name])
	if len(terms) == 0 || terms[0] != treatment {
		t.Errorf("unexpected treatment %s for %s", treatment, fn.Name)
		return
	}
	ids := map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			ids[id.Name] = true
		}
		return true
	})
	for _, term := range terms[1:] {
		name, forbidden := strings.CutPrefix(term, "!")
		if ids[name] == forbidden {
			t.Errorf("%s %s lost guard %s", treatment, fn.Name, term)
		}
	}
}
