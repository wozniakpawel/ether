package frontend

import (
	"os"

	"github.com/braedonsaunders/ether/internal/encguard"
)

// KeepOpen takes the result of opening a file from the owner's folders, so that
// one on a mount that hangs can't hold up the programs that Ether starts.
func KeepOpen(f *os.File, err error) (*os.File, error) { return encguard.KeepOpen(f, err) }
