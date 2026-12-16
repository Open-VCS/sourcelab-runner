package main

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	"github.com/Open-VCS/sourcelab-runner/internal/runner"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
)

const windowsServiceName = "SourceLabRunner"

func platformConfigPath() (string, error) {
	root, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return "", fmt.Errorf("locate Windows ProgramData: %w", err)
	}
	return filepath.Join(root, "SourceLab Runner", "runner.toml"), nil
}

type windowsLog struct{ events *eventlog.Log }

func (w windowsLog) Write(p []byte) (int, error) {
	if err := w.events.Info(1, strings.TrimSpace(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

func servePlatform(ctx context.Context, load func() (runner.Config, error), logger *log.Logger) error {
	asService, err := svc.IsWindowsService()
	if err != nil {
		return fmt.Errorf("detect Windows service context: %w", err)
	}
	if !asService {
		c, err := load()
		if err != nil {
			return err
		}
		return runner.Serve(ctx, c, logger)
	}
	events, err := eventlog.Open(windowsServiceName)
	if err != nil {
		return fmt.Errorf("open SourceLabRunner Event Log source: %w", err)
	}
	defer events.Close()
	serviceLogger := log.New(windowsLog{events}, "", 0)
	return svc.Run(windowsServiceName, runnerService{
		run: func(serviceCtx context.Context, ready func()) error {
			c, err := load()
			if err != nil {
				return err
			}
			return runner.ServeWithReady(serviceCtx, c, serviceLogger, ready)
		},
		log:     serviceLogger,
		timeout: 30 * time.Second,
	})
}
