//go:build !windows

package bdj

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/encguard"
)

type launcher struct {
	path string
	args []string
	env  []string
	dir  string
}

var (
	findBwrap  = func() (string, error) { return exec.LookPath("bwrap") }
	probeBwrap = func(path string) error {
		// Exercise the operations used by the real sandbox, rather than merely
		// finding the executable. Docker's default seccomp profile and host
		// AppArmor policies commonly allow exec but reject the user/mount
		// namespaces bwrap needs. The probe is deliberately self-contained.
		return encguard.Guard(exec.Command(path,
			"--unshare-all", "--unshare-user", "--disable-userns",
			"--die-with-parent", "--new-session", "--cap-drop", "ALL",
			"--ro-bind", "/", "/", "--", "/bin/true")).Run()
	}
)

func sandbox(bundle, mode, local, temp string) (launcher, error) {
	switch runtime.GOOS {
	case "linux":
		return linuxSandbox(bundle, mode, local, temp)
	case "darwin":
		const sandboxExec = "/usr/bin/sandbox-exec"
		if _, err := os.Stat(sandboxExec); err != nil {
			return launcher{}, fmt.Errorf("BD-J requires sandbox-exec: %w", err)
		}
		host := filepath.Join(bundle, "ether-bdj-sidecar")
		profile := `(version 1)
(deny default)
(allow process-exec (literal ` + strconv.Quote(host) + `))
(allow sysctl-read)
(allow mach-lookup (global-name "com.apple.system.logger"))
(allow file-read-data file-read-metadata (literal "/"))
(allow file-read* (subpath "/System/Library") (subpath "/usr/lib") (subpath "/private/var/db/dyld")
  (literal "/dev/null") (literal "/dev/random") (literal "/dev/urandom")
  (subpath ` + strconv.Quote(bundle) + `)
  (subpath ` + strconv.Quote(temp) + `))
(allow file-write* (subpath ` + strconv.Quote(temp) + `) (literal "/dev/null"))
(allow file-map-executable (subpath ` + strconv.Quote(bundle) + `) (subpath "/System/Library") (subpath "/usr/lib"))
`
		parents := make(map[string]bool)
		for _, path := range []string{bundle, temp, local} {
			if path == "" {
				continue
			}
			for path = filepath.Dir(path); path != "/" && !parents[path]; path = filepath.Dir(path) {
				parents[path] = true
				profile += "(allow file-read-metadata (literal " + strconv.Quote(path) + "))\n"
			}
		}
		if local != "" {
			profile += "(allow file-read* (subpath " + strconv.Quote(local) + "))\n"
			if filepath.Base(local) == "BDMV" {
				local = filepath.Dir(local)
				profile += "(allow file-read-metadata (literal " + strconv.Quote(local) + "))\n"
			}
		}
		env := make([]string, 0, 9)
		for key, value := range environment(bundle, temp) {
			env = append(env, key+"="+value)
		}
		return launcher{path: sandboxExec, args: []string{"-p", profile, host, mode, local}, env: env, dir: temp}, nil
	default:
		return launcher{}, errors.New("BD-J sandbox unavailable on this OS")
	}
}

func linuxSandbox(bundle, mode, local, temp string) (launcher, error) {
	if bwrap, err := findBwrap(); err == nil && probeBwrap(bwrap) == nil {
		args := []string{
			"--unshare-all", "--unshare-user", "--disable-userns", "--die-with-parent", "--new-session", "--cap-drop", "ALL",
			"--clearenv", "--proc", "/proc", "--dev", "/dev",
			"--size", "67108864", "--tmpfs", "/tmp", "--chdir", "/tmp",
			"--ro-bind", "/usr/lib", "/usr/lib", "--ro-bind-try", "/usr/lib64", "/usr/lib64",
			"--ro-bind-try", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64",
			"--ro-bind-try", "/etc/ld.so.cache", "/etc/ld.so.cache",
			"--ro-bind-try", "/etc/fonts", "/etc/fonts",
			"--ro-bind-try", "/usr/share/fontconfig", "/usr/share/fontconfig",
			"--ro-bind-try", "/usr/share/fonts", "/usr/share/fonts",
			"--ro-bind", bundle, "/runtime",
		}
		for key, value := range environment("/runtime", "/tmp") {
			args = append(args, "--setenv", key, value)
		}
		if local != "" {
			destination := "/disc"
			if filepath.Base(local) == "BDMV" {
				args = append(args, "--dir", destination)
				destination += "/BDMV"
			}
			args = append(args, "--ro-bind", local, destination)
			local = "/disc"
		}
		return launcher{path: bwrap, args: append(args, "--", "/runtime/ether-bdj-sidecar", mode, local)}, nil
	}

	// Landlock is enforced inside the sidecar before libbluray starts its JVM.
	// This preserves the core filesystem boundary without namespaces: only the
	// verified runtime and optional disc are readable, and only this session's
	// private temp directory is writable. The native host also installs its
	// seccomp/no_new_privs policy and rlimits. It exits rather than running if
	// the kernel cannot provide Landlock.
	host := filepath.Join(bundle, "ether-bdj-sidecar")
	env := environment(bundle, temp)
	env["ETHER_BDJ_LANDLOCK"] = "1"
	env["ETHER_BDJ_SANDBOX_BUNDLE"] = bundle
	flat := make([]string, 0, len(env))
	for key, value := range env {
		flat = append(flat, key+"="+value)
	}
	return launcher{path: host, args: []string{mode, local}, env: flat, dir: temp}, nil
}

func (run launcher) start(ctx context.Context, stderr io.Writer) (*os.File, *os.File, func() error, error) {
	cmd := exec.CommandContext(ctx, run.path, run.args...)
	cmd.Env = append([]string{}, run.env...)
	cmd.Dir = run.dir
	cmd.Stderr = stderr
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, nil, nil, err
	}
	encguard.Guard(cmd)
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, nil, nil, err
	}
	return stdin.(*os.File), stdout.(*os.File), cmd.Wait, nil
}

func sandboxReady(bundle string) error {
	for _, member := range []string{
		"ether-bdj-sidecar", "jre/bin/java", "jars/libbluray-j2se-1.3.4.jar",
	} {
		info, err := os.Stat(filepath.Join(bundle, member))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("invalid BD-J bundle member %s", member)
		}
	}
	_, err := sandbox(bundle, "vfs", "", "")
	return err
}
