package webshell

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"
)

func TestMaskCommandHidesInlineInput(t *testing.T) {
	for cmd, want := range map[string]string{
		"cat > config <<'END'\nsample-data\nEND": "cat [REDACTED]",
		"cat <<-EOF\r\n\tsample-data\r\nEOF":     "cat [REDACTED]",
		"cat <<< sample-data":                    "cat [REDACTED]",
		"printf 'start\nsample-data'":            "printf [REDACTED]",
		"kubectl apply -f - <<END":               "kubectl [REDACTED]",
		"echo hello":                             "echo hello",
	} {
		if got := MaskCommand(cmd); got != want {
			t.Errorf("masked command %q, want %q", got, want)
		}
	}
}

type recoveringStore struct {
	CommandStore
	remaining int
	attempts  int
	first     chan struct{}
	saved     []CommandEvent
}

func (s *recoveringStore) Append(_ context.Context, _ string, group []CommandEvent) error {
	s.attempts++
	if s.remaining > 0 {
		s.remaining--
		if s.attempts == 1 {
			close(s.first)
		}
		return errors.New("temporary outage")
	}
	s.saved = append(s.saved, group...)
	return nil
}

func TestCommandWriterRecoversAfterDatabaseErrors(t *testing.T) {
	for _, failures := range []int{1, 3} {
		t.Run(fmt.Sprint(failures), func(t *testing.T) {
			store := &recoveringStore{remaining: failures, first: make(chan struct{})}
			w := NewCommandWriter(store, "session", slog.Default())
			w.Record("hostname")
			select {
			case <-store.first:
			case <-time.After(3 * time.Second):
				t.Fatal("missing write attempt")
			}
			w.Record("pwd")
			w.Record("uname -sm")
			ok := w.Close()
			wantAttempts := 3
			if failures == 3 {
				wantAttempts = 4
			}
			if ok != (failures == 1) || store.attempts != wantAttempts {
				t.Fatalf("complete=%v attempts=%d", ok, store.attempts)
			}
			n := len(store.saved)
			if n < 2 || store.saved[n-2].Text != "pwd" || store.saved[n-1].Text != "uname -sm" {
				t.Fatal("subsequent commands lost")
			}
			if failures == 1 && (n != 3 || store.saved[0].Text != "hostname") {
				t.Fatal("failed to retry transient write")
			}
		})
	}
}

func TestCommandWriterBoundsAndCounts(t *testing.T) {
	store := &recoveringStore{}
	w := NewCommandWriter(store, "session", slog.Default())
	for range 1000 {
		w.Record("for i in {1..1000}")
		w.Record(":")
	}
	w.Record("uname -sm")
	if !w.Close() {
		t.Fatal("repeated events were dropped")
	}
	var total uint64
	for _, e := range store.saved {
		total += e.Occurrences
	}
	if total != 2001 || len(store.saved) > 9 || store.saved[len(store.saved)-1].Text != "uname -sm" {
		t.Fatalf("total=%d rows=%d", total, len(store.saved))
	}
	for _, test := range []struct {
		name        string
		rows, bytes int
	}{{"rows", maxSessionCommands, 0}, {"bytes", 0, maxSessionCommandBytes}} {
		t.Run(test.name, func(t *testing.T) {
			bounded := &CommandWriter{rows: test.rows, bytes: test.bytes}
			if bounded.Record("uname") || !bounded.lost {
				t.Fatal("limit did not mark incomplete")
			}
		})
	}
	slow := &CommandWriter{index: make(map[string]int)}
	for i := 0; i < maxPendingCommands; i++ {
		if !slow.Record(fmt.Sprint(i)) {
			t.Fatal("unexpected loss")
		}
	}
	if slow.Record("over budget") || !slow.Record("0") {
		t.Fatal("window cap should still coalesce duplicates")
	}
	slow.take()
	if !slow.Record("after burst") {
		t.Fatal("did not recover after full window")
	}
}
