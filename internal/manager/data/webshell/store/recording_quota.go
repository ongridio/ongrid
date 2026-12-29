package store

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v3/disk"
)

// Keep the oldest completed file at the root. Rebuild during the hourly
// scan and add newly published recordings on close. Admissions with
// sufficient headroom do not need to walk the directory.
type recordingFile struct {
	name    string
	modTime time.Time
	size    int64
}

type recordingHeap []recordingFile

func (h recordingHeap) Len() int { return len(h) }
func (h recordingHeap) Less(i, j int) bool {
	if h[i].modTime.Equal(h[j].modTime) {
		return h[i].name < h[j].name
	}
	return h[i].modTime.Before(h[j].modTime)
}
func (h recordingHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *recordingHeap) Push(x any)   { *h = append(*h, x.(recordingFile)) }
func (h *recordingHeap) Pop() any {
	n := len(*h) - 1
	f := (*h)[n]
	(*h)[n] = recordingFile{}
	*h = (*h)[:n]
	return f
}

// Reserve worst-case space for all in-flight recordings. A failed or
// duplicate reservation must not evict history that cannot make it fit.
func (s *Recordings) reserve(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	reserved := int64(len(s.active)+1) * maxDiskBytes
	limit := s.quota - reserved
	if s.active[id] || limit < 0 {
		return errors.New("webshell recording quota exhausted or session already active")
	}
	for _, ext := range []string{".cast.gz.part", ".cast.gz", ".cast", ".cast.part"} {
		if _, err := os.Lstat(filepath.Join(s.dir, id+ext)); err == nil {
			return errors.New("webshell recording already exists")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := s.trimLocked(ctx, limit, reserved); err != nil {
		return err
	}
	s.active[id] = true
	return nil
}

func (s *Recordings) release(id, path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, id)
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
		s.used += fi.Size()
		if strings.HasSuffix(fi.Name(), ".part") {
			s.partBytes += fi.Size()
		} else {
			heap.Push(&s.completed, recordingFile{fi.Name(), fi.ModTime(), fi.Size()})
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		s.scanned = false
	}
}

// Check the currently indexed eviction candidate both before re-indexing
// and immediately before unlinking. An external archive can remove files,
// but a replaced file must never be treated as the original candidate.
func (s *Recordings) evictionPath(oldest recordingFile) (string, error) {
	path := filepath.Join(s.dir, oldest.name)
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != oldest.size || !info.ModTime().Equal(oldest.modTime) {
		s.scanned = false
		return "", errors.New("webshell recording changed during rotation")
	}
	return path, nil
}

// trimLocked enforces the directory budget. On admission, also check the
// filesystem itself because other services may use the same volume.
func (s *Recordings) trimLocked(ctx context.Context, limit, reserved int64) error {
	// Periodic maintenance has just scanned. Only an admission can be
	// relying on a cached index from a previous scan.
	cached := reserved > 0 && s.scanned
	if !s.scanned {
		if err := s.sweepLocked(ctx); err != nil {
			return err
		}
	}
	// Bound the total removed for low disk space even if a held playback
	// descriptor delays block reclamation or another process is writing.
	var initialDeficit int64
	var count int
	var removed int64
	defer func() {
		if count > 0 {
			slog.WarnContext(ctx, "webshell: removed oldest recordings for space", "files", count, "bytes", removed)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		need := s.used - limit
		if reserved > 0 {
			usage, err := disk.UsageWithContext(ctx, s.dir)
			if err != nil {
				return fmt.Errorf("check recording disk capacity: %w", err)
			}
			if usage.Free < uint64(reserved) && initialDeficit == 0 {
				// Bytes already on disk count against free space. Only reserve
				// the unwritten remainder of each active file.
				for id := range s.active {
					fi, err := os.Lstat(filepath.Join(s.dir, id+".cast.gz.part"))
					if err == nil && fi.Mode().IsRegular() {
						reserved -= min(fi.Size(), maxDiskBytes)
					} else if err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
				}
				if usage.Free < uint64(reserved) {
					initialDeficit = reserved - int64(usage.Free)
				}
			}
			if usage.Free >= uint64(reserved) {
				reserved = 0
			} else {
				if need <= 0 && removed >= initialDeficit {
					return errors.New("webshell recording disk space has not been released")
				}
				need = max(need, reserved-int64(usage.Free))
			}
		}
		if need <= 0 {
			return nil
		}
		// A newer file (including a .part) may have been archived since
		// the last sweep. Checking only the heap root could destroy the
		// oldest recording even though there is now room for both.
		if cached {
			if len(s.completed) > 0 {
				if _, err := s.evictionPath(s.completed[0]); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
			if err := s.sweepLocked(ctx); err != nil {
				return err
			}
			cached = false
			continue
		}
		// Recent work files are counted, but never evicted to make room.
		if need > s.used-s.partBytes || len(s.completed) == 0 {
			return errors.New("insufficient reclaimable webshell recording space")
		}
		oldest := s.completed[0]
		path, err := s.evictionPath(oldest)
		if err == nil {
			err = os.Remove(path)
			if err == nil {
				count++
				removed += oldest.size
			}
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("evict oldest recording: %w", err)
		}
		heap.Pop(&s.completed)
		s.used -= oldest.size
	}
}
