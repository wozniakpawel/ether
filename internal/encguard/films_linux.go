package encguard

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// A new program first closes the files that it doesn't inherit. On FUSE (rclone
// and others) closing a file waits for a read of it, and Go starts a program
// with a thread that waits for this and can't be stopped meanwhile. One read
// that hung on an own film therefore stopped the whole server as soon as any
// program was started, until the read came back.
//
// So a film on FUSE is opened to be inherited, which closes nothing, under a
// high number, which the start of a program doesn't use. Every program that is
// started while one is open gets this executable in front of it: it drops the
// films it inherited, on threads of their own, and starts the program without
// them. NFS and SMB don't wait when a file that was only read is closed.

const (
	fuseMagic = 0x65735546
	firstFilm = 4096
	// statusFD is where the guardian reports the end of its program. It can't
	// end itself before a film that it dropped has answered.
	statusFD  = 3
	statusEnv = "ETHER_INTERNAL_ENCODER_STATUS"
	heldAfter = 100 * time.Millisecond
)

// KeepOpen takes the result of opening a file of the owner's.
func KeepOpen(f *os.File, err error) (*os.File, error) {
	if err != nil {
		return f, err
	}
	raw, rawErr := f.SyscallConn()
	if rawErr != nil {
		return f, nil
	}
	film := -1
	_ = raw.Control(func(fd uintptr) {
		var st syscall.Statfs_t
		if syscall.Fstatfs(int(fd), &st) == nil && uint64(st.Type)&0xffffffff == fuseMagic {
			film = inherited(fd)
		}
	})
	if film < 0 {
		return f, nil
	}
	name := f.Name()
	_ = f.Close()
	return os.NewFile(uintptr(film), name), nil
}

// lowestFilm is the number from which films are kept.
var lowestFilm = sync.OnceValue(func() int {
	var limit syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit) != nil {
		return firstFilm
	}
	return int(min(firstFilm, limit.Cur/2))
})

// probeKernel makes package os test the kernel for pidfds now. It does that once,
// when it first starts a program, with a child that ends right away and would
// wait for a film then.
var probeKernel = sync.OnceFunc(func() {
	if p, err := os.FindProcess(os.Getpid()); err == nil {
		_ = p.Release()
	}
})

// inherited copies fd to a film's number, which programs inherit.
func inherited(fd uintptr) int {
	probeKernel()
	film, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_DUPFD, uintptr(lowestFilm()))
	if errno != 0 {
		return -1
	}
	return int(film)
}

// films lists the files from number least on that a program would inherit.
func films(least int) (fds []int) {
	dir, err := os.Open("/proc/self/fd")
	if err != nil {
		return nil
	}
	defer dir.Close()
	names, _ := dir.Readdirnames(-1)
	for _, name := range names {
		fd, err := strconv.Atoi(name)
		if err != nil || fd < least {
			continue
		}
		if flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0); errno == 0 && flags&syscall.FD_CLOEXEC == 0 {
			fds = append(fds, fd)
		}
	}
	return fds
}

// dropFilms closes what this process inherited. A close takes the file away at
// once and then waits for its answer, so each has a thread of its own.
func dropFilms(least int) {
	fds := films(least)
	for _, fd := range fds {
		go func() { _ = syscall.Close(fd) }()
	}
	for _, fd := range fds {
		for range 1000 {
			if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0); errno != 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// FilmsOpen reports whether a program that is started now would inherit films.
func FilmsOpen() bool { return len(films(lowestFilm())) != 0 }

// forgetFilms drops films that Ether itself inherited: a restart replaces the
// program in the same process.
func forgetFilms() { dropFilms(lowestFilm()) }

// dropInherited rids the guardian of films and returns the file to report to.
func dropInherited() *os.File {
	dropFilms(statusFD + 1)
	var st syscall.Stat_t
	if os.Getenv(statusEnv) != "1" || syscall.Fstat(statusFD, &st) != nil {
		return nil
	}
	_ = os.Unsetenv(statusEnv)
	syscall.CloseOnExec(statusFD)
	return os.NewFile(statusFD, "status")
}

// finish ends the guardian. A film that it dropped can hold it back, so it
// closes its output and reports the end first.
func finish(status *os.File, code int) {
	if status != nil {
		_ = os.Stdout.Close()
		_ = os.Stderr.Close()
		_, _ = status.Write([]byte{byte(code)})
		_ = status.Close()
	}
	os.Exit(code)
}

// Guard puts this executable in front of a program that is started while films
// are open, so that the program doesn't get them. It changes nothing otherwise.
// Call it right before Start or Run.
func Guard(cmd *exec.Cmd) *exec.Cmd {
	if cmd.Err != nil || !FilmsOpen() {
		return cmd
	}
	self, err := os.Executable()
	if err != nil {
		return cmd
	}
	cmd.Args = append([]string{self, plainArg, cmd.Path}, cmd.Args[1:]...)
	cmd.Path = self
	cmd.Env = append(cmd.Environ(), Env+"=1")
	return cmd
}

// runPlain runs a program with this process's own input, output and process
// group. The program dies with it.
func runPlain(path string, argv []string) int {
	_ = os.Unsetenv(Env)
	runtime.LockOSThread()
	cmd := exec.Command(path, argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	armParentDeath(cmd.SysProcAttr)
	if err := cmd.Run(); cmd.ProcessState == nil {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")
		return 127
	}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return cmd.ProcessState.ExitCode()
}

// Start starts a guarded program and returns what waits for its end, to be
// called once. That is cmd.Start and cmd.Wait while no film is open. With one
// open the guardian reports the end, because it may not be able to end itself
// yet (its state is nil then), and nothing waits for it once ctx is done.
func Start(ctx context.Context, cmd *exec.Cmd) (wait func() (*os.ProcessState, error), err error) {
	reap := func() (*os.ProcessState, error) { err := cmd.Wait(); return cmd.ProcessState, err }
	if !FilmsOpen() {
		return reap, cmd.Start()
	}
	var ours []*os.File // the program's ends, to be closed here once it has them
	var copies sync.WaitGroup
	var start []func()
	closeOurs := func() {
		for _, f := range ours {
			_ = f.Close()
		}
	}
	// os/exec tells the end of its own copying only together with the end of
	// the process, so the output is copied here.
	pipe := func(w io.Writer) (io.Writer, error) {
		if _, file := w.(*os.File); w == nil || file {
			return w, nil
		}
		r, child, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		ours = append(ours, child)
		start = append(start, func() {
			copies.Go(func() {
				defer r.Close()
				_, _ = io.Copy(w, r)
			})
		})
		return child, nil
	}
	shared := cmd.Stdout != nil && sameWriter(cmd.Stdout, cmd.Stderr)
	if cmd.Stdout, err = pipe(cmd.Stdout); err != nil {
		closeOurs()
		return nil, err
	}
	if shared {
		cmd.Stderr = cmd.Stdout
	} else if cmd.Stderr, err = pipe(cmd.Stderr); err != nil {
		closeOurs()
		return nil, err
	}
	read, write, err := os.Pipe()
	if err != nil {
		closeOurs()
		return nil, err
	}
	ours = append(ours, write)
	cmd.ExtraFiles = []*os.File{write}
	cmd.Env = append(cmd.Environ(), statusEnv+"=1")
	err = cmd.Start()
	for _, copying := range start {
		copying() // ends at once if the start failed
	}
	closeOurs()
	if err != nil {
		_ = read.Close()
		return nil, err
	}
	type end struct {
		state *os.ProcessState
		err   error
	}
	reaped, ended := make(chan end, 1), make(chan error, 1)
	go func() {
		state, err := reap()
		reaped <- end{state, err}
	}()
	go func() {
		defer read.Close()
		var code [1]byte
		if n, _ := read.Read(code[:]); n == 1 {
			copies.Wait()
			switch {
			case code[0] == 0:
				ended <- nil
			case code[0] >= 127: // ended by a signal, or never began
				ended <- &exec.ExitError{}
			default:
				ended <- fmt.Errorf("exit status %d", code[0])
			}
		}
	}()
	return func() (*os.ProcessState, error) {
		var err error
		select {
		case end := <-reaped:
			copies.Wait()
			return end.state, end.err
		case err = <-ended:
		case <-ctx.Done():
			err = ctx.Err()
		}
		// The guardian ends right after its report unless a film holds it.
		select {
		case end := <-reaped:
			copies.Wait()
			return end.state, end.err
		case <-time.After(heldAfter):
			return nil, err
		}
	}, nil
}

func sameWriter(a, b io.Writer) (same bool) {
	defer func() { _ = recover() }() // of a type that can't be compared
	return a == b
}
