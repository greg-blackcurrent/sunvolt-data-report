package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// source is one telemetry source: where its Firehose archive is in S3, and which Kinesis stream feeds it.
type source struct {
	name string

	// bucket is the archive bucket's name. bucketContains looks it up instead, for buckets whose name ends in
	// a random suffix that differs between environments.
	bucket         string
	bucketContains string

	// prefix is the Firehose prefix in front of the yyyy/MM/dd/HH/ arrival-hour folders. Empty when Firehose
	// uses its default layout at the bucket root.
	prefix string

	stream string

	// buffer is the Firehose buffering interval: how long a record can wait before it reaches S3.
	buffer time.Duration
}

// Infrastructure: compositions/platform/modules/ingestion/main.tf (sunvolt-direct-archive, default
// buffering) and compositions/platform/modules/iot-core/main.tf (bcedge-telemetry-s3-delivery).
var sources = []source{
	{
		name:   "sunvolt",
		bucket: "sunvolt-archive-ju8iphxzh6kf9tdg",
		prefix: "sunvolt-direct/",
		stream: "sunvolt-direct-ingest",
		buffer: 5 * time.Minute,
	},
	{
		name:           "bcedge",
		bucketContains: "bcedge-firehose-telemetry-",
		prefix:         "",
		stream:         "bcedge",
		buffer:         15 * time.Minute,
	},
}

func parseSources(arg string) ([]source, error) {
	if arg == "all" {
		return sources, nil
	}
	for _, s := range sources {
		if s.name == arg {
			return []source{s}, nil
		}
	}
	return nil, fmt.Errorf("unknown source %q: want sunvolt, bcedge or all", arg)
}

func (s source) resolveBucket(ctx context.Context, client s3API) (string, error) {
	if s.bucket != "" {
		return s.bucket, nil
	}
	out, err := client.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil {
		return "", fmt.Errorf("list buckets to find the %s archive: %w", s.name, err)
	}
	var found []string
	for _, b := range out.Buckets {
		if b.Name != nil && strings.Contains(*b.Name, s.bucketContains) {
			found = append(found, *b.Name)
		}
	}
	if len(found) != 1 {
		return "", fmt.Errorf("want one bucket matching %q, found %v; check your AWS profile", s.bucketContains, found)
	}
	return found[0], nil
}
