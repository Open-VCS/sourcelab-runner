package runner

import (
	"context"
	"errors"
	"log"
)

// Serve supports only the dedicated operator-command worker on Windows.
func Serve(ctx context.Context, c Config, logger *log.Logger) error {
	return ServeWithReady(ctx, c, logger, nil)
}

// ServeWithReady notifies the SCM entry point only after startup validation,
// immediately before intake. Any failure returns without announcing readiness.
func ServeWithReady(ctx context.Context, c Config, logger *log.Logger, ready func()) error {
	if !c.nativeWindowsExecutor() {
		return errors.New("Windows Runner requires executor = \"windows-native\"")
	}
	backend := &dedicatedWindowsBackend{}
	defer backend.close()
	return serveWithNative(ctx, c, logger, backend, ready)
}
