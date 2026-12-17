//go:build !windows

package main

import (
	"context"
	"log"

	"github.com/Open-VCS/sourcelab-runner/internal/runner"
)

func platformConfigPath() (string, error) {
	return "/etc/sourcelab-runner/runner.toml", nil
}

func servePlatform(ctx context.Context, load func() (runner.Config, error), logger *log.Logger) error {
	c, err := load()
	if err != nil {
		return err
	}
	return runner.Serve(ctx, c, logger)
}
