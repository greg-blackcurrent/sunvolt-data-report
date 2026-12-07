// Package kincons is a copy of bcmonitor's ingestor/kincons (bcmonitor commit 481d015), without the
// OpenTelemetry tracing.
package kincons

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kinesis"
	"github.com/aws/aws-sdk-go-v2/service/kinesis/types"
	"golang.org/x/sync/errgroup"
)

// CheckpointStore is used to store the last processed sequence number for each shard.
// See [./pgcheckpoint.Store] for a Postgres-backed checkpoint store. Implementations must be safe for concurrent use.
type CheckpointStore interface {
	// ReadSeqNo returns the last processed sequence number for the shard. If the shard id has not been checkpointed,
	// then returns ErrShardIdNotCheckpointed. Consumed tracks whether a parent shard has been fully consumed.
	ReadSeqNo(ctx context.Context, consumer, stream, shard string) (seqNo string, consumed bool, err error)
	WriteSeqNo(ctx context.Context, consumer, stream, shard, seqNo string, consumed bool) error
}

var ErrShardIdNotCheckpointed = errors.New("kincons: shard id not checkpointed")

// Record is a Kinesis record.
type Record struct {
	StreamName   string
	ShardId      string
	PartitionKey string
	SeqNo        string
	Data         []byte
	ApproxTime   time.Time
}

// Consumer is a simple Kinesis consumer. It is designed for low-volume streams where a single-server consumer
// is enough, and minimal-latency is not a concern.
type Consumer struct {
	Opt
	started bool
}

type Opt struct {
	Client AwsKinesisClient

	// ConsumerName needs to be a unique id, so that multiple consumers of the same stream can store checkpoints in
	// the same checkpoint store.
	ConsumerName string

	// Stream is the name of the Kinesis stream to consume from.
	Stream string

	// Handler is called for each record received from Kinesis. It may be called concurrently from multiple goroutines.
	// If an error is returned, the consumer will stop and return the error from start.
	Handler func(ctx context.Context, r Record) error

	// BatchTime Stop a single poll if it takes longer than this.
	// Note: this must be less than 5 minutes as this is how long a shard iterator is valid.
	BatchTime time.Duration

	// BatchSize Stop a single poll if it processes more than this many records.
	BatchSize int

	// GetRecordLimit is the maximum number of records to return in a single call to GetRecords. Max is 10k.
	GetRecordLimit int

	// GetRecordPauseTime is the pause time between calls to GetRecords. The recommended default is 1 second.
	GetRecordPauseTime time.Duration

	// CaughtUpPauseTime is the pause time between calls to PollShard. PollShard runs until it catches up with the
	// tip of the stream (unless BatchTime or BatchSize is reached).
	CaughtUpPauseTime time.Duration

	// Store is used to store and retrieve the last processed sequence number for each shard.
	Store CheckpointStore

	Log *slog.Logger

	// StartAt is the time in the history to start consuming from. If zero, then the trim horizon is used.
	// Note: only used if not set in the checkpoint store.
	StartAt time.Time
}

// AwsKinesisClient is the subset of the AWS Kinesis client interface which the Consumer uses. See [kinesis.Client].
type AwsKinesisClient interface {
	GetShardIterator(
		ctx context.Context,
		input *kinesis.GetShardIteratorInput,
		opts ...func(*kinesis.Options),
	) (*kinesis.GetShardIteratorOutput, error)

	GetRecords(
		ctx context.Context,
		params *kinesis.GetRecordsInput,
		optFns ...func(*kinesis.Options),
	) (*kinesis.GetRecordsOutput, error)

	ListShards(
		ctx context.Context,
		params *kinesis.ListShardsInput,
		optFns ...func(*kinesis.Options),
	) (*kinesis.ListShardsOutput, error)
}

// FIXME use opts arg instead.
// New creates a new Consumer with sensible defaults.
func New(opt Opt) *Consumer {
	c := Consumer{Opt: opt}

	if c.BatchTime == 0 {
		c.BatchTime = time.Minute
	}
	if c.BatchSize == 0 {
		c.BatchSize = 1000
	}
	if c.GetRecordLimit == 0 {
		c.GetRecordLimit = 1000
	}
	if c.GetRecordPauseTime == 0 {
		c.GetRecordPauseTime = time.Second
	}
	if c.CaughtUpPauseTime == 0 {
		c.CaughtUpPauseTime = 10 * time.Second
	}

	return &c
}

func (c *Consumer) Start(ctx context.Context) error {

	if c.started {
		return fmt.Errorf("kincons: consumer already started")
	}
	c.started = true

	if c.Log == nil {
		c.Log = slog.Default()
	}

	c.Log = c.Log.With(
		"component", "kinesis-consumer",
		"consumer", c.ConsumerName,
		"stream", c.Stream)

	shards, err := c.listActiveShardIds(ctx, c.Client, c.Stream, c.Store)
	if err != nil {
		return err
	}

	group, ctx := errgroup.WithContext(ctx)
	for _, shardId := range shards {
		c.startWorker(ctx, group, shardId)
	}

	return group.Wait()
}

// listActiveShardIds returns the list of shard ids that are ready for reading. Child shards ids are not
// returned unless their parents have been consumed.
func (c *Consumer) listActiveShardIds(
	ctx context.Context,
	kc AwsKinesisClient,
	stream string,
	store CheckpointStore,
) ([]string, error) {

	var ids []string
	var token *string
	for {
		out, err := kc.ListShards(ctx, &kinesis.ListShardsInput{
			StreamName: aws.String(stream),
			NextToken:  token,
		})
		if err != nil {
			return nil, fmt.Errorf("kincons: list shards for stream: %q : %w", stream, err)
		}

		result := make([]string, 0, len(out.Shards))
		for _, shard := range out.Shards {
			slog.Debug("kincons: shard",
				"shardId", deref(shard.ShardId),
				"parentShardId", deref(shard.ParentShardId),
				"adjacentParentShardId", deref(shard.AdjacentParentShardId))

			if shard.ShardId == nil {
				return nil, fmt.Errorf("kincons: shard id missing: stream %q", stream)
			}

			active, err := c.isShardActive(ctx, shard, store)
			if err != nil {
				return nil, fmt.Errorf("kincons: shard active check: %w", err)
			}
			if active {
				result = append(result, *shard.ShardId)
			}
		}

		ids = append(ids, result...)

		if out.NextToken == nil {
			break
		}
		token = out.NextToken
	}

	return ids, nil
}

func (c *Consumer) isShardActive(ctx context.Context, shard types.Shard, store CheckpointStore) (bool, error) {
	var parents []string
	if shard.ParentShardId != nil {
		parents = append(parents, *shard.ParentShardId)
	}
	if shard.AdjacentParentShardId != nil {
		parents = append(parents, *shard.AdjacentParentShardId)
	}
	for _, parentShardId := range parents {
		_, consumed, err := store.ReadSeqNo(ctx, c.ConsumerName, c.Stream, parentShardId)
		if errors.Is(err, ErrShardIdNotCheckpointed) {
			return true, nil
		} else if err != nil {
			return false, fmt.Errorf(
				"kincons: get starting shardIds: read consumed flag from checkpoint: %w", err)
		}
		if !consumed {
			return false, nil
		}
	}
	return true, nil
}

func (c *Consumer) startWorker(ctx context.Context, group *errgroup.Group, shardId string) {
	group.Go(func() error {
		childShardIds, err := c.worker(ctx, shardId)
		if err != nil {
			return err
		}
		for _, id := range childShardIds {
			c.startWorker(ctx, group, id)
		}
		return nil
	})
}

func (c *Consumer) worker(ctx context.Context, shardId string) ([]string, error) {

	log := c.Log.With("shard", shardId)

	for {
		err := c.PollShard(ctx, shardId)

		if e, ok := ErrorAs[*ShardClosedErr](err); ok {
			log.Info("kinesis shard closed", "childShardIds", e.ChildShardIds)
			return e.ChildShardIds, nil

		} else if errors.Is(err, ErrShardConsumed) {
			log.Info("kinesis shard consumed - skip due to split or merge")
			return nil, nil

		} else if _, ok := ErrorAs[*types.ProvisionedThroughputExceededException](err); ok {
			// If you see these, try setting GetRecordPauseTime to a higher value.
			log.Warn("kinesis rate limit exceeded", "error", err)
			time.Sleep(c.GetRecordPauseTime)

		} else if _, ok := ErrorAs[*types.ExpiredIteratorException](err); ok {
			// This can happen if BatchTime is set too high.
			log.Warn("kinesis expired iterator", "error", err)

		} else if errors.Is(err, context.Canceled) {
			return nil, nil

		} else if err != nil {
			// Unexpected error, stop polling and fail.
			return nil, err
		}

		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(c.CaughtUpPauseTime):
			continue
		}
	}
}

// TODO remove this once added to stdlib.
func ErrorAs[T error](source error) (T, bool) {
	var out T
	isErr := errors.As(source, &out)
	return out, isErr
}

// PollShard polls a single shard, starting from the sequence number stored in the checkpoint store. It returns
// once caught up with the tip of the stream (unless BatchTime or BatchSize is reached).
func (c *Consumer) PollShard(ctx context.Context, shardId string) error {
	log := c.Log.With("shard", shardId)

	// TODO We can avoid this read if we pass the seqno from the previous iteration through.
	seqNo, consumed, err := c.Store.ReadSeqNo(ctx, c.ConsumerName, c.Stream, shardId)
	if errors.Is(err, ErrShardIdNotCheckpointed) {
		seqNo = ""
	} else if err != nil {
		return fmt.Errorf("kincons: checkpoint: read seqno: %w", err)
	}
	if consumed {
		return ErrShardConsumed
	}

	processedSeqNo, handledCount, err := c.pollShard(ctx, shardId, seqNo)

	var shardCloserErr error
	if _, ok := ErrorAs[*ShardClosedErr](err); ok {
		shardCloserErr = err
	} else if err != nil {
		return fmt.Errorf("kincons: poll shard: start seqNo: %q: %w", seqNo, err)
	}

	if handledCount == 0 {
		log.Debug("kincons: no records processed")
	}

	consumed = shardCloserErr != nil
	if handledCount > 0 || consumed {
		err = c.Store.WriteSeqNo(ctx, c.ConsumerName, c.Stream, shardId, processedSeqNo, consumed)
		if err != nil {
			return fmt.Errorf("kincons: checkpoint: write seqno: %w", err)
		}
	}

	// Note this is normally nil
	return shardCloserErr
}

func (c *Consumer) pollShard(
	ctx context.Context,
	shardId, startAtSeqNo string,
) (processedSeqNo_ string, handledRecs int, _ error) {

	log := c.Log.With("shard", shardId)

	startTime := time.Now()

	in := kinesis.GetShardIteratorInput{
		ShardId:    aws.String(shardId),
		StreamName: aws.String(c.Stream),
	}

	if startAtSeqNo != "" {
		in.ShardIteratorType = types.ShardIteratorTypeAfterSequenceNumber
		in.StartingSequenceNumber = aws.String(startAtSeqNo)
	} else {
		if c.StartAt.IsZero() {
			log.Debug("no starting sequence number, starting from trim horizon")
			in.ShardIteratorType = types.ShardIteratorTypeTrimHorizon
		} else {
			log.Debug("no starting sequence number, starting from start time", "startTime", c.StartAt)
			in.ShardIteratorType = types.ShardIteratorTypeAtTimestamp
			in.Timestamp = aws.Time(c.StartAt)
		}
	}

	out, err := c.Client.GetShardIterator(ctx, &in)
	if err != nil {
		return "", 0, fmt.Errorf("get shard iterator:, %w", err)
	}

	if out.ShardIterator == nil {
		return "", 0, ErrShardExpired
	}

	itr := out.ShardIterator
	handledCount := 0
	processedSeqNo := ""
	for {

		lastCallAt := time.Now()
		out2, err := c.Client.GetRecords(ctx, &kinesis.GetRecordsInput{
			ShardIterator: itr,
			Limit:         aws.Int32(int32(c.GetRecordLimit)),
		})
		if err != nil {
			return "", handledCount, fmt.Errorf("get records:, %w", err)
		}

		for _, record := range out2.Records {
			if record.PartitionKey == nil {
				log.Warn("partition key missing: ignoring")
				continue
			}
			if record.SequenceNumber == nil {
				log.Warn("sequence number missing: ignoring")
				continue
			}

			rec := Record{
				StreamName:   c.Stream,
				ShardId:      shardId,
				PartitionKey: *record.PartitionKey,
				SeqNo:        *record.SequenceNumber,
				Data:         record.Data,
				ApproxTime:   deref(record.ApproximateArrivalTimestamp),
			}

			err = c.callHandler(ctx, rec)
			if err != nil {
				return "", handledCount, fmt.Errorf("handler returned error: %w", err)
			}

			processedSeqNo = rec.SeqNo

			// If we've processed enough records, or we've been processing for too long, then return.
			handledCount++
			if c.BatchSize != 0 && handledCount >= c.BatchSize ||
				c.BatchTime != 0 && time.Since(startTime) >= c.BatchTime {
				return processedSeqNo, handledCount, nil
			}
		}

		itr = out2.NextShardIterator

		if itr == nil {
			// done - stream has been closed
			// If merged or split, then pass childShardIds back to caller.
			return "", handledCount, &ShardClosedErr{ChildShardIds: getChildIds(out2)}
		}

		// Check if we've caught up with the tip of the stream.
		if out2.MillisBehindLatest == nil {
			// shouldn't happen
			return "", handledCount, fmt.Errorf("millis behind latest is nil")
		}
		if *out2.MillisBehindLatest == 0 {
			// Caught up to the tip of the stream - return
			return processedSeqNo, handledCount, nil
		}

		// Still behind the tip of the stream, so continue calling GetRecords.

		// The AWS rate limit is 5 calls per second per shard.
		// The Kinesis Client Library (KCL) defaults to polling once per second.
		time.Sleep(time.Until(lastCallAt.Add(c.GetRecordPauseTime)))
	}
}

func (c *Consumer) callHandler(ctx context.Context, r Record) error {
	return c.Handler(ctx, r)
}

func getChildIds(out *kinesis.GetRecordsOutput) []string {
	if out.ChildShards == nil {
		return nil
	}

	ids := make([]string, 0, len(out.ChildShards))
	for _, cs := range out.ChildShards {
		if cs.ShardId == nil {
			continue
		}
		ids = append(ids, *cs.ShardId)
	}
	return ids
}

// ShardClosedErr is a sentinel error returned by pollShard when the shard has been closed. This happens due to
// the shard being merged or split. Child shard IDs are returned in the error.
type ShardClosedErr struct {
	ChildShardIds []string
}

func (e *ShardClosedErr) Error() string { return "kinesis shard closed" }

var ErrShardExpired = errors.New("kinesis shard expired")

var ErrShardConsumed = errors.New("kinesis shard consumed - split or merge")

func deref[T any](x *T) T {
	var zero T
	if x == nil {
		return zero
	}
	return *x
}
