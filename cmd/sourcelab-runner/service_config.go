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
	case "server_shared_jobs":
		// A shared service has no reusable static Lore token. Keep its
		// credential workspace pinned to the private mount in the unit.
		if cfg.CheckoutCredentialDirectory != "/run/sourcelab-runner-checkout/private" {
			return cfg, errors.New("the shared service requires its packaged private checkout credential directory")
		}
	case "server_jobs", "server_pool_jobs":
		cfg.LoreToken = filepath.Join(credentials, "lore-token")
	default:
		return cfg, errors.New("the packaged systemd service supports only SourceLab-managed job queues")
	}
	cfg.RunnerToken = filepath.Join(credentials, "runner-token")
	if cfg.Executor == "kubernetes" {
		if cfg.Kubernetes.CAFile != "/etc/sourcelab-runner/kubernetes-ca.pem" || cfg.Kubernetes.TokenFile != "/etc/sourcelab-runner/kubernetes-controller-token" {
			return cfg, errors.New("Kubernetes systemd mode requires its packaged dedicated controller credentials")
		}
		// systemd supplies private root-owned ACL files on some versions.
		// The packaged unit copies them into its private no-swap mount with
		// worker ownership before launch. Keep standalone file checks strict.
		cfg.Kubernetes.CAFile = filepath.Join(cfg.CheckoutCredentialDirectory, "kubernetes-ca.pem")
		cfg.Kubernetes.TokenFile = filepath.Join(cfg.CheckoutCredentialDirectory, "kubernetes-controller-token")
	}
	if cfg.CAFile == "/etc/sourcelab-runner/forge-ca.pem" {
		cfg.CAFile = filepath.Join(credentials, "forge-ca.pem")
	}
	return cfg, nil
}
