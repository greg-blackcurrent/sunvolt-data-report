// dev-ingestor copies production telemetry (Sunvolt, bcedge) into local day files, so a local or devbox
// database can be caught up with real data and then kept live. It is the only part of that setup which needs
// AWS credentials; ingest-replay (cs/legacy/BCPortal.IngestPipeline.Console) reads the files and writes them
// to the database.
//
// It first catches up from the S3 Firehose archive, which doesn't touch the production stream. With
// --follow-kinesis it then tails the Kinesis stream itself, which has no Firehose buffering delay.
//
// Files are written to <dir>/<source>/<yyyy-mm-dd>.jsonl, one raw record per line, by UTC arrival day.
// See docs/plans/livedb-plan.md.
//
// With --duckdb, records are loaded into a DuckDB database instead of day files: Sunvolt records into its
// inverter_data table, bcedge records into its bcedge_telemetry table. Each source needs its own database.
// See docs/updating-dev-ingestor-for-duckdb.md and docs/ingesting-bcedge-into-duckdb.md in
// sunvolt-data-report.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kinesis"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"golang.org/x/sync/errgroup"
)

const usage = `usage: dev-ingestor <sunvolt|bcedge|all> [flags]

Copies production telemetry into <dir>/<source>/<yyyy-mm-dd>.jsonl: S3 catch-up first, then (with
--follow-kinesis) a live tail of the Kinesis stream. Needs AWS credentials.

With --duckdb <file>, loads one source into that database instead: sunvolt into inverter_data, bcedge
into bcedge_telemetry. Each source needs its own database.

Flags:
`

type options struct {
	since         time.Time
	until         time.Time
	dir           string
	parallel      int
	keepDays      int
	followKinesis bool
	duckdb        string
}

func main() {
	err := run(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "dev-ingestor:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("dev-ingestor", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), usage)
		fs.PrintDefaults()
	}

	backupsDir := os.Getenv("BACKUPS_DIR")
	if backupsDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		backupsDir = filepath.Join(home, "blackcurrent", "backups")
	}

	since := fs.String("since", "",
		"start of the S3 catch-up (UTC unless an offset is given; default: the time of the backup at\n"+
			"$BACKUPS_DIR/timescale/latest, minus 1h)")
	until := fs.String("until", "", "end of the S3 catch-up (default: now). Not allowed with --follow-kinesis")
	dir := fs.String("dir", filepath.Join(backupsDir, "ingest"), "output directory ($BACKUPS_DIR/ingest)")
	parallel := fs.Int("parallel", 8, "S3 objects to fetch at once")
	keepDays := fs.Int("keep-days", 3, "delete day files older than this many days")
	followKinesis := fs.Bool("follow-kinesis", false, "after the S3 catch-up, tail the Kinesis stream until stopped")
	duckdb := fs.String("duckdb", "",
		"load records into this DuckDB database instead of writing day files: sunvolt into inverter_data,\n"+
			"bcedge into bcedge_telemetry\n"+
			"(default --since: the newest S3 object already loaded, minus 1h; the whole archive if none are)")

	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fs.Usage()
		return flag.ErrHelp
	}
	srcs, err := parseSources(args[0])
	if err != nil {
		fs.Usage()
		return err
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if *parallel < 1 || *keepDays < 1 {
		return errors.New("--parallel and --keep-days must be at least 1")
	}
	if *until != "" && *followKinesis {
		return errors.New("--until can't be used with --follow-kinesis")
	}
	if *duckdb != "" && len(srcs) != 1 {
		return errors.New("--duckdb takes one source, sunvolt or bcedge: each needs its own database")
	}

	opt := options{
		dir:           *dir,
		parallel:      *parallel,
		keepDays:      *keepDays,
		followKinesis: *followKinesis,
		duckdb:        *duckdb,
		until:         time.Now().UTC(),
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var sink dbSink
	if opt.duckdb != "" {
		if sink, err = openDBSink(ctx, srcs[0], opt.duckdb); err != nil {
			return err
		}
		defer sink.Close()
	}

	if *since != "" {
		if opt.since, err = parseTime(*since); err != nil {
			return fmt.Errorf("--since: %w", err)
		}
	} else if sink != nil {
		newest, err := sink.NewestArrival(ctx)
		if err != nil {
			return err
		}
		// Nothing loaded yet: start from the beginning of the archive.
		if !newest.IsZero() {
			opt.since = newest.Add(-time.Hour)
		}
	} else {
		backupTime, err := latestBackupTime(filepath.Join(backupsDir, "timescale", "latest"))
		if err != nil {
			return fmt.Errorf("%w; pass --since", err)
		}
		opt.since = backupTime.Add(-time.Hour)
	}
	if *until != "" {
		if opt.until, err = parseTime(*until); err != nil {
			return fmt.Errorf("--until: %w", err)
		}
	}

	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return fmt.Errorf("load aws config: %w", err)
	}
	s3Client := s3.NewFromConfig(cfg)
	kinesisClient := kinesis.NewFromConfig(cfg)

	group, ctx := errgroup.WithContext(ctx)
	for _, src := range srcs {
		group.Go(func() error {
			log := slog.Default().With("source", src.name)
			err := runSource(ctx, log, src, opt, s3Client, kinesisClient, sink)
			if err != nil {
				return fmt.Errorf("%s: %w", src.name, err)
			}
			return nil
		})
	}
	err = group.Wait()
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func runSource(
	ctx context.Context,
	log *slog.Logger,
	src source,
	opt options,
	s3Client s3API,
	kinesisClient kinesisAPI,
	sink dbSink, // nil to write day files
) error {
	// Where records go: the day files, or the DuckDB sink. Each keeps its own Kinesis checkpoint, so
	// switching between them never resumes one from the other's position.
	var (
		records        recordSink
		newTarget      func() (catchUpTarget, error)
		checkpointPath string
	)
	if sink != nil {
		records = sink
		newTarget = func() (catchUpTarget, error) { return sink, nil }
		checkpointPath = opt.duckdb + ".kinesis-checkpoint.json"
	} else {
		dir := filepath.Join(opt.dir, src.name)
		files, err := newDayWriter(dir)
		if err != nil {
			return err
		}
		defer files.Close()

		if err := files.DeleteOlderThan(opt.keepDays, time.Now()); err != nil {
			return err
		}
		records = files
		newTarget = func() (catchUpTarget, error) {
			state, err := loadS3State(filepath.Join(dir, ".state.json"))
			if err != nil {
				return nil, err
			}
			return &fileTarget{state: state, files: files, keepDays: opt.keepDays}, nil
		}
		checkpointPath = filepath.Join(dir, ".kinesis-checkpoint.json")
	}

	checkpoints, err := loadCheckpointStore(checkpointPath)
	if err != nil {
		return err
	}

	// A checkpoint still inside the stream's retention means a previous run was following Kinesis: resume
	// from it, as S3 has nothing newer. An older checkpoint is useless (the records have expired), so catch
	// up from S3 again and start Kinesis afresh.
	var startAt time.Time
	if opt.followKinesis && checkpoints.Usable(time.Now()) {
		log.Info("resuming kinesis from checkpoint; skipping S3 catch-up",
			"checkpointUpdated", checkpoints.UpdatedAt())
	} else {
		if !checkpoints.Empty() {
			log.Info("kinesis checkpoint is too old to resume from; discarding it",
				"checkpointUpdated", checkpoints.UpdatedAt())
			if err := checkpoints.Reset(); err != nil {
				return err
			}
		}

		target, err := newTarget()
		if err != nil {
			return err
		}
		bucket, err := src.resolveBucket(ctx, s3Client)
		if err != nil {
			return err
		}
		newest, err := catchUpFromS3(ctx, log, s3Client, bucket, src, opt, target)
		if err != nil {
			return err
		}

		// Kinesis starts before the newest S3 object arrived, by more than the Firehose buffer, so it
		// re-reads anything that was still sitting in the buffer. The overlap is harmless: ingest-replay's
		// upserts are idempotent.
		startAt = opt.since
		if !newest.IsZero() {
			startAt = newest.Add(-(src.buffer + 5*time.Minute))
		}
	}

	if !opt.followKinesis {
		return nil
	}
	return followKinesis(ctx, log, kinesisClient, src, startAt, checkpoints, records, opt.keepDays)
}

// openDBSink opens the database that --duckdb loads src into.
func openDBSink(ctx context.Context, src source, path string) (dbSink, error) {
	log := slog.Default().With("source", src.name)
	switch src.name {
	case "sunvolt":
		sink, err := openSunvoltSink(ctx, log, path)
		if err != nil {
			return nil, err
		}
		return sink, nil
	case "bcedge":
		sink, err := openBcedgeSink(ctx, log, path)
		if err != nil {
			return nil, err
		}
		return sink, nil
	}
	return nil, fmt.Errorf("--duckdb doesn't support the %s source", src.name)
}

// latestBackupTime reads the time from the name of the Timescale backup that `latest` points to, e.g.
// timescale-20261127T152024Z.dump (see scripts/download-backups).
func latestBackupTime(latest string) (time.Time, error) {
	target, err := os.Readlink(latest)
	if err != nil {
		return time.Time{}, fmt.Errorf("no downloaded Timescale backup to start from: %w", err)
	}
	name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(target), "timescale-"), ".dump")
	t, err := time.Parse("20060102T150405Z", name)
	if err != nil {
		return time.Time{}, fmt.Errorf("can't read the backup time from %q: %w", target, err)
	}
	return t, nil
}

// parseTime accepts RFC 3339, or a date or date-time without an offset, which is taken as UTC.
func parseTime(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("can't parse %q; use e.g. 2026-11-29T04:00 (UTC) or RFC 3339", s)
}
