package core

import "context"

type sourceWaitKey struct{}

// WithSourceWait lets the reader of a response know when its source keeps it
// waiting and when that is over, so that a player does not take the silence for
// a dead connection. tell must not block.
func WithSourceWait(ctx context.Context, tell func(waiting bool)) context.Context {
	return context.WithValue(ctx, sourceWaitKey{}, tell)
}

// SourceWaits says that ctx's reader has to wait. The returned function says
// that the wait is over.
func SourceWaits(ctx context.Context) (over func()) {
	tell, _ := ctx.Value(sourceWaitKey{}).(func(bool))
	if tell == nil {
		return func() {}
	}
	tell(true)
	return func() { tell(false) }
}
