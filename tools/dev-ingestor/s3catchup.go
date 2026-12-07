package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"golang.org/x/sync/errgroup"
)

// s3API is the subset of [s3.Client] used here.
type s3API interface {
	ListBuckets(ctx context.Context, in *s3.ListBucketsInput, opts ...func(*s3.Options)) (*s3.ListBucketsOutput, error)
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

const hourLayout = "2006/01/02/15/"

// catchUpTarget is where the S3 catch-up stores records, and how it remembers which objects it has stored.
type catchUpTarget interface {
	Done(key string) bool
	// StoreObject stores one object's records and marks its key done.
	StoreObject(key string, arrival time.Time, records [][]byte) error
}

// fileTarget stores records in the day files and progress in .state.json.
type fileTarget struct {
	state    *s3State
	files    *dayWriter
	keepDays int
}

func (t *fileTarget) Done(key string) bool { return t.state.Done(key) }

func (t *fileTarget) StoreObject(key string, arrival time.Time, records [][]byte) error {
	if err := t.files.Append(arrival, records); err != nil {
		return err
	}
	return t.state.MarkDone(key, arrival, t.keepDays, time.Now())
}

// catchUpFromS3 copies every Firehose object that arrived from opt.since's hour up to opt.until's hour into
// target, skipping objects already copied. It returns the newest LastModified of the objects in the range,
// copied now or before, or zero if there are none.
//
// Firehose keys are <prefix>yyyy/MM/dd/HH/<name> by arrival hour, which sort in time order, so the listing
// starts at since's hour and stops at the first key past until's hour.
func catchUpFromS3(
	ctx context.Context,
	log *slog.Logger,
	client s3API,
	bucket string,
	src source,
	opt options,
	target catchUpTarget,
) (time.Time, error) {
	startAfter := src.prefix + opt.since.UTC().Truncate(time.Hour).Format(hourLayout)
	endBefore := src.prefix + opt.until.UTC().Truncate(time.Hour).Add(time.Hour).Format(hourLayout)
	log.Info("S3 catch-up", "bucket", bucket, "since", opt.since, "until", opt.until)

	var (
		mutex   sync.Mutex
		newest  time.Time
		copied  int
		records int
		skipped int
		// upTo is the latest arrival hour among the objects copied so far. Objects are fetched in parallel,
		// so a few earlier ones may still be in flight.
		upTo time.Time
	)

	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(opt.parallel)

	in := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), StartAfter: aws.String(startAfter)}
	if src.prefix != "" {
		in.Prefix = aws.String(src.prefix)
	}
	paginator := s3.NewListObjectsV2Paginator(client, in)

listing:
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(gctx)
		if err != nil {
			_ = group.Wait()
			return time.Time{}, fmt.Errorf("list s3://%s: %w", bucket, err)
		}
		for _, obj := range page.Contents {
			key := aws.ToString(obj.Key)
			if key >= endBefore {
				break listing
			}
			arrival, ok := arrivalHour(key, src.prefix)
			if !ok {
				continue // not a Firehose object, e.g. an error output folder
			}

			mutex.Lock()
			if t := aws.ToTime(obj.LastModified); t.After(newest) {
				newest = t
			}
			mutex.Unlock()

			if target.Done(key) {
				mutex.Lock()
				skipped++
				mutex.Unlock()
				continue
			}

			group.Go(func() error {
				n, err := copyObject(gctx, log, client, bucket, key, arrival, target)
				if err != nil {
					return err
				}
				mutex.Lock()
				defer mutex.Unlock()
				copied++
				records += n
				if arrival.After(upTo) {
					upTo = arrival
				}
				if copied%50 == 0 {
					log.Info("S3 catch-up progress", "objects", copied, "records", records,
						"upTo", upTo.Format("2006-01-02 15:00Z"))
				}
				return nil
			})
		}
	}

	if err := group.Wait(); err != nil {
		return time.Time{}, err
	}

	log.Info("S3 catch-up done",
		"objects", copied, "records", records, "alreadyCopied", skipped,
		"newestObject", newest, "behind", time.Since(newest).Round(time.Second))
	return newest, nil
}

// copyObject stores one Firehose object's records in target, in one call.
func copyObject(
	ctx context.Context,
	log *slog.Logger,
	client s3API,
	bucket, key string,
	arrival time.Time,
	target catchUpTarget,
) (int, error) {
	out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return 0, fmt.Errorf("get s3://%s/%s: %w", bucket, key, err)
	}
	data, err := io.ReadAll(out.Body)
	_ = out.Body.Close()
	if err != nil {
		return 0, fmt.Errorf("read s3://%s/%s: %w", bucket, key, err)
	}

	// The archives are configured uncompressed, but cope if that changes.
	if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return 0, fmt.Errorf("gunzip s3://%s/%s: %w", bucket, key, err)
		}
		if data, err = io.ReadAll(zr); err != nil {
			return 0, fmt.Errorf("gunzip s3://%s/%s: %w", bucket, key, err)
		}
	}

	records, err := splitJSONValues(data)
	if err != nil {
		// Keep what parsed: one bad record shouldn't stop the catch-up.
		log.Warn("malformed JSON in S3 object; kept the records before it", "key", key, "kept", len(records), "error", err)
	}
	if err := target.StoreObject(key, arrival, records); err != nil {
		return 0, err
	}
	return len(records), nil
}

// arrivalHour reads the arrival hour from a Firehose key, <prefix>yyyy/MM/dd/HH/<name>.
func arrivalHour(key, prefix string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok || len(rest) <= len(hourLayout) {
		return time.Time{}, false
	}
	t, err := time.Parse(hourLayout, rest[:len(hourLayout)])
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// splitJSONValues splits Firehose output, JSON values written back to back with no delimiter (or with
// whitespace between them), into one compact value each, so each fits on one line. On malformed input it
// returns the values before the error, and the error.
func splitJSONValues(data []byte) ([][]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var values [][]byte
	for {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			return values, nil
		}
		if err != nil {
			return values, err
		}
		compact, err := compactJSON(raw)
		if err != nil {
			return values, err
		}
		values = append(values, compact)
	}
}

func compactJSON(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
