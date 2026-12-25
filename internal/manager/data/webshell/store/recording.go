package store

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"container/heap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	biz "github.com/ongridio/ongrid/internal/manager/biz/webshell"
	model "github.com/ongridio/ongrid/internal/manager/model/webshell"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// Keep both disk use per session and the player's decoded working set bounded.
const (
	maxCastBytes                = 16 << 20
	maxCastEvents               = 100000
	DefaultRecordingRate        = 8192
	DefaultRecordingQuota int64 = 10 << 30
	maxDiskBytes                = maxCastBytes + 65536 // include overhead for incompressible gzip frames
	burstBytes                  = 64 << 10
)

type Recordings struct {
	repo        *Repo
	dir         string
	retention   time.Duration
	rate        int
	mu          sync.Mutex // serialize quota accounting with publication and expiry
	active      map[string]bool
	quota, used int64
	partBytes   int64
	completed   recordingHeap
	scanned     bool
}

func NewRecordings(repo *Repo, dir string, retention time.Duration) *Recordings {
	return &Recordings{repo: repo, dir: dir, retention: retention, rate: DefaultRecordingRate, quota: DefaultRecordingQuota, active: map[string]bool{}}
}

// SetRate configures bytes per second before the store is published. Zero disables throttling.
func (s *Recordings) SetRate(rate int) { s.rate = rate }

// SetQuota configures the directory byte budget before the store starts.
func (s *Recordings) SetQuota(maxBytes int64) { s.quota = maxBytes }

func validID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u.String() == id
}

func (s *Recordings) Start(ctx context.Context, id string, cols, rows uint16) (biz.Recording, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validID(id) || s.retention <= 0 {
		return nil, errs.ErrInvalid
	}
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return nil, fmt.Errorf("create recording directory: %w", err)
	}
	path := filepath.Join(s.dir, id+".cast.gz")
	if err := s.reserve(ctx, id); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path+".part", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		s.release(id, path+".part")
		return nil, fmt.Errorf("create recording: %w", err)
	}
	start := time.Now()
	z, _ := gzip.NewWriterLevel(file, gzip.BestSpeed)
	if _, err = fmt.Fprintf(z, "{\"version\":2,\"width\":%d,\"height\":%d,\"timestamp\":%d}\n", cols, rows, start.Unix()); err != nil {
		defer s.release(id, file.Name())
		return nil, errors.Join(err, file.Close(), os.Remove(file.Name()))
	}
	c := &cast{start: start, rate: s.rate, tokens: burstBytes, queue: make(chan frame, 128), done: make(chan error, 1)}
	go func() {
		err := errors.Join(c.write(z), z.Close(), file.Close())
		if err == nil {
			err = os.Rename(file.Name(), path)
		}
		if err != nil {
			err = errors.Join(err, os.Remove(file.Name()))
		}
		if err != nil {
			s.release(id, file.Name())
		} else {
			s.release(id, path)
		}
		c.done <- err
	}()
	return c, nil
}

type resizeEvent struct {
	at   float64
	size string
}

type frame struct {
	resize     *resizeEvent
	at         float64
	kind, data string
	gap        loss
}

type loss struct {
	bytes uint64
	since float64
}

type cast struct {
	rate         int
	tokens, last float64
	gap          loss
	resize       *resizeEvent

	start       time.Time
	mu          sync.Mutex
	closed, cut bool
	queue       chan frame
	done        chan error
}

// Throttle only the durable copy. Charge for frame overhead too, so byte-at-a-time writes
// cannot defeat the budget. A full queue is a gap, not a permanent stop.
func (c *cast) push(kind string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.cut {
		return
	}
	at := time.Since(c.start).Seconds()
	// Resize metadata never consumes output tokens. If the writer queue is
	// full, retain the most recent geometry until the next frame or Close.
	if kind == "r" && len(c.queue) == cap(c.queue) {
		c.resize = &resizeEvent{at, string(data)}
		return
	}
	cost := float64(len(data) + 24)
	if kind == "r" {
		cost = 0
	}
	if c.rate > 0 {
		c.tokens = min(float64(burstBytes), c.tokens+(at-c.last)*float64(c.rate))
		c.last = at
	}
	if len(c.queue) < cap(c.queue) && (c.rate <= 0 || c.tokens >= cost) {
		ev := frame{at: at, kind: kind, data: string(data), gap: c.gap, resize: c.resize}
		c.queue <- ev
		c.gap = loss{}
		c.resize = nil
		if c.rate > 0 {
			c.tokens -= cost
		}
		return
	}
	if c.gap.bytes == 0 {
		c.gap.since = at
	}
	c.gap.bytes += uint64(len(data))
}

func (c *cast) Output(p []byte)          { c.push("o", p) }
func (c *cast) Resize(cols, rows uint16) { c.push("r", fmt.Appendf(nil, "%dx%d", cols, rows)) }
func (c *cast) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.queue)
	c.mu.Unlock()
	return <-c.done
}

// Incomplete UTF-8 can straddle SSH read boundaries. Carry only the final
// partial rune into the next output frame, including across resize events.
func splitOutput(data string) (string, string) {
	i := len(data)
	for i > 0 && i > len(data)-utf8.UTFMax {
		i--
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRuneInString(data[i:]) {
				return data[:i], data[i:]
			}
			break
		}
	}
	return data, ""
}

func (c *cast) write(f io.Writer) (err error) {
	buf := bufio.NewWriterSize(f, 32<<10)
	defer func() { err = errors.Join(err, buf.Flush()) }()
	pending := ""
	remaining := maxCastBytes - 256 // reserve header and final event
	count := 0
	var last float64
	emit := func(at float64, kind, data string) bool {
		line, marshalErr := json.Marshal([3]any{at, kind, data})
		if marshalErr != nil {
			err = marshalErr
			return false
		}
		if len(line)+1 > remaining || count >= maxCastEvents {
			return false
		}
		_, err = buf.Write(append(line, '\n'))
		remaining -= len(line) + 1
		count++
		last = at
		return err == nil
	}
	gap := func(at float64, g loss) bool {
		if g.bytes == 0 {
			return true
		}
		pending = "" // UTF-8 and terminal escape sequences cannot span a gap.
		return emit(at, "m", fmt.Sprintf("ongrid:skip:%d:%d", g.bytes, int64((at-g.since)*1000)))
	}
	resize := func(r *resizeEvent) bool { return r == nil || emit(r.at, "r", r.size) }
	for ev := range c.queue {
		ok := resize(ev.resize) && gap(ev.at, ev.gap)
		if ok && ev.kind == "o" {
			ev.data, pending = splitOutput(pending + ev.data)
			if ev.data == "" {
				continue
			}
		}
		if !ok || !emit(ev.at, ev.kind, ev.data) {
			if err != nil {
				return err
			}
			c.mu.Lock()
			c.cut = true
			c.mu.Unlock()
			for range c.queue {
			}
			break
		}
	}
	// Closing the channel synchronizes the final pending loss.
	if c.cut || !resize(c.resize) || !gap(time.Since(c.start).Seconds(), c.gap) {
		if err != nil {
			return err
		}
		return json.NewEncoder(buf).Encode([3]any{last, "m", "ongrid:truncated"})
	}
	// Preserve the time from the last output until disconnect.
	return json.NewEncoder(buf).Encode([3]any{time.Since(c.start).Seconds(), "o", pending})
}

func (s *Recordings) stat(id string) (os.FileInfo, error) {
	if s.retention <= 0 || !validID(id) {
		return nil, errs.ErrNotFound
	}
	fi, err := os.Lstat(filepath.Join(s.dir, id+".cast.gz"))
	if errors.Is(err, os.ErrNotExist) {
		fi, err = os.Lstat(filepath.Join(s.dir, id+".cast"))
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, errs.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxDiskBytes || fi.Size() == 0 || time.Since(fi.ModTime()) >= s.retention {
		return nil, errs.ErrNotFound
	}
	return fi, nil
}

func (s *Recordings) Available(id string) bool {
	_, err := s.stat(id)
	return err == nil
}

func (s *Recordings) Open(ctx context.Context, id string) (io.ReadCloser, error) {
	fi, err := s.stat(id)
	if err != nil {
		return nil, err
	}
	var count int64
	if err = s.repo.db.WithContext(ctx).Model(&model.Session{}).Where("id = ? AND ended_at IS NOT NULL", id).Count(&count).Error; err != nil {
		return nil, fmt.Errorf("check session: %w", err)
	}
	if count == 0 {
		return nil, errs.ErrNotFound
	}
	f, err := os.Open(filepath.Join(s.dir, fi.Name()))
	if errors.Is(err, os.ErrNotExist) {
		return nil, errs.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(fi, opened) {
		_ = f.Close()
		return nil, errs.ErrNotFound
	}
	if strings.HasSuffix(fi.Name(), ".gz") {
		defer f.Close()
		return readVerifiedCast(f)
	}
	if fi.Size() > maxCastBytes {
		_ = f.Close()
		return nil, errs.ErrNotFound
	}
	return f, nil
}

// Read through the gzip footer before returning a single byte to HTTP.
// A damaged file may otherwise look like a valid, shorter asciicast and
// the server can no longer change its 200 response after the first write.
func readVerifiedCast(f io.Reader) (io.ReadCloser, error) {
	src := bufio.NewReader(f)
	z, err := gzip.NewReader(src)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", biz.ErrCorruptRecording, err)
	}
	defer z.Close()
	z.Multistream(false)
	var data bytes.Buffer
	n, err := io.Copy(&data, io.LimitReader(z, maxCastBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", biz.ErrCorruptRecording, err)
	}
	if _, tail := src.Peek(1); n == 0 || n > maxCastBytes || tail != io.EOF {
		return nil, biz.ErrCorruptRecording
	}
	return io.NopCloser(&data), nil
}

// RunCleanup applies expiry, then enforces the quota on completed recordings.
// Ended session rows remain available for the ordinary audit history.
func (s *Recordings) RunCleanup(ctx context.Context, log *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if err := s.sweep(ctx); err != nil && ctx.Err() == nil {
			log.Warn("webshell: clean up recordings", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Recordings) sweep(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.sweepLocked(ctx); err != nil {
		return err
	}
	return s.trimLocked(ctx, s.quota, 0)
}

func (s *Recordings) sweepLocked(ctx context.Context) error {
	if s.retention <= 0 {
		return nil
	}
	s.scanned = false
	entries, err := os.ReadDir(s.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.used, s.partBytes = 0, 0
	s.completed = nil
	cutoff := time.Now().Add(-s.retention)
	var firstErr error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		id, ok := strings.CutSuffix(strings.TrimSuffix(strings.TrimSuffix(entry.Name(), ".part"), ".gz"), ".cast")
		if !ok || !validID(id) || !entry.Type().IsRegular() {
			continue
		}
		if s.active[id] {
			continue
		}
		fi, err := entry.Info()
		if err == nil && fi.Mode().IsRegular() && fi.ModTime().Before(cutoff) {
			err = os.Remove(filepath.Join(s.dir, entry.Name()))
			if err == nil {
				continue
			}
		}
		if fi != nil && fi.Mode().IsRegular() {
			s.used += fi.Size()
			if strings.HasSuffix(fi.Name(), ".part") {
				s.partBytes += fi.Size()
			} else {
				s.completed = append(s.completed, recordingFile{fi.Name(), fi.ModTime(), fi.Size()})
			}
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		heap.Init(&s.completed)
		s.scanned = true
	}
	return firstErr
}
