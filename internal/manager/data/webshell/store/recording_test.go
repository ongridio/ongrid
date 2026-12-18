package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/webshell"
	model "github.com/ongridio/ongrid/internal/manager/model/webshell"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func TestRecordingPublishedAfterCloseAndExpires(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"))
	if err != nil {
		t.Fatal(err)
	}
	if err = Migrate(db); err != nil {
		t.Fatal(err)
	}
	repo := NewRepo(db)
	ctx := t.Context()
	id := uuid.NewString()
	if err := repo.Insert(ctx, &model.Session{ID: id, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	s := NewRecordings(repo, dir, time.Hour)
	rec, err := s.Start(ctx, id, 90, 28)
	if err != nil {
		t.Fatal(err)
	}
	rec.Output([]byte("hello \xe4\xb8"))
	rec.Resize(101, 33)
	rec.Output([]byte("\xad文\r\n"))
	if s.Available(id) {
		t.Fatal("published before close")
	}
	if err = rec.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Open(ctx, id); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("active session available: %v", err)
	}
	if err = repo.Close(ctx, id, CloseInput{EndedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id+".cast.gz")
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("file permissions: %v %v", fi, err)
	}
	f, err := s.Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(f)
	var header struct {
		Version, Width, Height int
		Timestamp              int64
	}
	if err := dec.Decode(&header); err != nil || header.Version != 2 || header.Width != 90 || header.Height != 28 || header.Timestamp == 0 {
		t.Fatalf("header: %v %v", header, err)
	}
	var output string
	var resized bool
	var last float64
	for {
		var ev []any
		if err := dec.Decode(&ev); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if ev[0].(float64) < last {
			t.Fatal("time went backwards")
		}
		last = ev[0].(float64)
		switch ev[1] {
		case "o":
			output += ev[2].(string)
		case "r":
			resized = ev[2] == "101x33"
		default:
			t.Fatalf("unexpected event: %v", ev)
		}
	}
	f.Close()
	if output != "hello 中文\r\n" || !resized {
		t.Fatalf("output %q, resize %v", output, resized)
	}
	disk, err := os.ReadFile(path)
	if err != nil || len(disk) < 2 || disk[0] != 0x1f || disk[1] != 0x8b {
		t.Fatal("missing gzip header")
	}
	f, err = s.Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	oldPath := strings.TrimSuffix(path, ".gz")
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPath, plain, 0600); err != nil {
		t.Fatal(err)
	}
	f, err = s.Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := io.ReadAll(f)
	f.Close()
	if err != nil || string(legacy) != string(plain) {
		t.Fatal("legacy recording unavailable")
	}
	if err := os.Rename(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err = os.Chtimes(oldPath, old, old); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if s.Available(id) {
		t.Fatal("expired file listed")
	}
	if _, err = s.Open(ctx, id); !errors.Is(err, errs.ErrNotFound) {
		t.Fatal("expired file served")
	}
	if err = s.sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expired file retained: %v", err)
	}
	if rows, err := repo.List(ctx, 1, ""); err != nil || len(rows) != 1 {
		t.Fatal("session audit lost")
	}
}

func TestRecordingPathsAndInterruptedSessions(t *testing.T) {
	dir := t.TempDir()
	s := NewRecordings(nil, dir, time.Hour)
	ctx := t.Context()
	symlinkID := uuid.NewString()
	if err := os.Symlink("keep.cast", filepath.Join(dir, symlinkID+".cast")); err != nil {
		t.Fatal(err)
	}
	stale := uuid.NewString() + ".cast.part"
	old := time.Now().Add(-2 * time.Hour)
	for _, name := range []string{"keep.cast", stale} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{symlinkID, "../bad", "keep", ""} {
		if s.Available(bad) {
			t.Fatalf("unexpected recording %q", bad)
		}
	}
	id := uuid.NewString()
	rec, err := s.Start(ctx, id, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, id+".cast.gz.part"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := s.sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	if !s.Available(id) {
		t.Fatal("active recording expired")
	}
	if _, err := os.Stat(filepath.Join(dir, stale)); !os.IsNotExist(err) {
		t.Fatal("abandoned file retained")
	}
	if _, err := os.Stat(filepath.Join(dir, "keep.cast")); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Start(canceled, uuid.NewString(), 80, 24); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}

func TestSlowStorageMarksGap(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "example")
	if err != nil {
		t.Fatal(err)
	}
	c := &cast{start: time.Now(), queue: make(chan frame, 1)}
	c.Output([]byte("first"))
	c.Output([]byte("dropped"))
	close(c.queue)
	defer f.Close()
	if err := c.write(f); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(f.Name())
	if err != nil || !strings.Contains(string(data), "first") || strings.Contains(string(data), "dropped") || !strings.Contains(string(data), "ongrid:skip:7:") {
		t.Fatalf("partial cast: %s %v", data, err)
	}
}

func TestRecordingFileSizeLimit(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "size-limit")
	if err != nil {
		t.Fatal(err)
	}
	// JSON escapes each NUL into six bytes. Fill the budget without queue pressure.
	c := &cast{queue: make(chan frame, 400)}
	chunk := strings.Repeat("\x00", 8192)
	for i := 0; i < cap(c.queue); i++ {
		c.queue <- frame{at: float64(i), kind: "o", data: chunk}
	}
	close(c.queue)
	defer f.Close()
	if err := c.write(f); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(f.Name())
	if err != nil || info.Size() > maxCastBytes || info.Size() < maxCastBytes-65536 {
		t.Fatalf("size %v %v", info, err)
	}
	saved, err := os.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer saved.Close()
	var tail [128]byte
	if _, err := saved.ReadAt(tail[:], info.Size()-int64(len(tail))); err != nil || !strings.Contains(string(tail[:]), "ongrid:truncated") {
		t.Fatal("missing truncation marker")
	}
}

func TestRecordingFloodResumesAfterGap(t *testing.T) {
	c := &cast{rate: 8192, start: time.Now(), tokens: burstBytes, queue: make(chan frame, 128)}
	c.Output([]byte("start"))
	for range 256 {
		c.Output([]byte(strings.Repeat("x", 8192)))
	}
	c.start = c.start.Add(-time.Second)
	c.Output([]byte("command-after-flood"))
	close(c.queue)
	var b strings.Builder
	if err := c.write(&b); err != nil {
		t.Fatal(err)
	}
	data := b.String()
	if !strings.Contains(data, "ongrid:skip:") || !strings.Contains(data, "command-after-flood") || !strings.Contains(data, "start") || strings.Contains(data, "ongrid:truncated") || len(data) > burstBytes+8192 {
		t.Fatalf("recording size %d", len(data))
	}
}

func TestRecordingQuotaIncludesActiveAndReleasesReservation(t *testing.T) {
	s := NewRecordings(nil, t.TempDir(), time.Hour)
	s.SetQuota(maxDiskBytes + 1024)
	id := uuid.NewString()
	rec, err := s.Start(t.Context(), id, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(t.Context(), uuid.NewString(), 80, 24); err == nil {
		t.Fatal("overbooking")
	}
	if err := s.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	rec.Output([]byte("first"))
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	if !s.Available(id) || s.used <= 0 {
		t.Fatal("not accounted")
	}
	second, err := s.Start(t.Context(), uuid.NewString(), 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if !s.Available(id) {
		t.Fatal("discarded earlier recording")
	}
}

func quotaFixture(t *testing.T, dir, name string, size int, age time.Duration) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, make([]byte, size), 0600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRecordingQuotaRotatesOldestFirst(t *testing.T) {
	ctx := t.Context()
	db, err := gorm.Open(sqlite.Open(":memory:"))
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	repo := NewRepo(db)
	dir := t.TempDir()
	s := NewRecordings(repo, dir, 24*time.Hour)
	// Put the newest recording first in lexical order. Both formats count.
	newest := "00000000-0000-4000-8000-000000000001"
	oldest := "ffffffff-ffff-4fff-8fff-ffffffffffff"
	other := uuid.NewString()
	quotaFixture(t, dir, oldest+".cast", 300, 3*time.Hour)
	quotaFixture(t, dir, other+".cast.gz", 500, 2*time.Hour)
	quotaFixture(t, dir, newest+".cast.gz", 600, time.Hour)
	partial := quotaFixture(t, dir, uuid.NewString()+".cast.gz.part", 100, 4*time.Hour)
	unrelated := quotaFixture(t, dir, "keep.cast", 1024, 6*time.Hour)
	link := filepath.Join(dir, uuid.NewString()+".cast")
	if err := os.Symlink(unrelated, link); err != nil {
		t.Fatal(err)
	}
	if err := repo.Insert(ctx, &model.Session{ID: oldest, StartedAt: time.Now().Add(-3 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	history := NewCommands(repo, 24*time.Hour)
	if err := history.Append(ctx, oldest, []biz.CommandEvent{{At: time.Now().UTC(), Text: "pwd"}}); err != nil {
		t.Fatal(err)
	}
	s.SetQuota(maxDiskBytes + 800)
	// The first file alone cannot satisfy the reservation.
	id := uuid.NewString()
	rec, err := s.Start(ctx, id, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()
	if s.Available(oldest) || s.Available(other) || !s.Available(newest) || s.used != 700 {
		t.Fatalf("wrong eviction, used %d", s.used)
	}
	for _, p := range []string{partial, unrelated, link} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatal(err)
		}
	}
	rec.Output([]byte("after rotation"))
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	if !s.Available(id) {
		t.Fatal("new recording missing")
	}
	if page, err := history.Search(ctx, oldest, "", 0); err != nil || len(page.Items) != 1 || page.Items[0].Command != "pwd" {
		t.Fatalf("lost independent audit: %v %v", page, err)
	}
}

func TestRecordingQuotaKeepsEvidenceWhenReservationImpossible(t *testing.T) {
	dir := t.TempDir()
	s := NewRecordings(nil, dir, time.Hour)
	s.SetQuota(2*maxDiskBytes + 300)
	id := uuid.NewString()
	quotaFixture(t, dir, id+".cast", 200, time.Minute)
	quotaFixture(t, dir, uuid.NewString()+".cast.part", 400, time.Minute)
	firstID := uuid.NewString()
	first, err := s.Start(t.Context(), firstID, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := s.Start(t.Context(), uuid.NewString(), 80, 24); err == nil {
		t.Fatal("expected reservation failure")
	}
	if !s.Available(id) {
		t.Fatal("a futile eviction destroyed an old recording")
	}
	first.Output([]byte("still recording"))
	if err := first.Close(); err != nil || !s.Available(firstID) {
		t.Fatalf("active recording lost: %v", err)
	}
}

func TestRecordingQuotaSweepAndNewlyPublishedFiles(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s := NewRecordings(nil, dir, time.Hour)
	s.SetQuota(maxDiskBytes + 1)
	expired := uuid.NewString()
	old := uuid.NewString()
	newer := uuid.NewString()
	quotaFixture(t, dir, expired+".cast", 512, 2*time.Hour)
	quotaFixture(t, dir, old+".cast", 1024, 10*time.Minute)
	quotaFixture(t, dir, newer+".cast.gz", maxDiskBytes, 5*time.Minute)
	if err := s.sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if s.used != maxDiskBytes || s.Available(old) || !s.Available(newer) {
		t.Fatalf("sweep did not apply quota: %d", s.used)
	}
	previous := newer
	for range 2 {
		id := uuid.NewString()
		rec, err := s.Start(ctx, id, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		if err := rec.Close(); err != nil {
			t.Fatal(err)
		}
		if s.Available(previous) || !s.Available(id) {
			t.Fatal("failed to rotate after close")
		}
		previous = id
	}
}

func TestRecordingQuotaRechecksArchivedFilesBeforeEviction(t *testing.T) {
	for _, ext := range []string{".cast.gz", ".cast.gz.part"} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			s := NewRecordings(nil, dir, 24*time.Hour)
			s.SetQuota(17 << 20) // leaves 960 KiB after reservation
			old := uuid.NewString()
			quotaFixture(t, dir, old+".cast", 400<<10, 2*time.Hour)
			archived := quotaFixture(t, dir, uuid.NewString()+ext, 700<<10, time.Hour)
			if err := s.sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(archived, filepath.Join(t.TempDir(), "archive")); err != nil {
				t.Fatal(err)
			}
			rec, err := s.Start(t.Context(), uuid.NewString(), 80, 24)
			if err != nil {
				t.Fatal(err)
			}
			defer rec.Close()
			if !s.Available(old) || s.used != 400<<10 || s.partBytes != 0 {
				t.Fatalf("unnecessary eviction or stale usage: used=%d parts=%d", s.used, s.partBytes)
			}
		})
	}
}

func TestRecordingQuotaPreservesReplacedFilesAndDuplicateIDs(t *testing.T) {
	dir := t.TempDir()
	s := NewRecordings(nil, dir, time.Hour)
	s.SetQuota(maxDiskBytes + 100)
	id := uuid.NewString()
	old := quotaFixture(t, dir, id+".cast", 1024, time.Minute)
	if err := s.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(t.Context(), id, 80, 24); err == nil || !s.Available(id) {
		t.Fatal("duplicate recording displaced older evidence")
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	target := quotaFixture(t, dir, "unrelated", 1024, time.Minute)
	if err := os.Symlink(target, old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(t.Context(), uuid.NewString(), 80, 24); err == nil {
		t.Fatal("accepted stale directory index")
	}
	if _, err := os.Readlink(old); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatal(err)
	}
	// The next admission rescans and ignores the symlink.
	rec, err := s.Start(t.Context(), uuid.NewString(), 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRecordingResizeSurvivesBackpressure(t *testing.T) {
	for _, mode := range []string{"rate", "queue", "close"} {
		t.Run(mode, func(t *testing.T) {
			capacity := 1
			if mode == "rate" {
				capacity = 2
			}
			c := &cast{rate: 1, start: time.Now(), queue: make(chan frame, capacity)}
			if mode != "rate" {
				c.queue <- frame{kind: "o", data: "first"}
			}
			c.Output([]byte("omitted"))
			c.Resize(140, 50)
			var out strings.Builder
			if mode != "rate" {
				c.Resize(160, 60)
				if mode == "queue" {
					<-c.queue
				}
			}
			if mode != "close" {
				c.tokens = burstBytes
				c.Output([]byte("resumed"))
			}
			close(c.queue)
			if err := c.write(&out); err != nil {
				t.Fatal(err)
			}
			want := "160x60"
			if mode == "rate" {
				want = "140x50"
			}
			data := out.String()
			at := strings.Index(data, `"r","`+want+`"`)
			if at < 0 || !strings.Contains(data, "ongrid:skip:7:") || (mode != "close" && strings.Index(data, "resumed") < at) {
				t.Fatalf("lost resize, wrong gap, or wrong order: %q", data)
			}
		})
	}
}
