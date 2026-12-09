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

const defaultConfigPath = "/etc/sourcelab-runner/runner.toml"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "setup" {
		if err := runSetup(os.Args[2:]); err != nil && !errors.Is(err, flag.ErrHelp) {
			log.Fatalf("setup: %v", err)
		}
		return
	}
	config := flag.String("config", defaultConfigPath, "path to the runner TOML file")
	service := flag.Bool("systemd", false, "read root-managed files supplied by the packaged service")
	flag.Parse()
	if *config == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: sourcelab-runner [-config /path/to/runner.toml]")
		os.Exit(2)
	}
	var cfg runner.Config
	var err error
	if *service {
		if *config != defaultConfigPath {
			log.Fatal("-systemd and a custom -config path cannot be combined")
		}
		cfg, err = loadServiceConfig(os.Getenv("CREDENTIALS_DIRECTORY"))
	} else {
		cfg, err = runner.LoadConfig(*config)
	}
	if err != nil {
		if *service {
			log.Fatalf("load Runner service config: %v", err)
		}
		log.Fatalf("load config %q: %v", *config, err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := runner.Serve(ctx, cfg, log.Default()); err != nil {
		log.Fatal(err)
	}
}
