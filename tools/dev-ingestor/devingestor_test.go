package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kinesis"
	ktypes "github.com/aws/aws-sdk-go-v2/service/kinesis/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/go-cmp/cmp"
)

var testLog = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestSplitJSONValues(t *testing.T) {
	got, err := splitJSONValues([]byte("{\"a\": 1}{\"b\":\n [1, 2]}\n{\"c\":\"x\"}"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`{"a":1}`, `{"b":[1,2]}`, `{"c":"x"}`}
	if diff := cmp.Diff(want, toStrings(got)); diff != "" {
		t.Error(diff)
	}

	got, err = splitJSONValues([]byte(`{"a":1}{"b":`))
	if err == nil {
		t.Error("want an error for truncated JSON")
	}
	if diff := cmp.Diff([]string{`{"a":1}`}, toStrings(got)); diff != "" {
		t.Error("want the values before the error:", diff)
	}
}

func TestArrivalHour(t *testing.T) {
	tests := []struct {
		key, prefix string
		want        time.Time
		ok          bool
	}{
		{"sunvolt-direct/2026/11/29/04/sunvolt-direct-archive-1-2026-11-29-04-05-00-abc", "sunvolt-direct/",
			time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC), true},
		{"2026/11/29/23/bcedge-telemetry-s3-delivery-1-abc", "", time.Date(2026, 11, 29, 23, 0, 0, 0, time.UTC), true},
		{"sunvolt-direct-errors/2026/11/29/04/x", "sunvolt-direct/", time.Time{}, false},
		{"sunvolt-direct/2026/11/29/04/", "sunvolt-direct/", time.Time{}, false},
		{"errors/2026/11/29/04/x", "", time.Time{}, false},
	}
	for _, tt := range tests {
		got, ok := arrivalHour(tt.key, tt.prefix)
		if ok != tt.ok || !got.Equal(tt.want) {
			t.Errorf("arrivalHour(%q, %q) = %v, %v; want %v, %v", tt.key, tt.prefix, got, ok, tt.want, tt.ok)
		}
	}
}

func TestLatestBackupTime(t *testing.T) {
	dir := t.TempDir()
	latest := filepath.Join(dir, "latest")
	if err := os.Symlink("timescale-20261127T152024Z.dump", latest); err != nil {
		t.Fatal(err)
	}
	got, err := latestBackupTime(latest)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 11, 27, 15, 20, 24, 0, time.UTC); !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}

	if _, err := latestBackupTime(filepath.Join(dir, "missing")); err == nil {
		t.Error("want an error with no backup")
	}
}

func TestParseTime(t *testing.T) {
	for in, want := range map[string]time.Time{
		"2026-11-29":                time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC),
		"2026-11-29T04:30":          time.Date(2026, 11, 29, 4, 30, 0, 0, time.UTC),
		"2026-11-29T17:30:00+13:00": time.Date(2026, 11, 29, 4, 30, 0, 0, time.UTC),
	} {
		got, err := parseTime(in)
		if err != nil || !got.Equal(want) {
			t.Errorf("parseTime(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := parseTime("yesterday"); err == nil {
		t.Error("want an error")
	}
}

func TestDayWriter(t *testing.T) {
	dir := t.TempDir()
	w, err := newDayWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	day1 := time.Date(2026, 11, 25, 23, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)
	mustAppend(t, w, day1, `{"a":1}`, `{"a":2}`)
	mustAppend(t, w, day2, `{"b":1}`)
	mustAppend(t, w, day2, `{"b":2}`)

	if diff := cmp.Diff("{\"b\":1}\n{\"b\":2}\n", readFile(t, filepath.Join(dir, "2026-11-29.jsonl"))); diff != "" {
		t.Error(diff)
	}
	info, err := os.Stat(filepath.Join(dir, "2026-11-29.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode %v, want 0644", info.Mode().Perm())
	}

	// Keep three days back from the 29th: the 26th onwards.
	if err := w.DeleteOlderThan(3, time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"2026-11-29.jsonl"}, listDir(t, dir)); diff != "" {
		t.Error(diff)
	}

	// Writing to a deleted day reopens it.
	mustAppend(t, w, day1, `{"a":3}`)
	if diff := cmp.Diff("{\"a\":3}\n", readFile(t, filepath.Join(dir, "2026-11-25.jsonl"))); diff != "" {
		t.Error(diff)
	}
}

func TestCheckpointStore(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), ".kinesis-checkpoint.json")
	s, err := loadCheckpointStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Empty() || s.Usable(time.Now()) {
		t.Error("a new store should be empty and unusable")
	}
	if err := s.WriteSeqNo(ctx, "c", "stream", "shard-1", "42", false); err != nil {
		t.Fatal(err)
	}

	s, err = loadCheckpointStore(path)
	if err != nil {
		t.Fatal(err)
	}
	seqNo, consumed, err := s.ReadSeqNo(ctx, "c", "stream", "shard-1")
	if err != nil || seqNo != "42" || consumed {
		t.Errorf("ReadSeqNo = %q, %v, %v", seqNo, consumed, err)
	}
	if !s.Usable(time.Now()) {
		t.Error("a fresh checkpoint should be usable")
	}
	if s.Usable(time.Now().Add(71 * time.Hour)) {
		t.Error("a checkpoint near the end of Kinesis retention shouldn't be usable")
	}

	if err := s.Reset(); err != nil {
		t.Fatal(err)
	}
	if !s.Empty() {
		t.Error("want empty after Reset")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("want the file removed after Reset")
	}
}

func TestCatchUpFromS3(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := source{name: "sunvolt", bucket: "b", prefix: "sunvolt-direct/", buffer: 5 * time.Minute}

	at := func(h, m int) time.Time { return time.Date(2026, 11, 28, h, m, 0, 0, time.UTC) }
	fake := &fakeS3{objects: []fakeObject{
		{"sunvolt-direct/2026/11/28/02/x", at(2, 59), `{"too":"early"}`},
		{"sunvolt-direct/2026/11/28/03/a", at(3, 5), `{"n":1}{"n":2}`},
		{"sunvolt-direct/2026/11/28/03/b", at(3, 10), `{"n":3}`},
		{"sunvolt-direct/2026/11/28/23/c", at(23, 55), `{"n":4}`},
		{"sunvolt-direct/2026/11/29/00/d", at(24, 4), `{"n":5}`},
		{"sunvolt-direct/2026/11/29/01/e", at(25, 0), `{"too":"late"}`},
	}}
	opt := options{since: at(3, 30), until: at(24, 30), parallel: 3, keepDays: 30}

	files, err := newDayWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	state, err := loadS3State(filepath.Join(dir, ".state.json"))
	if err != nil {
		t.Fatal(err)
	}

	newest, err := catchUpFromS3(ctx, testLog, fake, "b", src, opt, &fileTarget{state, files, opt.keepDays})
	if err != nil {
		t.Fatal(err)
	}
	if !newest.Equal(at(24, 4)) {
		t.Errorf("newest = %v, want %v", newest, at(24, 4))
	}
	// Objects are written by their arrival hour's day, in whatever order the fetches finish.
	if diff := cmp.Diff([]string{`{"n":1}`, `{"n":2}`, `{"n":3}`, `{"n":4}`}, sortedLines(t, filepath.Join(dir, "2026-11-28.jsonl"))); diff != "" {
		t.Error(diff)
	}
	if diff := cmp.Diff([]string{`{"n":5}`}, sortedLines(t, filepath.Join(dir, "2026-11-29.jsonl"))); diff != "" {
		t.Error(diff)
	}

	// A rerun, with the state reloaded from disk, fetches nothing again but still reports the newest object.
	fake.gets = nil
	state, err = loadS3State(filepath.Join(dir, ".state.json"))
	if err != nil {
		t.Fatal(err)
	}
	newest, err = catchUpFromS3(ctx, testLog, fake, "b", src, opt, &fileTarget{state, files, opt.keepDays})
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.gets) != 0 {
		t.Errorf("rerun fetched %v", fake.gets)
	}
	if !newest.Equal(at(24, 4)) {
		t.Errorf("rerun newest = %v", newest)
	}
}

func TestFollowKinesis(t *testing.T) {
	dir := t.TempDir()
	files, err := newDayWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	checkpoints, err := loadCheckpointStore(filepath.Join(dir, ".kinesis-checkpoint.json"))
	if err != nil {
		t.Fatal(err)
	}

	arrival := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)
	fake := &fakeKinesis{records: []ktypes.Record{
		kinesisRecord("1", `{"n": 1}`, arrival),
		kinesisRecord("2", "not json", arrival),
		kinesisRecord("3", `{"n": 3}`, arrival),
	}}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() {
		done <- followKinesis(ctx, testLog, fake, source{name: "sunvolt", stream: "s"}, arrival, checkpoints, files, 30)
	}()

	path := filepath.Join(dir, "2026-11-29.jsonl")
	waitFor(t, func() bool { s, _ := os.ReadFile(path); return strings.Count(string(s), "\n") == 2 })
	cancel()
	<-done

	if diff := cmp.Diff("{\"n\":1}\n{\"n\":3}\n", readFile(t, path)); diff != "" {
		t.Error(diff)
	}
	seqNo, _, err := checkpoints.ReadSeqNo(context.Background(), consumerName, "s", "shard-0")
	if err != nil || seqNo != "3" {
		t.Errorf("checkpoint = %q, %v; want 3", seqNo, err)
	}
	if fake.startedAt() != arrival {
		t.Errorf("started at %v, want %v", fake.startedAt(), arrival)
	}
}

// --- fakes and helpers ---

type fakeObject struct {
	key          string
	lastModified time.Time
	body         string
}

type fakeS3 struct {
	objects []fakeObject // sorted by key
	mutex   sync.Mutex
	gets    []string
}

func (f *fakeS3) ListBuckets(context.Context, *s3.ListBucketsInput, ...func(*s3.Options)) (*s3.ListBucketsOutput, error) {
	return &s3.ListBucketsOutput{}, nil
}

// ListObjectsV2 returns one object per page, to exercise paging.
func (f *fakeS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	after := aws.ToString(in.StartAfter)
	if in.ContinuationToken != nil {
		after = *in.ContinuationToken
	}
	for i, o := range f.objects {
		if o.key <= after || !strings.HasPrefix(o.key, aws.ToString(in.Prefix)) {
			continue
		}
		out := &s3.ListObjectsV2Output{
			Contents: []s3types.Object{{Key: aws.String(o.key), LastModified: aws.Time(o.lastModified)}},
		}
		if i < len(f.objects)-1 {
			out.IsTruncated = aws.Bool(true)
			out.NextContinuationToken = aws.String(o.key)
		}
		return out, nil
	}
	return &s3.ListObjectsV2Output{}, nil
}

func (f *fakeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.gets = append(f.gets, aws.ToString(in.Key))
	for _, o := range f.objects {
		if o.key == aws.ToString(in.Key) {
			return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader(o.body))}, nil
		}
	}
	return nil, &s3types.NoSuchKey{}
}

// fakeKinesis is a one-shard stream whose sequence numbers are the records' 1-based positions.
type fakeKinesis struct {
	records []ktypes.Record
	mutex   sync.Mutex
	startAt time.Time
}

func (f *fakeKinesis) startedAt() time.Time {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.startAt
}

func (f *fakeKinesis) ListShards(context.Context, *kinesis.ListShardsInput, ...func(*kinesis.Options)) (*kinesis.ListShardsOutput, error) {
	return &kinesis.ListShardsOutput{Shards: []ktypes.Shard{{ShardId: aws.String("shard-0")}}}, nil
}

func (f *fakeKinesis) GetShardIterator(_ context.Context, in *kinesis.GetShardIteratorInput, _ ...func(*kinesis.Options)) (*kinesis.GetShardIteratorOutput, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	next := 0
	switch in.ShardIteratorType {
	case ktypes.ShardIteratorTypeAtTimestamp:
		f.startAt = aws.ToTime(in.Timestamp)
	case ktypes.ShardIteratorTypeAfterSequenceNumber:
		next, _ = strconv.Atoi(aws.ToString(in.StartingSequenceNumber))
	}
	return &kinesis.GetShardIteratorOutput{ShardIterator: aws.String(strconv.Itoa(next))}, nil
}

func (f *fakeKinesis) GetRecords(_ context.Context, in *kinesis.GetRecordsInput, _ ...func(*kinesis.Options)) (*kinesis.GetRecordsOutput, error) {
	next, _ := strconv.Atoi(aws.ToString(in.ShardIterator))
	return &kinesis.GetRecordsOutput{
		Records:            f.records[next:],
		NextShardIterator:  aws.String(strconv.Itoa(len(f.records))),
		MillisBehindLatest: aws.Int64(0),
	}, nil
}

func kinesisRecord(seqNo, data string, arrival time.Time) ktypes.Record {
	return ktypes.Record{
		SequenceNumber:              aws.String(seqNo),
		PartitionKey:                aws.String("p"),
		Data:                        []byte(data),
		ApproximateArrivalTimestamp: aws.Time(arrival),
	}
}

func mustAppend(t *testing.T, w *dayWriter, arrival time.Time, records ...string) {
	t.Helper()
	var bs [][]byte
	for _, r := range records {
		bs = append(bs, []byte(r))
	}
	if err := w.Append(arrival, bs); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func sortedLines(t *testing.T, path string) []string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(readFile(t, path), "\n"), "\n")
	slices.Sort(lines)
	return lines
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func toStrings(bs [][]byte) []string {
	var ss []string
	for _, b := range bs {
		ss = append(ss, string(bytes.Clone(b)))
	}
	return ss
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// batchTarget records the StoreObjects calls, failing from the failAt'th one (1-based) if failAt > 0.
type batchTarget struct {
	failAt int
	mutex  sync.Mutex
	calls  []int
	keys   []string
}

func (b *batchTarget) Done(string) bool { return false }

func (b *batchTarget) StoreObjects(objects []s3Object) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	b.calls = append(b.calls, len(objects))
	if b.failAt > 0 && len(b.calls) >= b.failAt {
		return errors.New("write failed")
	}
	for _, obj := range objects {
		b.keys = append(b.keys, obj.key)
	}
	return nil
}

func TestCatchUpBatchesObjects(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	var objects []fakeObject
	for i := range maxBatchObjects*2 + 50 {
		objects = append(objects, fakeObject{fmt.Sprintf("2026/12/08/00/o%04d", i), at, `{"a":1}`})
	}
	src := source{name: "bcedge", bucket: "b"}
	opt := options{since: at, until: at, parallel: 8}

	target := &batchTarget{}
	if _, err := catchUpFromS3(ctx, testLog, &fakeS3{objects: objects}, "b", src, opt, target); err != nil {
		t.Fatal(err)
	}
	if len(target.keys) != len(objects) {
		t.Errorf("stored %d objects, want %d", len(target.keys), len(objects))
	}
	for _, n := range target.calls {
		if n > maxBatchObjects {
			t.Errorf("a batch of %d objects; the limit is %d", n, maxBatchObjects)
		}
	}

	// A failed write stops the catch-up with its error, rather than hanging the fetchers.
	failing := &batchTarget{failAt: 2}
	_, err := catchUpFromS3(ctx, testLog, &fakeS3{objects: objects}, "b", src, opt, failing)
	if err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Errorf("err = %v; want the write error", err)
	}
}
