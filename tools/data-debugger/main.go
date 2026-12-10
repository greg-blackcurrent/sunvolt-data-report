// data-debugger is a local tool for finding discrepancies in Sunvolt energy counters, one system and one day at
// a time. See data-debugger-plan.md.
//
//	data-debugger precompute   builds the sidecar database: system ratings, counter anomalies, out-of-sync ranges
//	data-debugger clean        builds the cleaned counter dataset (see docs/clean-dataset-plan.md)
//	data-debugger serve        serves the web UI and its API
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

const usage = `usage: data-debugger <precompute|clean|serve> [flags]

  precompute  build the sidecar database (system_rating, anomaly, sync_window) from the source archive
  clean       build the cleaned counter dataset (counter_clean and friends), keeping review decisions
  serve       serve the web UI and API over the source archive, the sidecar and the cleaned dataset

Flags:
`

func main() {
	err := run(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(2)
	}
	if err != nil {
		slog.Error("data-debugger failed", "err", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 1 {
		fmt.Fprint(os.Stderr, usage)
		return flag.ErrHelp
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage); fs.PrintDefaults() }
	src := fs.String("src", "sunvolt-2026-12-08.duckdb", "source archive (opened read-only)")
	db := fs.String("db", "sunvolt-2026-12-08-debugger.duckdb", "sidecar database")
	cleanDB := fs.String("clean", "sunvolt-2026-12-08-clean.duckdb", "cleaned dataset database")
	addr := fs.String("addr", "localhost:8080", "serve: listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.Default()

	switch cmd {
	case "precompute":
		return runPrecompute(ctx, log, *src, *db)
	case "clean":
		return runClean(ctx, log, *src, *db, *cleanDB)
	case "serve":
		return runServe(ctx, log, *src, *db, *cleanDB, *addr)
	default:
		fs.Usage()
		return flag.ErrHelp
	}
}
