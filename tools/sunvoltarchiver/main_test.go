package main

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWindows(t *testing.T) {
	start := time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC)
	end := start.Add(9 * time.Hour)

	got := windows(start, end, 4*time.Hour)
	want := [][2]time.Time{
		{start, start.Add(4 * time.Hour)},
		{start.Add(4 * time.Hour), start.Add(8 * time.Hour)},
		{start.Add(8 * time.Hour), end}, // final window clamped to end
	}
	if len(got) != len(want) {
		t.Fatalf("got %d windows, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if !got[i][0].Equal(want[i][0]) || !got[i][1].Equal(want[i][1]) {
			t.Errorf("window %d = [%s,%s], want [%s,%s]", i,
				got[i][0], got[i][1], want[i][0], want[i][1])
		}
	}
}

func TestWindowsExactMultiple(t *testing.T) {
	start := time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)
	end := start.Add(8 * time.Hour)

	got := windows(start, end, 4*time.Hour)
	if len(got) != 2 {
		t.Fatalf("got %d windows, want 2: %v", len(got), got)
	}
	if !got[1][1].Equal(end) {
		t.Errorf("final window end = %s, want %s", got[1][1], end)
	}
}

func TestFetchWindow(t *testing.T) {
	start := time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Hour)

	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++

		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
		if got := r.Header.Get("Authorization"); got != wantAuth {
			t.Errorf("Authorization = %q, want %q", got, wantAuth)
		}

		q := r.URL.Query()
		if got := q.Get("SystemId"); got != "SYS-1" {
			t.Errorf("SystemId = %q, want SYS-1", got)
		}
		if got := q.Get("StartDate"); got != "2026-10-22T09:00:00.000Z" {
			t.Errorf("StartDate = %q", got)
		}
		if got := q.Get("EndDate"); got != "2026-10-22T11:00:00.000Z" {
			t.Errorf("EndDate = %q", got)
		}

		// First call rate-limits; retry succeeds.
		if calls == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"dateMeasured":"2026-10-22T09:00:00Z","gridWattage":1.5},{"dateMeasured":"2026-10-22T09:05:00Z"}]`))
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL, Username: "user", Password: "pass"}
	got, err := fetchWindow(context.Background(), srv.Client(), cfg, "SYS-1", start, end)
	if err != nil {
		t.Fatalf("fetchWindow: %v", err)
	}
	if calls != 2 {
		t.Errorf("server calls = %d, want 2 (429 then 200)", calls)
	}
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2", len(got))
	}
	// Raw entry text must be preserved verbatim.
	want0 := `{"dateMeasured":"2026-10-22T09:00:00Z","gridWattage":1.5}`
	if string(got[0]) != want0 {
		t.Errorf("entry[0] = %s, want %s", got[0], want0)
	}
}

func TestIngest(t *testing.T) {
	// Build a server that serves a 2-element array for the first window and an
	// empty array afterward, so ingest from (now-1h) covers a single non-empty
	// request regardless of exact timing.
	entry1 := `{"dateMeasured":"2026-10-22T09:00:00Z","gridWattage":1.5}`
	entry2 := `{"dateMeasured":"2026-10-22T09:05:00Z","gridWattage":2.5}`
	var served bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if served {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		served = true
		_, _ = w.Write([]byte("[" + entry1 + "," + entry2 + "]"))
	}))
	defer srv.Close()

	ctx := context.Background()
	db, err := OpenDB(ctx, "") // in-memory DuckDB
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer db.Close()

	cfg := Config{BaseURL: srv.URL, Username: "user", Password: "pass"}
	start := time.Now().UTC().Add(-1 * time.Hour)

	if err := Ingest(ctx, db, srv.Client(), cfg, "BAT-1", start, 4); err != nil {
		t.Fatalf("Ingest: %v", err)
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM inverter_data`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2 {
		t.Fatalf("row count = %d, want 2", count)
	}

	var payload string
	var dm time.Time
	err = db.QueryRowContext(ctx,
		`SELECT date_measured, payload::JSON::VARCHAR FROM inverter_data WHERE battery_id = 'BAT-1' ORDER BY date_measured LIMIT 1`).
		Scan(&dm, &payload)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if payload != entry1 {
		t.Errorf("payload = %s, want %s", payload, entry1)
	}
	if want := time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC); !dm.Equal(want) {
		t.Errorf("dateMeasured = %s, want %s", dm, want)
	}

	// Re-ingesting the same window overwrites rather than duplicating.
	served = false
	if err := Ingest(ctx, db, srv.Client(), cfg, "BAT-1", start, 4); err != nil {
		t.Fatalf("re-Ingest: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM inverter_data`).Scan(&count); err != nil {
		t.Fatalf("count after re-ingest: %v", err)
	}
	if count != 2 {
		t.Errorf("row count after re-ingest = %d, want 2 (overwrite, not duplicate)", count)
	}
}

func TestIngestSystem(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"fleetProperties": [
				{"batteryId": "BAT-1", "dateCreated": "2024-03-15T08:30:00Z", "customerNumber": "CUST-1"},
				{"batteryId": "BAT-2", "dateCreated": "2025-01-02T00:00:00Z", "customerNumber": "CUST-2"}
			],
			"hasError": false
		}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	db, err := OpenDB(ctx, "")
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer db.Close()

	cfg := Config{BaseURL: srv.URL, Username: "user", Password: "pass"}
	systems, err := IngestSystem(ctx, db, srv.Client(), cfg)
	if err != nil {
		t.Fatalf("IngestSystem: %v", err)
	}

	// All systems returned in API order; the first is what main() ingests.
	if len(systems) != 2 {
		t.Fatalf("got %d systems, want 2", len(systems))
	}
	if systems[0].BatteryID != "BAT-1" {
		t.Errorf("first batteryID = %q, want BAT-1", systems[0].BatteryID)
	}

	// Both systems persisted.
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM system`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2 {
		t.Errorf("system row count = %d, want 2", count)
	}

	var name string
	var created time.Time
	err = db.QueryRowContext(ctx,
		`SELECT date_created, name FROM system WHERE battery_id = 'BAT-1'`).Scan(&created, &name)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if name != "CUST-1" {
		t.Errorf("name = %q, want CUST-1 (CustomerNumber)", name)
	}
	if want := time.Date(2024, 3, 15, 8, 30, 0, 0, time.UTC); !created.Equal(want) {
		t.Errorf("date_created = %s, want %s", created, want)
	}

	// Re-ingest updates in place (no duplicate rows).
	if _, err := IngestSystem(ctx, db, srv.Client(), cfg); err != nil {
		t.Fatalf("re-IngestSystem: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM system`).Scan(&count); err != nil {
		t.Fatalf("count after re-ingest: %v", err)
	}
	if count != 2 {
		t.Errorf("system row count after re-ingest = %d, want 2", count)
	}
}

func TestIngestResumeAfterFailure(t *testing.T) {
	// Server succeeds on the first window, then fails. Ingest should return an
	// error but leave the cursor advanced to the first window's end, so a resume
	// continues from there rather than re-fetching it.
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls >= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		start := r.URL.Query().Get("StartDate")
		_, _ = w.Write([]byte(`[{"dateMeasured":"` + start[:19] + `Z","v":1}]`))
	}))
	defer srv.Close()

	ctx := context.Background()
	db, err := OpenDB(ctx, "")
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer db.Close()

	cfg := Config{BaseURL: srv.URL, Username: "user", Password: "pass"}
	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)

	// 1h windows over a 3h span => 3 windows; the 2nd fetch fails.
	if err := Ingest(ctx, db, srv.Client(), cfg, "BAT-1", start, 1); err == nil {
		t.Fatal("expected Ingest to fail on the second window")
	}

	cursor, ok, err := loadCursor(ctx, db, "BAT-1")
	if err != nil {
		t.Fatalf("loadCursor: %v", err)
	}
	if !ok {
		t.Fatal("expected a cursor after the first window committed")
	}
	if want := start.Add(1 * time.Hour); !cursor.Equal(want) {
		t.Errorf("cursor = %s, want %s (end of first window)", cursor, want)
	}

	// The first window's single row should be present.
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM inverter_data WHERE battery_id = 'BAT-1'`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Errorf("row count = %d, want 1 (only first window stored)", count)
	}
}

func TestIngestAdvancesCursorOnEmptyWindows(t *testing.T) {
	// Every window returns an empty array; the cursor should still advance so
	// resume does not re-fetch empty spans.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	ctx := context.Background()
	db, err := OpenDB(ctx, "")
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer db.Close()

	cfg := Config{BaseURL: srv.URL, Username: "user", Password: "pass"}
	start := time.Now().UTC().Add(-2 * time.Hour)

	if err := Ingest(ctx, db, srv.Client(), cfg, "BAT-1", start, 1); err != nil {
		t.Fatalf("Ingest: %v", err)
	}

	cursor, ok, err := loadCursor(ctx, db, "BAT-1")
	if err != nil {
		t.Fatalf("loadCursor: %v", err)
	}
	if !ok {
		t.Fatal("expected a cursor after ingest")
	}
	if !cursor.After(start) {
		t.Errorf("cursor = %s, want advanced past start %s", cursor, start)
	}
}

func TestIngestValidation(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDB(ctx, "")
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer db.Close()

	cfg := Config{BaseURL: defaultBaseURL, Username: "u", Password: "p"}
	if err := Ingest(ctx, db, nil, cfg, "", time.Now(), 4); err == nil {
		t.Error("expected error for empty batteryID")
	}
}
