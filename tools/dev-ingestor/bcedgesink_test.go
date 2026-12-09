package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func TestParseMQTTTopic(t *testing.T) {
	for _, tc := range []struct {
		in, path, device, topic string
		ok                      bool
	}{
		{"bcedgeapp/pub/bcedge-dignam/telemetry", "pub/bcedge-dignam/telemetry", "bcedge-dignam", "telemetry", true},
		{"bcedgeapp/pub/dev/a/b", "pub/dev/a/b", "dev", "a/b", true},
		{"bcedgeapp/pub/dev", "", "", "", false},
		{"bcedgeapp/pub/dev/", "", "", "", false},
		{"bcedgeapp/sub/dev/telemetry", "", "", "", false},
		{"other/pub/dev/telemetry", "", "", "", false},
		{"", "", "", "", false},
	} {
		path, device, topic, ok := parseMQTTTopic(tc.in)
		if path != tc.path || device != tc.device || topic != tc.topic || ok != tc.ok {
			t.Errorf("parseMQTTTopic(%q) = %q, %q, %q, %v", tc.in, path, device, topic, ok)
		}
	}
}

// Records in the shape of the 2026-12-08 sample (see docs/ingesting-bcedge-into-duckdb.md).
const (
	bcedgeTelemetry = `{"msg":{"time":"2026-12-08T00:48:00.000489306Z","pv":159139970,"stateOfCharge":1},` +
		`"topic":"bcedgeapp/pub/bcedge-rumball-battery/telemetry","ruleProcessedTime":1796690890848}`
	// The same message redelivered 20 s later.
	bcedgeTelemetryAgain = `{"msg":{"time":"2026-12-08T00:48:00.000489306Z","pv":159139970,"stateOfCharge":1},` +
		`"topic":"bcedgeapp/pub/bcedge-rumball-battery/telemetry","ruleProcessedTime":1796690911093}`
	// dvcmetrics spells the time field Time.
	bcedgeMetrics = `{"msg":{"Time":"2026-12-08T00:50:00.000397415Z","HostMetrics":{"UptimeSecs":20974}},` +
		`"topic":"bcedgeapp/pub/bcedge-dignam/dvcmetrics","ruleProcessedTime":1796691000024}`
	// No time in the message: received_time is used.
	bcedgeNoTime     = `{"msg":{"alarms":null},"topic":"bcedgeapp/pub/bcedge-dignam/alarm","ruleProcessedTime":1796691000137}`
	bcedgeBadTopic   = `{"msg":{"time":"2026-12-08T00:47:00Z"},"topic":"bcedgeapp/pub/x","ruleProcessedTime":1796690820039}`
	bcedgeNoRuleTime = `{"msg":{"time":"2026-12-08T00:47:00Z"},"topic":"bcedgeapp/pub/x/telemetry"}`
)

func TestBcedgeSinkCatchUp(t *testing.T) {
	ctx := context.Background()
	sink, err := openBcedgeSink(ctx, testLog, "") // in-memory
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	src := source{name: "bcedge", bucket: "b", buffer: 15 * time.Minute}
	at := func(h, m int) time.Time { return time.Date(2026, 12, 8, h, m, 0, 0, time.UTC) }
	fake := &fakeS3{objects: []fakeObject{
		// Firehose writes the records separated by newlines (the rule's separator).
		{"2026/12/08/00/bcedge-telemetry-s3-delivery-1-a", at(0, 50),
			strings.Join([]string{bcedgeTelemetry, bcedgeMetrics, bcedgeNoTime, bcedgeBadTopic, bcedgeNoRuleTime, "\n"}, "\n")},
		{"2026/12/08/00/bcedge-telemetry-s3-delivery-1-b", at(0, 55), bcedgeTelemetryAgain + "\n"},
	}}
	opt := options{since: at(0, 0), until: at(1, 0), parallel: 2}

	if _, err := catchUpFromS3(ctx, testLog, fake, "b", src, opt, sink); err != nil {
		t.Fatal(err)
	}

	type row struct{ Time, Received, Device, Topic, Path, Payload string }
	var rows []row
	r, err := sink.db.Query(`
		SELECT strftime(time AT TIME ZONE 'UTC', '%Y-%m-%dT%H:%M:%S.%f'),
		       strftime(received_time AT TIME ZONE 'UTC', '%H:%M:%S.%g'),
		       device, topic, mqtt_path, payload::JSON::VARCHAR
		FROM bcedge_telemetry ORDER BY mqtt_path`)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var x row
		if err := r.Scan(&x.Time, &x.Received, &x.Device, &x.Topic, &x.Path, &x.Payload); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, x)
	}
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	// VARIANT stores object keys sorted, so payloads read back with their keys in that order.
	want := []row{
		{"2026-12-08T00:50:00.137000", "00:50:00.137", "bcedge-dignam", "alarm", "pub/bcedge-dignam/alarm",
			`{"alarms":null}`},
		{"2026-12-08T00:50:00.000397", "00:50:00.024", "bcedge-dignam", "dvcmetrics", "pub/bcedge-dignam/dvcmetrics",
			`{"HostMetrics":{"UptimeSecs":20974},"Time":"2026-12-08T00:50:00.000397415Z"}`},
		// The redelivery updated the row: one row, with the later IoT Core time.
		{"2026-12-08T00:48:00.000489", "00:48:31.093", "bcedge-rumball-battery", "telemetry",
			"pub/bcedge-rumball-battery/telemetry",
			`{"pv":159139970,"stateOfCharge":1,"time":"2026-12-08T00:48:00.000489306Z"}`},
	}
	if diff := cmp.Diff(want, rows); diff != "" {
		t.Error(diff)
	}
	if diff := cmp.Diff(map[string]int{"alarm": 1}, sink.noMsgTime); diff != "" {
		t.Errorf("noMsgTime: %s", diff)
	}

	var progress []string
	r, err = sink.db.Query(`SELECT s3_key || '=' || records FROM s3_ingest_progress ORDER BY s3_key`)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var p string
		if err := r.Scan(&p); err != nil {
			t.Fatal(err)
		}
		progress = append(progress, p)
	}
	want2 := []string{"2026/12/08/00/bcedge-telemetry-s3-delivery-1-a=3", "2026/12/08/00/bcedge-telemetry-s3-delivery-1-b=1"}
	if diff := cmp.Diff(want2, progress); diff != "" {
		t.Error(diff)
	}

	// A rerun fetches nothing again.
	fake.gets = nil
	if _, err := catchUpFromS3(ctx, testLog, fake, "b", src, opt, sink); err != nil {
		t.Fatal(err)
	}
	if len(fake.gets) != 0 {
		t.Errorf("rerun fetched %v", fake.gets)
	}
}

func TestBcedgeSinkAppend(t *testing.T) {
	ctx := context.Background()
	sink, err := openBcedgeSink(ctx, testLog, "")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	// Kinesis and S3 overlap: the same record twice, plus one that isn't JSON.
	records := [][]byte{[]byte(bcedgeTelemetry), []byte(`not json`)}
	if err := sink.Append(time.Now(), records); err != nil {
		t.Fatal(err)
	}
	if err := sink.Append(time.Now(), [][]byte{[]byte(bcedgeTelemetry)}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := sink.db.QueryRow(`SELECT count(*) FROM bcedge_telemetry`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("rows = %d, want 1", n)
	}
	// Kinesis records aren't S3 objects, so they don't count as S3 progress.
	if got, err := sink.NewestArrival(ctx); err != nil || !got.IsZero() {
		t.Errorf("NewestArrival = %v, %v; want zero", got, err)
	}
}

func TestBcedgeSinkBatches(t *testing.T) {
	ctx := context.Background()
	sink, err := openBcedgeSink(ctx, testLog, "")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	base := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	record := func(ts time.Time, received int64, v int) []byte {
		return fmt.Appendf(nil, `{"msg":{"time":%q,"v":%d},"topic":"bcedgeapp/pub/dev/telemetry","ruleProcessedTime":%d}`,
			ts.Format(time.RFC3339Nano), v, received)
	}
	// Many objects in one call. The key at base is repeated in later objects, with times differing only in
	// nanoseconds (which the table doesn't keep): the copy IoT Core received last wins, whatever the order.
	var objects []s3Object
	for o := range 30 {
		var records [][]byte
		for i := range 100 {
			records = append(records, record(base.Add(time.Duration(o*100+i)*time.Second), 1000, 1))
		}
		objects = append(objects, s3Object{fmt.Sprintf("k%02d", o), base, records})
	}
	objects[10].records = append(objects[10].records, record(base.Add(999), 3000, 3))
	objects[20].records = append(objects[20].records, record(base.Add(5), 2000, 2))
	if err := sink.StoreObjects(objects); err != nil {
		t.Fatal(err)
	}
	// A later transaction with an older copy doesn't overwrite it either.
	if err := sink.StoreObjects([]s3Object{{"old", base, [][]byte{record(base, 500, 4)}}}); err != nil {
		t.Fatal(err)
	}

	var n, v, objectsDone, progress int
	err = sink.db.QueryRow(`
		SELECT (SELECT count(*) FROM bcedge_telemetry),
		       (SELECT payload.v::INT FROM bcedge_telemetry WHERE time = ?),
		       (SELECT count(*) FROM s3_ingest_progress),
		       (SELECT records FROM s3_ingest_progress WHERE s3_key = 'k10')`, base).Scan(&n, &v, &objectsDone, &progress)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3000 || objectsDone != 31 || progress != 101 {
		t.Errorf("rows = %d, objects done = %d, k10 records = %d; want 3000, 31, 101", n, objectsDone, progress)
	}
	if v != 3 {
		t.Errorf("repeated key kept v=%d, want 3, the copy received last", v)
	}
	if !sink.Done("k29") || !sink.Done("old") {
		t.Error("stored objects not marked done")
	}
}

func TestBcedgeSinkRollsBackFailedObject(t *testing.T) {
	ctx := context.Background()
	sink, err := openBcedgeSink(ctx, testLog, "")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	// The record inserts, then the progress row fails; neither may be committed.
	if _, err := sink.db.Exec(`DROP TABLE s3_ingest_progress`); err != nil {
		t.Fatal(err)
	}
	if err := sink.StoreObjects([]s3Object{{"k", time.Now(), [][]byte{[]byte(bcedgeNoTime)}}}); err == nil {
		t.Fatal("want an error")
	}
	var n int
	if err := sink.db.QueryRow(`SELECT count(*) FROM bcedge_telemetry`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d rows committed, want 0", n)
	}
	if len(sink.noMsgTime) != 0 {
		t.Errorf("noMsgTime counted a rolled-back object: %v", sink.noMsgTime)
	}
}

func TestBcedgeSinkRejectsUnreadableObject(t *testing.T) {
	ctx := context.Background()
	sink, err := openBcedgeSink(ctx, testLog, "")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	// A whole object in a format the sink can't read must fail, not be marked done with no rows.
	records := [][]byte{[]byte(bcedgeBadTopic), []byte(bcedgeNoRuleTime)}
	err = sink.StoreObjects([]s3Object{{"k", time.Now(), records}})
	if err == nil || !strings.Contains(err.Error(), `first record: {"msg"`) {
		t.Fatalf("err = %v; want an error quoting the first record", err)
	}
	if sink.Done("k") {
		t.Error("unreadable object marked done")
	}
}
