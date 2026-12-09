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
	flag.Parse()
	if *config == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: sourcelab-runner [-config /path/to/runner.toml]")
		os.Exit(2)
	}
	cfg, err := runner.LoadConfig(*config)
	if err != nil {
		log.Fatalf("load config %q: %v", *config, err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := runner.Serve(ctx, cfg, log.Default()); err != nil {
		log.Fatal(err)
	}
}
