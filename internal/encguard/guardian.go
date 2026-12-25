// Package encguard is the encoder guardian: the Ether executable started in
// a minimal internal mode that owns exactly one ffmpeg or ffprobe process.
// A dedicated stdin pipe is owned only by Ether: EOF (including an abrupt
// Ether exit) kills the encoder's process tree. This works on platforms
// without Linux Pdeathsig. The encoder never inherits the control pipe.
//
// The guardian runs from this package's init. Go initializes packages in
// dependency order, taking the first ready package by import path, so a
// package importing only standard packages on Unix (plus
// golang.org/x/sys/windows on Windows) runs before most of Ether's packages
// and the libraries they pull in: a launch initialized about 330 packages
// when the guardian lived in internal/transcode, and about 170 from here on
// Linux. Keep this package's imports to those; anything else from Ether or a
// third-party module would put the guardian behind more of them again.
package encguard

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"
)

// Env, Arg and PriorityEnv form the private guardian protocol between
// internal/transcode's runner and this package.
const (
	Env = "ETHER_INTERNAL_ENCODER_GUARDIAN"
	Arg = "--ether-internal-encoder-guardian"
	// PriorityEnv=background lowers the encoder below live outputs;
	// PriorityEnv=preview lowers it further.
	PriorityEnv = "ETHER_INTERNAL_ENCODER_PRIORITY"

	plainArg = "--ether-internal-without-films"
)

// waitDelay bounds how long encoder output is forwarded after it exits.
const waitDelay = 4 * time.Second

func init() {
	if os.Getenv(Env) != "1" || len(os.Args) < 3 {
		forgetFilms()
		return
	}
	switch os.Args[1] {
	case Arg:
		status := dropInherited()
		finish(status, run(os.Args[2], os.Args[2:]))
	case plainArg:
		status := dropInherited()
		finish(status, runPlain(os.Args[2], os.Args[2:]))
	}
}

// run starts argv (argv[0] == path) and returns the guardian's exit code.
func run(path string, argv []string) int {
	_ = os.Unsetenv(Env)
	// Linux ties the encoder's parent-death signal to its spawning OS
	// thread. Keep that thread alive for this guardian's entire lifetime;
	// a Go scheduler thread retiring must not kill a healthy encoder.
	// The caller always exits the process, so it never unlocks.
	runtime.LockOSThread()
	switch os.Getenv(PriorityEnv) {
	case "preview":
		lowerPreviewPriority()
	case "background":
		// Set on this locked thread before the fork: the encoder and every
		// thread it creates inherit it.
		lowerEncoderPriority()
	}
	_ = os.Unsetenv(PriorityEnv)
	cmd := exec.Command(path, argv[1:]...)
	ready := make(chan struct{})
	cmd.Stdout, cmd.Stderr = &guardianOutput{ready: ready}, os.Stderr
	cmd.WaitDelay = waitDelay
	cmd.SysProcAttr = encoderAttr()
	if err := cmd.Start(); err != nil {
		return 127
	}
	flushOutput := sync.OnceFunc(func() { close(ready) })
	wait := sync.OnceValue(cmd.Wait)
	var cleanup func()
	stop := sync.OnceFunc(func() {
		if cleanup == nil {
			// Job ownership was never established on Windows.
			_ = cmd.Process.Kill()
			return
		}
		Stop(cmd.Process)
		cleanup()
	})
	defer func() {
		flushOutput()
		stop()
		_ = wait()
	}()

	cleanup, err := Own(cmd.Process)
	if err != nil {
		return 127
	}
	pid := uint64(cmd.Process.Pid)
	handshake := [8]byte{byte(pid >> 56), byte(pid >> 48), byte(pid >> 40), byte(pid >> 32), byte(pid >> 24), byte(pid >> 16), byte(pid >> 8), byte(pid)}
	if _, err := os.Stdout.Write(handshake[:]); err != nil {
		return 127
	}
	flushOutput()
	lost := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); close(lost) }()
	done := make(chan error, 1)
	go func() { done <- wait() }()
	var exitErr error
	select {
	case exitErr = <-done:
	case <-lost:
		stop()
		exitErr = <-done
	}
	if exit, ok := errors.AsType[*exec.ExitError](exitErr); ok && !exit.Exited() {
		return 128 // ended by a signal, as shells report it
	}
	if exitErr != nil {
		return 1
	}
	return 0
}

// os/exec copies encoder stdout only after the PID handshake has been sent.
type guardianOutput struct{ ready <-chan struct{} }

func (w *guardianOutput) Write(p []byte) (int, error) { <-w.ready; return os.Stdout.Write(p) }
