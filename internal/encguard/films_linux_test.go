//go:build linux

package encguard

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// openFilm opens a file the way a film on FUSE is kept.
func openFilm(t *testing.T) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "film.mkv")
	if err := os.WriteFile(path, []byte("film"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	film := os.NewFile(uintptr(inherited(f.Fd())), path)
	_ = f.Close()
	t.Cleanup(func() { _ = film.Close() })
	return film
}

// guardedList is a guarded program that lists its open files.
func guardedList(t *testing.T) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, Arg, "/bin/ls", "-l", "/proc/self/fd")
	cmd.Env = append(os.Environ(), Env+"=1")
	stdin, err := cmd.StdinPipe() // its end would end the program
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close() })
	return cmd
}

func TestProgramsDontGetFilms(t *testing.T) {
	list := func() *exec.Cmd { return exec.Command("/bin/ls", "-l", "/proc/self/fd") }
	if cmd := list(); Guard(cmd).Path != "/bin/ls" || cmd.Env != nil {
		t.Fatalf("a start without open films changed: %v", cmd)
	}
	openFilm(t)
	if out, err := list().Output(); err != nil || !strings.Contains(string(out), "film.mkv") {
		t.Fatalf("this test needs a film that programs inherit: %v\n%s", err, out)
	}
	for name, cmd := range map[string]*exec.Cmd{"guarded": guardedList(t), "any other": Guard(list())} {
		var out, diagnostics bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diagnostics
		wait, err := Start(t.Context(), cmd)
		if err != nil {
			t.Fatal(name, err)
		}
		// On a slow machine the guardian may still be ending: then there is no state yet.
		if _, err := wait(); err != nil {
			t.Fatalf("%s: %v: %s", name, err, diagnostics.String())
		}
		if got := out.String(); strings.Contains(got, "film.mkv") || !strings.Contains(got, "/proc/") || strings.Count(got, "->") > 4 {
			t.Errorf("%s: a program got these files:\n%s", name, got)
		}
	}
}

// A program behind Guard behaves as it does without it.
func TestGuardKeepsTheProgram(t *testing.T) {
	openFilm(t)
	cmd := Guard(exec.Command("/bin/sh", "-c", `read line; echo "$line $0 $X-${`+Env+`:-none}"; echo oops >&2; exit 3`, "arg"))
	cmd.Stdin = strings.NewReader("hello\n")
	cmd.Env = append(cmd.Env, "X=1")
	var out, diagnostics bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diagnostics
	err := cmd.Run()
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 3 || out.String() != "hello arg 1-none\n" || diagnostics.String() != "oops\n" {
		t.Fatalf("%v, output %q, errors %q", err, out.String(), diagnostics.String())
	}
	// It dies with the process that the caller ends.
	ctx, cancel := context.WithCancel(t.Context())
	cmd = Guard(exec.CommandContext(ctx, "/bin/sh", "-c", "echo $$; exec sleep 60"))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var line [32]byte
	n, _ := stdout.Read(line[:])
	pid, err := strconv.Atoi(strings.TrimSpace(string(line[:n])))
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	_ = cmd.Wait()
	for range 200 {
		if stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err != nil || strings.Contains(string(stat), ") Z ") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the program outlived its guardian")
}

// Films don't pile up, and one that is closed takes nothing with it.
func TestFilmsAreReleased(t *testing.T) {
	before := len(films(lowestFilm()))
	for range 200 {
		film := openFilm(t)
		cmd := Guard(exec.Command("/bin/true"))
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		_ = film.Close()
	}
	if after := len(films(lowestFilm())); after != before || FilmsOpen() != (before != 0) {
		t.Fatalf("%d films open after 200, %d before", after, before)
	}
}

// Give this a film whose read hangs, on a FUSE mount:
//
//	ETHER_HANGING_FILM=/mnt/film.mkv go test ./internal/encguard -run HangingFilm -v
func TestHangingFilmStopsNothing(t *testing.T) {
	path := os.Getenv("ETHER_HANGING_FILM")
	if path == "" {
		t.Skip("ETHER_HANGING_FILM is not set")
	}
	film, err := KeepOpen(os.Open(path))
	if err != nil {
		t.Fatal(err)
	}
	if film.Fd() < uintptr(lowestFilm()) {
		t.Fatalf("the film has number %d; is it on FUSE?", film.Fd())
	}
	read := make(chan time.Duration, 1)
	began := time.Now()
	go func() { var b [1]byte; _, _ = syscall.Pread(int(film.Fd()), b[:], 0); read <- time.Since(began) }()
	time.Sleep(200 * time.Millisecond)
	for name, cmd := range map[string]*exec.Cmd{"guarded": guardedList(t), "any other": Guard(exec.Command("/bin/ls", "-l", "/proc/self/fd"))} {
		start := time.Now()
		var out bytes.Buffer
		cmd.Stdout = &out
		wait, err := Start(t.Context(), cmd)
		if err != nil {
			t.Fatal(name, err)
		}
		started := time.Since(start)
		runtime.GC()
		_, err = wait()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		pause := time.Duration(m.PauseNs[(m.NumGC+255)%256])
		t.Logf("%s: started after %v, collector pause %v, ended after %v, %v", name, started, pause, time.Since(start), err)
		if err != nil || pause > time.Second || time.Since(start) > 3*time.Second || strings.Contains(out.String(), filepath.Base(path)) {
			t.Errorf("%s: held by the film, or got it:\n%s", name, out.String())
		}
	}
	select {
	case took := <-read:
		t.Fatalf("the read came back after %v; this needs one that hangs longer", took)
	default:
	}
}
