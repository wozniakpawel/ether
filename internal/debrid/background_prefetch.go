package debrid

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

// Finish a run before starting the next one. A rejected run ends the job
// without sending any of its remaining ranges into the cooldown.
func (f *remoteFile) prefetchSerial(ctx context.Context, ranges [][2]int64, maxRun int64) error {
	for _, r := range ranges {
		end := min((r[1]+f.e.block-1)/f.e.block, f.nblocks)
		for idx := r[0] / f.e.block; r[1] > r[0] && idx < end; idx++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !isTailPrefetch(ctx) && f.playback.Load() > 0 {
				return nil
			}
			if f.present(idx) {
				continue
			}
			data, err := f.prefetchBlock(ctx, idx, min(maxRun, end-idx))
			if err != nil {
				return err
			}
			core.AddPrefetchBytes(ctx, len(data))
		}
	}
	return ctx.Err()
}

// backgroundRun uses 128 MiB when the owner leaves the request size on
// automatic. The caller still bounds the run to the bytes it needs.
func (f *remoteFile) backgroundRun(maxRun int64) int64 {
	if f.e.cache != nil && f.e.svc.Config().ChunkBytes <= 0 {
		return max(maxRun, (128<<20)/f.e.block)
	}
	return maxRun
}

func (f *remoteFile) prefetchBlock(ctx context.Context, idx, blocks int64) ([]byte, error) {
	blocks = f.limitLargeRun(blocks)
	plain := max(1, int64(defaultMaxRunBytes)/f.e.block)
	if blocks <= plain {
		return f.block(ctx, idx, fetchPrefetch, blocks, ctx, nil)
	}
	run := context.WithValue(ctx, spanFallbackKey{}, plain)
	run = context.WithValue(run, refillBatchKey{}, int64(1))
	data, err := f.block(ctx, idx, fetchPrefetch, blocks, run, nil)
	if errors.Is(err, core.ErrBudgetExhausted) && ctx.Err() == nil {
		return f.block(ctx, idx, fetchPrefetch, plain, ctx, nil)
	}
	if clipped := f.limitLargeRun(blocks); errors.Is(err, errRunCancelled) && ctx.Err() == nil && clipped < blocks {
		return f.block(ctx, idx, fetchPrefetch, clipped, ctx, nil)
	}
	return data, err
}
