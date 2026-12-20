// sourcelab-runner runs one operator-owned build context on a dedicated host.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/Open-VCS/sourcelab-runner/internal/runner"
)

// Set by the release packagers with -ldflags. An ordinary source build must
// never claim the VERSION of a published release.
var buildVersion = "development"

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		fmt.Println("sourcelab-runner", buildVersion)
		return
	}
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Usage: %s [options] | --version\n", os.Args[0])
		flag.PrintDefaults()
	}
	if len(os.Args) > 1 && os.Args[1] == "setup" {
		if err := runSetup(os.Args[2:]); err != nil && !errors.Is(err, flag.ErrHelp) {
			log.Fatalf("setup: %v", err)
		}
		return
	}
	defaultConfigPath, err := platformConfigPath()
	if err != nil {
		log.Fatal(err)
	}
	config := flag.String("config", defaultConfigPath, "path to the runner TOML file")
	service := flag.Bool("systemd", false, "read root-managed files supplied by the packaged service")
	flag.Parse()
	if *config == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: sourcelab-runner [-config /path/to/runner.toml]")
		os.Exit(2)
	}
	load := func() (runner.Config, error) {
		if *service {
			if *config != defaultConfigPath {
				return runner.Config{}, errors.New("-systemd and a custom -config path cannot be combined")
			}
			cfg, err := loadServiceConfig(os.Getenv("CREDENTIALS_DIRECTORY"))
			if err != nil {
				return runner.Config{}, fmt.Errorf("load Runner systemd config: %w", err)
			}
			return cfg, nil
		}
		cfg, err := runner.LoadConfig(*config)
		if err != nil {
			return runner.Config{}, fmt.Errorf("load config %q: %w", *config, err)
		}
		return cfg, nil
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := servePlatform(ctx, load, log.Default()); err != nil {
		log.Fatal(err)
	}
}
