//go:build unix

package transcode

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// A guardian launch runs only the guardian's own package initialization:
// the rest of Ether (internal/core and everything that imports it) never
// initializes in the helper process. The launch is real (this test binary
// re-executed as the guardian, owning /bin/true), traced with inittrace.
func TestGuardianLaunchSkipsEtherInit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	encoder, err := exec.LookPath("true")
	if err != nil {
		t.Skip("true not installed")
	}
	cmd := exec.Command(exe, guardianArg, encoder)
	cmd.Env = append(os.Environ(), guardianEnv+"=1", "GODEBUG=inittrace=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// The control pipe stays open for the whole launch, so the guardian
	// runs the encoder to its end instead of stopping it.
	control, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("guardian launch failed: %v\n%s", err, stderr.String())
	}
	// A guardian that ran the encoder sends its 8-byte PID first; /bin/true
	// writes nothing after it.
	if b := stdout.Bytes(); len(b) != 8 || binary.BigEndian.Uint64(b) == 0 {
		t.Fatalf("guardian stdout %x, want an 8-byte encoder PID handshake", b)
	}
	var inits []string
	for _, line := range strings.Split(stderr.String(), "\n") {
		if f := strings.Fields(line); len(f) > 1 && f[0] == "init" {
			inits = append(inits, f[1])
		}
	}
	if len(inits) == 0 {
		t.Fatalf("no init trace from the guardian launch: %q", stderr.String())
	}
	for _, pkg := range inits {
		if pkg == "github.com/braedonsaunders/ether/internal/core" || pkg == "github.com/braedonsaunders/ether/internal/transcode" {
			t.Fatalf("%s initialized in the guardian process (%d packages initialized)", pkg, len(inits))
		}
	}
	t.Logf("guardian launch initialized %d packages", len(inits))
}

// A hardware test that was killed gave no answer; one that ended by itself did.
func TestKilledCommandEndedWithoutAnswer(t *testing.T) {
	for script, want := range map[string]bool{"kill -KILL $$": true, "exit 1": false} {
		err := ExecRunner{}.Run(t.Context(), Command{Path: "/bin/sh", Args: []string{"-c", script}})
		if err == nil || endedWithoutAnswer(t.Context(), err) != want {
			t.Errorf("%q ended with %v", script, err)
		}
	}
}
