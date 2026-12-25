package app

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// identityLookupErr marks a credential lookup that failed because the
// identity store was unreachable, busy or closed. Frontends answer that with
// a retry instead of a sign-out: the saved login was never judged. The
// original error stays in the chain for logs.
func identityLookupErr(err error) error {
	if err == nil || errors.Is(err, frontend.ErrIdentityUnavailable) || !temporaryIdentityStoreFailure(err) {
		return err
	}
	return fmt.Errorf("%w: %w", frontend.ErrIdentityUnavailable, err)
}

func temporaryIdentityStoreFailure(err error) bool {
	if errors.Is(err, core.ErrUnauthorized) || errors.Is(err, core.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return false
	}
	return store.IsTemporary(err)
}
