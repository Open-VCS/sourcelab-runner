// sourcelab-runner runs one operator-owned build context on a dedicated host.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/Open-VCS/sourcelab-runner/internal/runner"
)

func main() {
	config := flag.String("config", "", "absolute path to the runner TOML file")
	flag.Parse()
	if *config == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: sourcelab-runner -config /path/to/runner.toml")
		os.Exit(2)
	}
	cfg, err := runner.LoadConfig(*config)
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := runner.Serve(ctx, cfg, log.Default()); err != nil {
		log.Fatal(err)
	}
}
