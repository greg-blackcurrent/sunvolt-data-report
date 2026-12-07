package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const dayLayout = "2006-01-02"

// dayWriter appends records to one file per UTC day, <dir>/<yyyy-mm-dd>.jsonl. It is safe for concurrent use.
//
// Each append is a single write to a file opened with O_APPEND, and the data reaches the file before the
// call returns, so a reader tailing the file never sees two batches interleaved, and anything checkpointed
// after a write is already on disk. A reader can still see the end of a batch before the rest of it, so it
// must ignore a trailing line with no newline.
type dayWriter struct {
	dir   string
	mutex sync.Mutex
	files map[string]*os.File
}

func newDayWriter(dir string) (*dayWriter, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &dayWriter{dir: dir, files: map[string]*os.File{}}, nil
}

// Append writes the records, one per line, to the file for arrival's UTC day. Records must not contain newlines.
func (w *dayWriter) Append(arrival time.Time, records [][]byte) error {
	if len(records) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, r := range records {
		buf.Write(r)
		buf.WriteByte('\n')
	}

	w.mutex.Lock()
	defer w.mutex.Unlock()

	day := arrival.UTC().Format(dayLayout)
	f, ok := w.files[day]
	if !ok {
		var err error
		f, err = os.OpenFile(filepath.Join(w.dir, day+".jsonl"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		// Readable by any user, whatever the umask: devboxes read these through a read-only mount.
		if err := f.Chmod(0o644); err != nil {
			_ = f.Close()
			return err
		}
		w.files[day] = f
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("append to %s: %w", f.Name(), err)
	}
	return nil
}

// DeleteOlderThan deletes the day files for days before now minus keepDays.
func (w *dayWriter) DeleteOlderThan(keepDays int, now time.Time) error {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	cutoff := now.UTC().AddDate(0, 0, -keepDays).Format(dayLayout)
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		day, ok := strings.CutSuffix(e.Name(), ".jsonl")
		if !ok || e.IsDir() {
			continue
		}
		if _, err := time.Parse(dayLayout, day); err != nil || day >= cutoff {
			continue
		}
		if f, ok := w.files[day]; ok {
			_ = f.Close()
			delete(w.files, day)
		}
		if err := os.Remove(filepath.Join(w.dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (w *dayWriter) Close() {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	for day, f := range w.files {
		_ = f.Close()
		delete(w.files, day)
	}
}
