package telemetry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"

	"causalatch/internal/storefence"
	bolt "go.etcd.io/bbolt"
)

const durableBatchSpans = 512
const durableBatchBytes = 4 << 20

var (
	errSpoolConflict       = errors.New("conflicting span identity")
	errSpoolFull           = errors.New("telemetry spool capacity reached")
	errSpoolBatch          = errors.New("telemetry batch exceeds admission limits")
	errSpoolUnchanged      = errors.New("telemetry already admitted")
	spoolMeta              = []byte("telemetry_spool_v1")
	spoolLedger            = []byte("identities")
	spoolPending           = []byte("pending")
	spoolQuarantine        = []byte("quarantine")
	spoolCountsKey         = []byte("admission_counts")
	spoolDestinationKey    = []byte("destination")
	spoolMismatchKey       = []byte("destination_mismatch")
	errDestinationMismatch = errors.New("durable telemetry destination identity changed")
)

type spoolLimits struct{ identities, pendingSpans, pendingBytes, fileBytes uint64 }

var durableLimits = spoolLimits{1000000, 100000, 256 << 20, 896 << 20}

type spoolCounts struct{ identities, pendingSpans, pendingBytes uint64 }

func countsFrom(meta *bolt.Bucket) (spoolCounts, error) {
	b := meta.Get(spoolCountsKey)
	if len(b) != 24 {
		return spoolCounts{}, errors.New("invalid telemetry spool counters")
	}
	return spoolCounts{binary.BigEndian.Uint64(b), binary.BigEndian.Uint64(b[8:]), binary.BigEndian.Uint64(b[16:])}, nil
}

func (c spoolCounts) put(meta *bolt.Bucket) error {
	var raw [24]byte
	binary.BigEndian.PutUint64(raw[:8], c.identities)
	binary.BigEndian.PutUint64(raw[8:16], c.pendingSpans)
	binary.BigEndian.PutUint64(raw[16:], c.pendingBytes)
	return meta.Put(spoolCountsKey, raw[:])
}

// Spool owns a single synced bbolt file. Admission is private so callers must
// enter through the OTLP receiver and its validator and allowlist.
type Spool struct {
	db               *bolt.DB
	limits           spoolLimits
	writer           chan struct{}
	notify           chan struct{}
	mismatch         atomic.Bool
	metrics          durableMetrics
	legacyQuarantine quarantineCounts
}

func OpenSpool(path string) (*Spool, error) { return openSpool(path, durableLimits) }

func openSpool(path string, limits spoolLimits) (*Spool, error) {
	if err := storefence.CheckWriter(path); err != nil {
		return nil, err
	}
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || (runtime.GOOS != "windows" && dir.Mode().Perm() != 0700) {
		return nil, errors.New("telemetry spool requires a private directory with mode 0700")
	}
	markerPath := path + ".initialized"
	marker, markerErr := os.Lstat(markerPath)
	if markerErr == nil && (!marker.Mode().IsRegular() || marker.Size() != 0 ||
		(runtime.GOOS != "windows" && marker.Mode().Perm() != 0600)) {
		return nil, errors.New("invalid telemetry spool initialization marker")
	}
	if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
		return nil, markerErr
	}
	info, err := os.Lstat(path)
	if err == nil && (!info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600)) {
		return nil, errors.New("telemetry spool requires a regular file with mode 0600")
	}
	fresh := errors.Is(err, os.ErrNotExist)
	if err != nil && !fresh {
		return nil, err
	}
	if fresh && markerErr == nil {
		return nil, errors.New("initialized telemetry spool is missing")
	}
	if !fresh && info.Size() == 0 {
		return nil, errors.New("empty existing telemetry spool")
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	if err := storefence.CheckWriter(path); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	s := &Spool{db: db, limits: limits, writer: make(chan struct{}, 1), notify: make(chan struct{}, 1)}
	if fresh {
		err = db.Update(func(tx *bolt.Tx) error {
			for _, name := range [][]byte{spoolMeta, spoolLedger, spoolPending, spoolQuarantine} {
				if _, err := tx.CreateBucket(name); err != nil {
					return err
				}
			}
			return (spoolCounts{}).put(tx.Bucket(spoolMeta))
		})
	} else {
		err = db.View(s.validate)
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if markerErr != nil {
		markerFile, err := os.OpenFile(markerPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			err = errors.Join(markerFile.Sync(), markerFile.Close())
		}
		if err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	// Sync the database and marker directory entries before serving traffic.
	if runtime.GOOS == "linux" {
		parent, err := os.Open(filepath.Dir(path))
		if err == nil {
			err = errors.Join(parent.Sync(), parent.Close())
		}
		if err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return s, nil
}

func (s *Spool) Close() error { return s.db.Close() }

func (s *Spool) update(ctx context.Context, fn func(*bolt.Tx) error) error {
	return s.withWriter(ctx, func() error { return s.db.Update(fn) })
}

func (s *Spool) withWriter(ctx context.Context, fn func() error) error {
	select {
	case s.writer <- struct{}{}:
		defer func() { <-s.writer }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

// bind records the destination after its first-use check. An existing spool
// can be reopened during an outage using its saved binding.
func (s *Spool) destination() (string, error) {
	var binding string
	err := s.db.View(func(tx *bolt.Tx) error {
		binding = string(tx.Bucket(spoolMeta).Get(spoolDestinationKey))
		return nil
	})
	return binding, err
}

func (s *Spool) bind(ctx context.Context, binding string) error {
	if binding == "" || len(binding) > 1024 {
		return errors.New("invalid telemetry spool destination")
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		meta := tx.Bucket(spoolMeta)
		if old := meta.Get(spoolDestinationKey); old != nil {
			if string(old) != binding {
				return errors.New("telemetry spool is bound to a different destination")
			}
			return nil
		}
		return meta.Put(spoolDestinationKey, []byte(binding))
	})
}

// Linearize destination changes against admission under the writer gate.
func (s *Spool) markDestination(ctx context.Context, mismatch bool) error {
	if mismatch {
		// A confirmed mismatch must take effect even if the probe's context ends.
		ctx = context.WithoutCancel(ctx)
	}
	return s.withWriter(ctx, func() error {
		if mismatch {
			// Earlier admissions have committed or rolled back. Keep
			// admission blocked even if the marker transaction fails.
			s.mismatch.Store(true)
		} else if !s.mismatch.Load() {
			return nil
		}
		err := s.db.Update(func(tx *bolt.Tx) error {
			meta := tx.Bucket(spoolMeta)
			if !mismatch {
				return meta.Delete(spoolMismatchKey)
			}
			if meta.Get(spoolMismatchKey) != nil {
				return errSpoolUnchanged
			}
			return meta.Put(spoolMismatchKey, []byte{1})
		})
		if errors.Is(err, errSpoolUnchanged) {
			err = nil
		}
		if err == nil && !mismatch {
			s.mismatch.Store(false)
		}
		return err
	})
}

func (s *Spool) admit(ctx context.Context, rows []Span) error {
	if len(rows) > durableBatchSpans {
		return errSpoolBatch
	}
	type candidate struct {
		key     string
		payload []byte
		digest  [sha256.Size]byte
	}
	batch := make([]candidate, 0, len(rows))
	var encodedBytes int
	for _, row := range rows {
		encoded, err := json.Marshal(row)
		if err != nil {
			return err
		}
		encodedBytes += len(encoded) + 1
		if encodedBytes > durableBatchBytes {
			return errSpoolBatch
		}
		batch = append(batch, candidate{row.TraceID + row.SpanID, encoded, sha256.Sum256(encoded)})
	}
	var newlyAdmitted uint64
	err := s.update(ctx, func(tx *bolt.Tx) error {
		if s.mismatch.Load() {
			return errDestinationMismatch
		}
		meta, ledger, pending := tx.Bucket(spoolMeta), tx.Bucket(spoolLedger), tx.Bucket(spoolPending)
		if meta.Get(spoolDestinationKey) == nil {
			return errors.New("telemetry spool destination is unbound")
		}
		counts, err := countsFrom(meta)
		if err != nil {
			return err
		}
		var payload bytes.Buffer
		var added uint64
		for _, row := range batch {
			key := []byte(row.key)
			if digest := ledger.Get(key); digest != nil {
				if !bytes.Equal(digest, row.digest[:]) {
					return errSpoolConflict
				}
				continue
			}
			added++
			payload.Write(row.payload)
			payload.WriteByte('\n')
			if err := ledger.Put(key, row.digest[:]); err != nil {
				return err
			}
		}
		if added == 0 {
			return errSpoolUnchanged
		}
		counts.identities += added
		counts.pendingSpans += added
		counts.pendingBytes += uint64(payload.Len())
		if counts.identities > s.limits.identities || counts.pendingSpans > s.limits.pendingSpans ||
			counts.pendingBytes > s.limits.pendingBytes || uint64(tx.Size()) >= s.limits.fileBytes {
			return errSpoolFull
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		id, err := pending.NextSequence()
		if err != nil {
			return err
		}
		var key [8]byte
		binary.BigEndian.PutUint64(key[:], id)
		record := binary.BigEndian.AppendUint64(make([]byte, 0, 8+payload.Len()), added)
		record = append(record, payload.Bytes()...)
		if err := pending.Put(key[:], record); err != nil {
			return err
		}
		if err := recordPendingTime(tx, key[:]); err != nil {
			return err
		}
		newlyAdmitted = added
		return counts.put(meta)
	})
	if errors.Is(err, errSpoolUnchanged) {
		s.metrics.duplicates.Add(uint64(len(rows)))
		return nil
	}
	if err == nil {
		s.metrics.admitted.Add(newlyAdmitted)
		s.metrics.duplicates.Add(uint64(len(rows)) - newlyAdmitted)
		select {
		case s.notify <- struct{}{}:
		default:
		}
	}
	return err
}
