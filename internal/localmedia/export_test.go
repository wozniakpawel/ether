package localmedia

import "context"

// PollAll is one turn of the server's own checks.
func (r *Runner) PollAll(ctx context.Context) { r.pollOnceAll(ctx) }

// LookAgain is the second look, without the wait before it.
func (r *Runner) LookAgain(ctx context.Context, rootID string, dirs []string) error {
	return r.lookAgain(ctx, rootID, dirs)
}
