package encguard

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every program that Ether starts on Linux goes through Guard or Start, or it
// gets the films that are open. These don't: macOS and Windows only, tools of
// developers, and what Start is called with.
var unguarded = map[string]string{
	"internal/encguard/":                      "the guardian itself",
	"internal/mediaproc/command.go":           "Start",
	"internal/transcode/runner.go":            "Start",
	"internal/disc/bdj/sandbox_nonwindows.go": "Guard before its Start, once it is complete",
	"internal/app/port_holder.go":             "Windows and macOS",
	"internal/service/restart_windows.go":     "Windows",
	"internal/plugins/kit/testrunner.go":      "a tool of plugin authors",
	"internal/app/testdata/":                  "a tool",
}

func TestEveryProgramStartIsGuarded(t *testing.T) {
	start := regexp.MustCompile(`exec\.Command(Context)?\(|os\.StartProcess\(|syscall\.ForkExec\(`)
	found := 0
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		name := "internal/" + strings.TrimPrefix(filepath.ToSlash(path), "../")
		for prefix := range unguarded {
			if strings.HasPrefix(name, prefix) {
				return nil
			}
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(source), "\n") {
			if !start.MatchString(line) || strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			found++
			if !strings.Contains(line, "encguard.Guard(") && !strings.Contains(line, ".exe\"") && !strings.Contains(line, "\"/usr/sbin/") {
				t.Errorf("%s:%d starts a program without encguard.Guard:\n%s", name, i+1, line)
			}
		}
		return nil
	})
	if err != nil || found < 15 {
		t.Fatalf("%d starts found, %v", found, err)
	}
}
