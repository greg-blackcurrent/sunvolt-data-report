package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/blackcurrent-energy/BlackcurrentPortal/tools/dev-ingestor/internal/kincons"
)

type kinesisAPI = kincons.AwsKinesisClient

const (
	consumerName       = "dev-ingestor"
	progressInterval   = time.Minute
	minRetryBackoff    = 30 * time.Second
	maxRetryBackoff    = 5 * time.Minute
	healthyRunDuration = 10 * time.Minute
)

// recordSink is where followKinesis writes records: the day files, or DuckDB.
type recordSink interface {
	Append(arrival time.Time, records [][]byte) error
	// DeleteOlderThan deletes data older than keepDays, where the sink keeps only recent days.
	DeleteOlderThan(keepDays int, now time.Time) error
}

// followKinesis tails the source's Kinesis stream into files until ctx is cancelled. Progress is kept in
// checkpoints, so it resumes where it left off, both after an error here and after a restart. With no
// checkpoint, it starts at startAt.
//
// It uses the kincons defaults: one GetRecords call a second per shard while behind, and a 10 s pause once caught
// up. Those reads share the shard's limits with the production consumer, which is why the catch-up comes
// from S3 and only the short overlap since the newest S3 object is read from here.
func followKinesis(
	ctx context.Context,
	log *slog.Logger,
	client kinesisAPI,
	src source,
	startAt time.Time,
	checkpoints *checkpointStore,
	files recordSink,
	keepDays int,
) error {
	log = log.With("stream", src.stream)

	var written atomic.Int64
	var newestArrival atomic.Int64 // unix nanoseconds
	go func() {
		ticker := time.NewTicker(progressInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				n := written.Swap(0)
				var behind time.Duration
				if t := newestArrival.Load(); t != 0 {
					behind = now.Sub(time.Unix(0, t)).Round(time.Second)
				}
				log.Info("kinesis progress", "records", n, "newestBehind", behind)
				if err := files.DeleteOlderThan(keepDays, now); err != nil {
					log.Warn("delete old day files", "error", err)
				}
			}
		}
	}()

	handler := func(_ context.Context, r kincons.Record) error {
		record, err := compactJSON(r.Data)
		if err != nil {
			log.Warn("skipping record that isn't JSON", "shard", r.ShardId, "seqNo", r.SeqNo, "error", err)
			return nil
		}
		arrival := r.ApproxTime
		if arrival.IsZero() {
			arrival = time.Now()
		}
		if err := files.Append(arrival, [][]byte{record}); err != nil {
			return err
		}
		written.Add(1)
		for {
			old := newestArrival.Load()
			if arrival.UnixNano() <= old || newestArrival.CompareAndSwap(old, arrival.UnixNano()) {
				break
			}
		}
		return nil
	}

	if checkpoints.Empty() {
		log.Info("following kinesis", "startAt", startAt)
	} else {
		log.Info("following kinesis from checkpoint")
	}

	backoff := minRetryBackoff
	for {
		started := time.Now()
		consumer := kincons.New(kincons.Opt{
			Client:       client,
			ConsumerName: consumerName,
			Stream:       src.stream,
			Handler:      handler,
			Store:        checkpoints,
			Log:          log,
			StartAt:      startAt,
		})
		err := consumer.Start(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Expired AWS credentials (e.g. an SSO session) end up here. Keep retrying, so following carries on
		// once they're renewed, without anyone restarting it.
		if time.Since(started) > healthyRunDuration {
			backoff = minRetryBackoff
		}
		log.Error("kinesis consumer stopped; retrying", "error", err, "retryIn", backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxRetryBackoff)
	}
}
