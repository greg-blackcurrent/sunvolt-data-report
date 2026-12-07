package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/blackcurrent-energy/BlackcurrentPortal/tools/dev-ingestor/internal/kincons"
)

// Kinesis keeps records for 72 hours (Infrastructure: retention_period on both streams). A checkpoint older than
// this, less a margin, may point at records that have already expired.
const checkpointMaxAge = 70 * time.Hour

// writeJSONAtomic writes v to path through a temporary file and a rename, so a crash never leaves a partial file.
func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// readJSON reads path into v. A missing file leaves v unchanged.
func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// s3State records which S3 objects have been written to the day files, so a rerun skips them.
type s3State struct {
	path string
	mutex sync.Mutex
	// Keys maps each copied object's key to its arrival hour, for pruning.
	Keys map[string]time.Time `json:"keys"`
}

func loadS3State(path string) (*s3State, error) {
	s := &s3State{path: path, Keys: map[string]time.Time{}}
	if err := readJSON(path, s); err != nil {
		return nil, err
	}
	if s.Keys == nil {
		s.Keys = map[string]time.Time{}
	}
	return s, nil
}

func (s *s3State) Done(key string) bool {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	_, ok := s.Keys[key]
	return ok
}

// MarkDone records the key and saves the state. Keys for objects older than keepDays are dropped, as their day
// files have been deleted too.
func (s *s3State) MarkDone(key string, arrival time.Time, keepDays int, now time.Time) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.Keys[key] = arrival
	cutoff := now.AddDate(0, 0, -keepDays-1)
	for k, t := range s.Keys {
		if t.Before(cutoff) {
			delete(s.Keys, k)
		}
	}
	return writeJSONAtomic(s.path, s)
}

// checkpointStore is a file-backed [kincons.CheckpointStore], so --follow-kinesis resumes where it left off.
type checkpointStore struct {
	path  string
	mutex sync.Mutex
	data  checkpointFile
}

type checkpointFile struct {
	UpdatedAt   time.Time                  `json:"updatedAt"`
	Checkpoints map[string]checkpointEntry `json:"checkpoints"`
}

type checkpointEntry struct {
	SeqNo    string `json:"seqNo"`
	Consumed bool   `json:"consumed"`
}

var _ kincons.CheckpointStore = (*checkpointStore)(nil)

func loadCheckpointStore(path string) (*checkpointStore, error) {
	s := &checkpointStore{path: path}
	if err := readJSON(path, &s.data); err != nil {
		return nil, err
	}
	if s.data.Checkpoints == nil {
		s.data.Checkpoints = map[string]checkpointEntry{}
	}
	return s, nil
}

func checkpointKey(consumer, stream, shard string) string {
	return consumer + "/" + stream + "/" + shard
}

func (s *checkpointStore) ReadSeqNo(_ context.Context, consumer, stream, shard string) (string, bool, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	e, ok := s.data.Checkpoints[checkpointKey(consumer, stream, shard)]
	if !ok {
		return "", false, kincons.ErrShardIdNotCheckpointed
	}
	return e.SeqNo, e.Consumed, nil
}

func (s *checkpointStore) WriteSeqNo(_ context.Context, consumer, stream, shard, seqNo string, consumed bool) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.data.Checkpoints[checkpointKey(consumer, stream, shard)] = checkpointEntry{SeqNo: seqNo, Consumed: consumed}
	s.data.UpdatedAt = time.Now().UTC()
	return writeJSONAtomic(s.path, s.data)
}

func (s *checkpointStore) Empty() bool {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return len(s.data.Checkpoints) == 0
}

func (s *checkpointStore) UpdatedAt() time.Time {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.data.UpdatedAt
}

// Usable reports whether there is a checkpoint recent enough to resume from.
func (s *checkpointStore) Usable(now time.Time) bool {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return len(s.data.Checkpoints) > 0 && now.Sub(s.data.UpdatedAt) < checkpointMaxAge
}

// Reset forgets every checkpoint, so the consumer starts again from its StartAt.
func (s *checkpointStore) Reset() error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.data = checkpointFile{Checkpoints: map[string]checkpointEntry{}}
	err := os.Remove(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
