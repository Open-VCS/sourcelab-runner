//go:build !windows

package runner

import (
	"context"
	"log"
)

// Serve starts the existing Linux-container executor. Keep this entry point
// unavailable on Windows until it has its own supported worker and executor
// validation; cross-compiling the queue code must not enable the CLI there.
func Serve(ctx context.Context, c Config, logger *log.Logger) error {
	return serve(ctx, c, logger)
}
