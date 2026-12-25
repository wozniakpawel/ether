// Command testshards fails when a test of a package the Go job splits by
// -run and -skip patterns runs in none of its shards.
//
// It reads scripts/ci/go-test-shards.txt and the Go job's matrix in
// .github/workflows/ci.yml, from the repository root:
//
//	go run ./scripts/ci/testshards
//
// For each operating system and each package a line of the table names with
// a pattern, it lists the package's tests, fuzz targets and examples that go
// test runs, from the test files go list selects for that system (with the
// race build tag on linux, where the shards use -race). Each one must be
// selected whole by at least one line: its -run pattern selects the test
// without naming subtests, and its -skip pattern does not skip the test
// itself. A line that skips some subtests must have another line that runs
// them. It also fails when a line selects no test at all, or names a shard
// the matrix does not run.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	tablePath    = "scripts/ci/go-test-shards.txt"
	workflowPath = ".github/workflows/ci.yml"
)

// runners maps an os of the table to the runner label of the matrix.
var runners = map[string]string{"linux": "ubuntu-latest", "windows": "windows-latest", "darwin": "macos-latest"}

// pattern is one -run or -skip pattern, split into its slash-separated
// elements as go test splits it.
type pattern struct {
	text  string
	elems []*regexp.Regexp
}

func (p *pattern) set() bool { return p != nil }

// top reports whether the first element matches a top-level test name.
func (p *pattern) top(name string) bool { return p.elems[0].MatchString(name) }

type line struct {
	number      int
	os, shard   string
	custom      bool
	noRace      bool
	packages    []string
	run, skip   *pattern
	importPaths []string
}

func (l *line) String() string {
	return fmt.Sprintf("%s:%d (%s %s)", tablePath, l.number, l.os, l.shard)
}

// whole reports whether the line runs name and every one of its subtests.
func (l *line) whole(name string) bool {
	if l.run.set() && (len(l.run.elems) > 1 || !l.run.top(name)) {
		return false
	}
	return !l.skip.set() || len(l.skip.elems) > 1 || !l.skip.top(name)
}

// partial reports whether the line runs name but skips some of its subtests.
func (l *line) partial(name string) bool {
	return l.whole(name) && l.skip.set() && len(l.skip.elems) > 1 && l.skip.top(name)
}

// some reports whether the line runs only some subtests of name.
func (l *line) some(name string) bool {
	return l.run.set() && len(l.run.elems) > 1 && l.run.top(name) && (!l.skip.set() || len(l.skip.elems) > 1 || !l.skip.top(name))
}

func main() {
	if err := check(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func check() error {
	lines, err := readTable(tablePath)
	if err != nil {
		return err
	}
	var problems []string
	workflow, err := os.ReadFile(workflowPath)
	if err != nil {
		return err
	}
	if err := checkLimits(string(workflow)); err != nil {
		return err
	}
	matrix, err := readMatrix(workflowPath)
	if err != nil {
		return err
	}
	for _, l := range lines {
		if !matrix[l.os+"/"+l.shard] {
			problems = append(problems, fmt.Sprintf("%s: the Go job's matrix has no %s / %s entry, so the shard never runs", l, runners[l.os], l.shard))
		}
	}

	byOS := map[string][]*line{}
	for _, l := range lines {
		byOS[l.os] = append(byOS[l.os], l)
	}
	selects := map[*line]int{}
	checked := 0
	for _, osName := range sortedKeys(byOS) {
		osLines := byOS[osName]
		for _, l := range osLines {
			if l.importPaths, err = importPaths(osName, l.packages); err != nil {
				return fmt.Errorf("%s: %w", l, err)
			}
		}
		// The packages a line splits by a pattern; a package only ever run
		// whole needs no check.
		split := map[string]bool{}
		for _, l := range osLines {
			if l.run.set() || l.skip.set() {
				for _, p := range l.importPaths {
					split[p] = true
				}
			}
		}
		for _, pkg := range sortedKeys(split) {
			tests, err := listTests(osName, pkg)
			if err != nil {
				return err
			}
			var inPackage []*line
			for _, l := range osLines {
				if slices.Contains(l.importPaths, pkg) {
					inPackage = append(inPackage, l)
				}
			}
			for _, name := range tests {
				checked++
				var whole, some []string
				partial := false
				for _, l := range inPackage {
					switch {
					case l.whole(name):
						whole = append(whole, l.shard)
						partial = partial || l.partial(name)
						selects[l]++
					case l.some(name):
						some = append(some, l.shard)
						selects[l]++
					}
				}
				switch {
				case len(whole) == 0:
					problems = append(problems, fmt.Sprintf("%s %s.%s runs in no shard", osName, pkg, name))
				case partial && len(some) == 0:
					problems = append(problems, fmt.Sprintf("%s %s.%s: shard %s skips some of its subtests and no shard runs them", osName, pkg, name, strings.Join(whole, ", ")))
				case len(whole) > 1:
					fmt.Printf("::warning::%s %s.%s runs whole in %d shards: %s\n", osName, pkg, name, len(whole), strings.Join(whole, ", "))
				}
			}
		}
	}
	for _, l := range lines {
		if (l.run.set() || l.skip.set()) && selects[l] == 0 {
			problems = append(problems, fmt.Sprintf("%s: -run %q -skip %q selects no test", l, patternText(l.run), patternText(l.skip)))
		}
	}
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Printf("::error::%s\n", p)
		}
		return fmt.Errorf("%d problems with the test shards in %s", len(problems), tablePath)
	}
	fmt.Printf("Every one of %d tests of the split packages runs in a shard of %s.\n", checked, tablePath)
	return nil
}

func patternText(p *pattern) string {
	if !p.set() {
		return ""
	}
	return p.text
}

// checkLimits fails when a go test command of the workflow has a time limit of its
// own, or none, which is Go's ten minutes. A limit near the normal time of a part
// fails on a slow runner; GO_TEST_LIMIT is the one for all, against hanging.
func checkLimits(workflow string) error {
	number := 0
	for text := range strings.Lines(workflow) {
		number++
		text = strings.TrimSpace(text)
		if strings.Contains(text, " go test ") && !strings.HasPrefix(text, "#") && !strings.Contains(text, `-timeout "$GO_TEST_LIMIT"`) {
			return fmt.Errorf("%s:%d: a go test needs -timeout \"$GO_TEST_LIMIT\", the one limit for all: %s", workflowPath, number, text)
		}
	}
	return nil
}

func readTable(path string) ([]*line, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var lines []*line
	scanner := bufio.NewScanner(f)
	for number := 1; scanner.Scan(); number++ {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		noRace := len(fields) == 6 && fields[0] == "linux" && fields[5] == "no-race"
		custom := len(fields) == 6 && fields[5] == "custom"
		if len(fields) != 5 && !noRace && !custom {
			return nil, fmt.Errorf("%s:%d: expected five fields (os shard packages run skip) and an optional flag, custom or on Linux no-race", path, number)
		}
		l := &line{number: number, os: fields[0], shard: fields[1], custom: custom, noRace: noRace, packages: strings.Split(fields[2], ",")}
		if _, ok := runners[l.os]; !ok {
			return nil, fmt.Errorf("%s:%d: unknown os %q", path, number, l.os)
		}
		if l.run, err = parsePattern(fields[3]); err != nil {
			return nil, fmt.Errorf("%s:%d: -run: %w", path, number, err)
		}
		if l.skip, err = parsePattern(fields[4]); err != nil {
			return nil, fmt.Errorf("%s:%d: -skip: %w", path, number, err)
		}
		lines = append(lines, l)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("%s lists no shards", path)
	}
	return lines, nil
}

func parsePattern(text string) (*pattern, error) {
	if text == "-" {
		return nil, nil
	}
	p := &pattern{text: text}
	for _, elem := range splitRegexp(text) {
		re, err := regexp.Compile(elem)
		if err != nil {
			return nil, err
		}
		p.elems = append(p.elems, re)
	}
	return p, nil
}

// splitRegexp splits a -run or -skip pattern at the slashes outside
// brackets and parentheses, as the testing package does.
func splitRegexp(s string) []string {
	var a []string
	cs, cp := 0, 0
	for i := 0; i < len(s); {
		switch s[i] {
		case '[':
			cs++
		case ']':
			if cs--; cs < 0 {
				cs = 0
			}
		case '(':
			if cs == 0 {
				cp++
			}
		case ')':
			if cs == 0 {
				cp--
			}
		case '\\':
			i++
		case '/':
			if cs == 0 && cp == 0 {
				a = append(a, s[:i])
				s = s[i+1:]
				i = 0
				continue
			}
		}
		i++
	}
	return append(a, s)
}

// readMatrix returns the os/shard pairs of the Go job's matrix.
func readMatrix(path string) (map[string]bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	osOf := map[string]string{}
	for osName, runner := range runners {
		osOf[runner] = osName
	}
	pairs := map[string]bool{}
	inJob, runner := false, ""
	for _, text := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(text)
		// A job starts at two spaces of indentation.
		if strings.HasPrefix(text, "  ") && !strings.HasPrefix(text, "   ") && strings.HasSuffix(trimmed, ":") {
			inJob = trimmed == "go:"
			continue
		}
		if !inJob {
			continue
		}
		if value, ok := strings.CutPrefix(trimmed, "- os: "); ok {
			runner = value
		} else if value, ok := strings.CutPrefix(trimmed, "shard: "); ok && runner != "" {
			if osName, ok := osOf[runner]; ok {
				pairs[osName+"/"+value] = true
			}
			runner = ""
		}
	}
	if len(pairs) == 0 {
		return nil, fmt.Errorf("%s: found no matrix entries in the go job", path)
	}
	return pairs, nil
}

// goEnv selects files as the shards' runners do: the race detector needs
// cgo, and the macOS runners are arm64 and test the headless tray build.
func goEnv(osName string) []string {
	switch osName {
	case "linux":
		return append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=1")
	case "darwin":
		return append(os.Environ(), "GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0")
	}
	return append(os.Environ(), "GOOS="+osName, "GOARCH=amd64")
}

func buildTags(osName string) []string {
	if osName == "linux" {
		return []string{"-tags", "race"}
	}
	return nil
}

// importPaths expands package patterns as go test would on osName.
func importPaths(osName string, patterns []string) ([]string, error) {
	args := append([]string{"list"}, buildTags(osName)...)
	args = append(args, patterns...)
	out, err := goCommand(osName, args...)
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

// listTests returns the tests, fuzz targets and examples go test runs in
// pkg on osName; none for a package without test files.
func listTests(osName, pkg string) ([]string, error) {
	args := append([]string{"list"}, buildTags(osName)...)
	args = append(args, "-f", `{{.Dir}}{{range .TestGoFiles}} {{.}}{{end}}{{range .XTestGoFiles}} {{.}}{{end}}`, pkg)
	out, err := goCommand(osName, args...)
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return nil, fmt.Errorf("go list %s: no output", pkg)
	}
	dir := fields[0]
	var names []string
	fset := token.NewFileSet()
	for _, file := range fields[1:] {
		f, err := parser.ParseFile(fset, filepath.Join(dir, file), nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			// TestMain runs the others; it is not a test.
			if name := fn.Name.Name; name != "TestMain" && (isTest(name, "Test") || isTest(name, "Fuzz")) {
				names = append(names, name)
			}
		}
		// Only an example with an output comment runs.
		for _, example := range doc.Examples(f) {
			if example.Output != "" || example.EmptyOutput {
				names = append(names, "Example"+example.Name)
			}
		}
	}
	// A package without tests (a helper package under a split tree such as
	// ./internal/livetv/...) has nothing to place. A line that selects no
	// test at all is still reported.
	slices.Sort(names)
	return slices.Compact(names), nil
}

// isTest reports whether name is a test of the kind prefix names, as the go
// command decides it: the prefix alone, or followed by anything but a
// lower-case letter.
func isTest(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	if len(name) == len(prefix) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(name[len(prefix):])
	return !unicode.IsLower(r)
}

func goCommand(osName string, args ...string) (string, error) {
	cmd := exec.Command("go", args...)
	cmd.Env = goEnv(osName)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", errors.Join(fmt.Errorf("go %s (GOOS=%s): %w", strings.Join(args, " "), osName, err), errors.New(stderr.String()))
	}
	return stdout.String(), nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
