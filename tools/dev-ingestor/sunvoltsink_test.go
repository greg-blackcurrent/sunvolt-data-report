package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func TestSunvoltSinkCatchUp(t *testing.T) {
	ctx := context.Background()
	sink, err := openSunvoltSink(ctx, testLog, "") // in-memory
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	// A battery the system table already knows, with details a placeholder must not overwrite.
	if _, err := sink.db.Exec(`INSERT INTO system VALUES ('BAT-KNOWN', '2024-03-15T08:30:00Z', 'CUST-1')`); err != nil {
		t.Fatal(err)
	}
	sink.known["BAT-KNOWN"] = true

	src := source{name: "sunvolt", bucket: "b", prefix: "sunvolt-direct/", buffer: 5 * time.Minute}
	at := func(h, m int) time.Time { return time.Date(2026, 11, 28, h, m, 0, 0, time.UTC) }
	known1 := `{"BatteryId":"BAT-KNOWN","DateMeasured":"2026-11-28T03:00:30.2425589+00:00","StateOfCharge":51.5}`
	known2 := `{"BatteryId":"BAT-KNOWN","DateMeasured":"2026-11-28T03:05:30+00:00","StateOfCharge":52}`
	unknown := `{"BatteryId":"BAT-NEW","DateMeasured":"2026-11-28T03:01:00+00:00","StateOfCharge":10}`
	noID := `{"DateMeasured":"2026-11-28T03:02:00+00:00"}`
	fake := &fakeS3{objects: []fakeObject{
		{"sunvolt-direct/2026/11/28/03/a", at(3, 5), known1 + unknown + noID},
		// known1 again: S3 and Kinesis overlap, and Firehose can deliver a record twice.
		{"sunvolt-direct/2026/11/28/03/b", at(3, 10), known2 + known1},
	}}
	opt := options{since: at(3, 0), until: at(4, 0), parallel: 2}

	newest, err := catchUpFromS3(ctx, testLog, fake, "b", src, opt, sink)
	if err != nil {
		t.Fatal(err)
	}
	if !newest.Equal(at(3, 10)) {
		t.Errorf("newest = %v, want %v", newest, at(3, 10))
	}

	// One row per (battery, time); the record with no battery ID is skipped.
	type row struct{ ID, Measured, Payload string }
	var rows []row
	r, err := sink.db.Query(`
		SELECT battery_id, strftime(date_measured AT TIME ZONE 'UTC', '%Y-%m-%dT%H:%M:%S.%f'), payload::JSON::VARCHAR
		FROM inverter_data ORDER BY battery_id, date_measured`)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var x row
		if err := r.Scan(&x.ID, &x.Measured, &x.Payload); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, x)
	}
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	want := []row{
		{"BAT-KNOWN", "2026-11-28T03:00:30.242558", `{"BatteryId":"BAT-KNOWN","DateMeasured":"2026-11-28T03:00:30.2425589+00:00","StateOfCharge":51.5}`},
		{"BAT-KNOWN", "2026-11-28T03:05:30.000000", `{"BatteryId":"BAT-KNOWN","DateMeasured":"2026-11-28T03:05:30+00:00","StateOfCharge":52}`},
		{"BAT-NEW", "2026-11-28T03:01:00.000000", `{"BatteryId":"BAT-NEW","DateMeasured":"2026-11-28T03:01:00+00:00","StateOfCharge":10}`},
	}
	if diff := cmp.Diff(want, rows); diff != "" {
		t.Error(diff)
	}

	// The unknown battery gets a placeholder; the known one keeps its details.
	type system struct {
		ID      string
		Created *time.Time
		Name    *string
	}
	var systems []system
	r, err = sink.db.Query(`SELECT battery_id, date_created, name FROM system ORDER BY battery_id`)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var s system
		if err := r.Scan(&s.ID, &s.Created, &s.Name); err != nil {
			t.Fatal(err)
		}
		systems = append(systems, s)
	}
	if len(systems) != 2 || systems[0].ID != "BAT-KNOWN" || systems[0].Name == nil || *systems[0].Name != "CUST-1" ||
		systems[1].ID != "BAT-NEW" || systems[1].Created != nil || systems[1].Name != nil {
		t.Errorf("systems = %+v; want BAT-KNOWN unchanged and a BAT-NEW placeholder", systems)
	}

	// Both objects are recorded, with the number of rows each stored.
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
	if diff := cmp.Diff([]string{"sunvolt-direct/2026/11/28/03/a=2", "sunvolt-direct/2026/11/28/03/b=2"}, progress); diff != "" {
		t.Error(diff)
	}
	if got, err := sink.NewestArrival(ctx); err != nil || !got.Equal(at(3, 0)) {
		t.Errorf("NewestArrival = %v, %v; want %v", got, err, at(3, 0))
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

func TestSunvoltSinkRollsBackFailedObject(t *testing.T) {
	ctx := context.Background()
	sink, err := openSunvoltSink(ctx, testLog, "")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	// The record inserts, then the progress row fails; neither may be committed.
	if _, err := sink.db.Exec(`DROP TABLE s3_ingest_progress`); err != nil {
		t.Fatal(err)
	}
	record := []byte(`{"BatteryId":"BAT-1","DateMeasured":"2026-11-28T03:00:00Z"}`)
	if err := sink.StoreObjects([]s3Object{{"k", time.Now(), [][]byte{record}}}); err == nil {
		t.Fatal("want an error")
	}
	var n int
	if err := sink.db.QueryRow(`SELECT (SELECT count(*) FROM inverter_data) + (SELECT count(*) FROM system)`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d rows committed, want 0", n)
	}
	if sink.known["BAT-1"] {
		t.Error("rolled-back placeholder is marked known")
	}
}

func TestSunvoltSinkAppend(t *testing.T) {
	ctx := context.Background()
	sink, err := openSunvoltSink(ctx, testLog, "")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	records := [][]byte{
		[]byte(`{"batteryId":"BAT-1","dateMeasured":"2026-11-28T03:00:00Z","v":1}`), // camelCase works too
		// The sunvolt-direct stream's shape: the measurement time is Date.
		[]byte(`{"CustomerNumber":"C","BatteryId":"BAT-2","Date":"2026-12-07T00:59:33Z","ReceivedDate":"2026-12-07T00:59:58Z","v":1}`),
		[]byte(`not json`),
	}
	if err := sink.Append(time.Now(), records); err != nil {
		t.Fatal(err)
	}
	var got []string
	r, err := sink.db.Query(`
		SELECT battery_id || ' ' || strftime(date_measured AT TIME ZONE 'UTC', '%Y-%m-%dT%H:%M:%S')
		FROM inverter_data WHERE payload.v::INT = 1 ORDER BY battery_id`)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var x string
		if err := r.Scan(&x); err != nil {
			t.Fatal(err)
		}
		got = append(got, x)
	}
	if diff := cmp.Diff([]string{"BAT-1 2026-11-28T03:00:00", "BAT-2 2026-12-07T00:59:33"}, got); diff != "" {
		t.Error(diff)
	}
	// Kinesis records aren't S3 objects, so they don't count as S3 progress.
	if got, err := sink.NewestArrival(ctx); err != nil || !got.IsZero() {
		t.Errorf("NewestArrival = %v, %v; want zero", got, err)
	}
}

func TestDuckDBTakesOneSource(t *testing.T) {
	err := run([]string{"all", "--duckdb", "x.duckdb", "--since", "2026-11-28"})
	if err == nil || !strings.Contains(err.Error(), "--duckdb takes one source") {
		t.Errorf("err = %v", err)
	}
}

func TestDuckDBRefusesOtherSourcesDatabase(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ created, opened string }{{"sunvolt", "bcedge"}, {"bcedge", "sunvolt"}} {
		path := t.TempDir() + "/" + tc.created + ".duckdb"
		sink, err := openDBSink(ctx, source{name: tc.created}, path)
		if err != nil {
			t.Fatal(err)
		}
		if err := sink.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = openDBSink(ctx, source{name: tc.opened}, path)
		if err == nil || !strings.Contains(err.Error(), "belongs to another source") {
			t.Errorf("%s database opened for %s: err = %v", tc.created, tc.opened, err)
		}
	}
}

func TestSunvoltSinkRejectsUnreadableObject(t *testing.T) {
	ctx := context.Background()
	sink, err := openSunvoltSink(ctx, testLog, "")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	// A whole object in a format the sink can't read must fail, not be marked done with no rows.
	records := [][]byte{[]byte(`{"deviceId":"X","ts":1}`), []byte(`{"deviceId":"Y","ts":2}`)}
	err = sink.StoreObjects([]s3Object{{"k", time.Now(), records}})
	if err == nil || !strings.Contains(err.Error(), `first record: {"deviceId":"X"`) {
		t.Fatalf("err = %v; want an error quoting the first record", err)
	}
	if sink.Done("k") {
		t.Error("unreadable object marked done")
	}
}

func TestSunvoltSinkSkipsRecordsCoveredByAPI(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/test.duckdb"

	// sunvoltarchiver stored API readings for BAT-1 up to 13:00:00.25, and its request window ran on to
	// 13:02. Only the readings themselves count as covered.
	setup, err := openSunvoltSink(ctx, testLog, path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = setup.db.Exec(`
		CREATE TABLE ingest_progress (battery_id TEXT PRIMARY KEY, completed_through TIMESTAMPTZ NOT NULL);
		INSERT INTO ingest_progress VALUES ('BAT-1', '2026-10-22T13:02:00Z');
		INSERT INTO system (battery_id) VALUES ('BAT-1');
		INSERT INTO inverter_data VALUES
			('BAT-1', '2026-10-22T12:59:30.25Z', '{"BatteryId":"BAT-1","DateMeasured":"2026-10-22T12:59:30.25Z"}'::JSON::VARIANT),
			('BAT-1', '2026-10-22T13:00:00.25Z', '{"BatteryId":"BAT-1","DateMeasured":"2026-10-22T13:00:00.25Z"}'::JSON::VARIANT);`)
	if err != nil {
		t.Fatal(err)
	}
	if err := setup.Close(); err != nil {
		t.Fatal(err)
	}

	sink, err := openSunvoltSink(ctx, testLog, path)
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	records := [][]byte{
		[]byte(`{"BatteryId":"BAT-1","Date":"2026-10-22T13:00:00Z"}`), // the last API reading, truncated
		[]byte(`{"BatteryId":"BAT-1","Date":"2026-10-22T13:00:01Z"}`), // the same reading, rounded up
		[]byte(`{"BatteryId":"BAT-1","Date":"2026-10-22T13:00:30Z"}`), // after the last API reading
		[]byte(`{"BatteryId":"BAT-1","Date":"2026-10-22T13:01:00Z"}`), // inside the request window: kept
		[]byte(`{"BatteryId":"BAT-2","Date":"2026-10-22T12:00:00Z"}`), // no API data for BAT-2
	}
	if err := sink.StoreObjects([]s3Object{{"a", time.Now(), records}}); err != nil {
		t.Fatal(err)
	}
	var got []string
	r, err := sink.db.Query(`
		SELECT battery_id || ' ' || strftime(date_measured AT TIME ZONE 'UTC', '%H:%M:%S')
		FROM inverter_data WHERE payload.Date IS NOT NULL ORDER BY battery_id, date_measured`)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var x string
		if err := r.Scan(&x); err != nil {
			t.Fatal(err)
		}
		got = append(got, x)
	}
	if diff := cmp.Diff([]string{"BAT-1 13:00:30", "BAT-1 13:01:00", "BAT-2 12:00:00"}, got); diff != "" {
		t.Error(diff)
	}

	// An object made up entirely of covered records is fine: it's marked done, not treated as unreadable.
	covered := [][]byte{[]byte(`{"BatteryId":"BAT-1","Date":"2026-10-22T06:00:00Z"}`)}
	if err := sink.StoreObjects([]s3Object{{"b", time.Now(), covered}}); err != nil {
		t.Fatalf("all-covered object: %v", err)
	}
	if !sink.Done("b") {
		t.Error("all-covered object not marked done")
	}
}

func TestSunvoltSinkBatches(t *testing.T) {
	ctx := context.Background()
	sink, err := openSunvoltSink(ctx, testLog, "")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	// More records than one upsert batch, plus a key repeated in the same object: the last record wins.
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var records [][]byte
	for i := range upsertBatchSize*2 + 7 {
		ts := base.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
		records = append(records, []byte(`{"BatteryId":"BAT-1","Date":"`+ts+`","v":1}`))
	}
	records = append(records, []byte(`{"BatteryId":"BAT-1","Date":"`+base.Format(time.RFC3339)+`","v":2}`))
	if err := sink.StoreObjects([]s3Object{{"k", time.Now(), records}}); err != nil {
		t.Fatal(err)
	}

	var n, v, progress int
	err = sink.db.QueryRow(`
		SELECT (SELECT count(*) FROM inverter_data),
		       (SELECT payload.v::INT FROM inverter_data WHERE date_measured = ?),
		       (SELECT records FROM s3_ingest_progress WHERE s3_key = 'k')`, base).Scan(&n, &v, &progress)
	if err != nil {
		t.Fatal(err)
	}
	if want := upsertBatchSize*2 + 7; n != want || progress != want {
		t.Errorf("rows = %d, progress records = %d; want %d", n, progress, want)
	}
	if v != 2 {
		t.Errorf("repeated key kept v=%d, want the last record's 2", v)
	}
}
