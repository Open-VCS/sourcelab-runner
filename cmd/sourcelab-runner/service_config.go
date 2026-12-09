package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/Open-VCS/sourcelab-runner/internal/runner"
)

func loadServiceConfig(credentials string) (runner.Config, error) {
	if runtime.GOOS != "linux" || !filepath.IsAbs(credentials) || filepath.Clean(credentials) != credentials {
		return runner.Config{}, errors.New("-systemd requires a Linux systemd credential directory")
	}
	path := filepath.Join(credentials, "runner.toml")
	cfg, err := runner.LoadConfig(path)
	if err != nil {
		return cfg, fmt.Errorf("load service credential %q: %w", path, err)
	}
	switch cfg.Trigger {
	case "server_jobs", "server_pool_jobs":
	default:
		return cfg, errors.New("the packaged systemd service supports only SourceLab-managed job queues")
	}
	cfg.RunnerToken = filepath.Join(credentials, "runner-token")
	cfg.LoreToken = filepath.Join(credentials, "lore-token")
	if cfg.CAFile == "/etc/sourcelab-runner/forge-ca.pem" {
		cfg.CAFile = filepath.Join(credentials, "forge-ca.pem")
	}
	return cfg, nil
}
