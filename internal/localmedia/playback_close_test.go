package localmedia

import (
	"errors"
	"testing"
	"testing/synctest"
)

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// A copy whose read hangs is given up at once, and its file is closed when the
// read returns.
func TestCloseDoesNotWaitForAHangingRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		read := make(chan struct{})
		closed := 0
		hanging := closerFunc(func() error { <-read; closed++; return nil })
		plain := closerFunc(func() error { closed++; return nil })
		if err := closeFiles([]closerFunc{hanging, plain}); err != nil {
			t.Fatal(err)
		}
		if closed != 0 {
			t.Fatal("the file closed under its read")
		}
		close(read)
		synctest.Wait()
		if closed != 2 {
			t.Fatalf("%d of 2 files closed", closed)
		}
		broken := errors.New("broken")
		if err := closeFiles([]closerFunc{plain, func() error { return broken }}); err != broken {
			t.Fatalf("got %v", err)
		}
	})
}
