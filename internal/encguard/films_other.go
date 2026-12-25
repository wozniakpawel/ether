//go:build !linux

package encguard

import (
	"context"
	"os"
	"os/exec"
)

// Closing a film never holds up the start of a program here. See the Linux
// version.

func KeepOpen(f *os.File, err error) (*os.File, error) { return f, err }
func FilmsOpen() bool                                  { return false }
func Guard(cmd *exec.Cmd) *exec.Cmd                    { return cmd }

func Start(_ context.Context, cmd *exec.Cmd) (wait func() (*os.ProcessState, error), err error) {
	return func() (*os.ProcessState, error) { err := cmd.Wait(); return cmd.ProcessState, err }, cmd.Start()
}

func forgetFilms()                  {}
func dropInherited() *os.File       { return nil }
func finish(_ *os.File, code int)   { os.Exit(code) }
func runPlain(string, []string) int { return 127 }
