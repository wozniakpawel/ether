package identity

import (
	"errors"

	"github.com/braedonsaunders/ether/internal/store"
)

// ErrNotJudged marks a sign-in that Ether's own database left undecided: it could
// not be read before the password was compared, or could not store the sign-in of a
// right one. It says nothing about the password. Only the statements themselves
// mark their errors; what a sign-in plugin answers is never one.
var ErrNotJudged = errors.New("identity: the database could not answer")

type notJudgedError struct{ err error }

func (e *notJudgedError) Error() string   { return e.err.Error() }
func (e *notJudgedError) Unwrap() []error { return []error{ErrNotJudged, e.err} }

func notJudged(err error) error {
	if err == nil || !store.IsTemporary(err) {
		return err
	}
	return &notJudgedError{err}
}
