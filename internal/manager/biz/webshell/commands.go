package webshell

import (
	"context"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
)

type CommandEvent struct {
	At          time.Time
	Text        string
	Occurrences uint64
	EventKey    string // stable across retries of the same event
}
type CommandView struct {
	ID          uint64    `json:"id"`
	SessionID   string    `json:"session_id"`
	UserID      uint64    `json:"ongrid_user_id"`
	DeviceID    uint64    `json:"device_id"`
	SSHUser     string    `json:"ssh_user"`
	At          time.Time `json:"occurred_at"`
	Command     string    `json:"command"`
	Occurrences uint64    `json:"occurrences"`
}
type CommandPage struct {
	Items []CommandView `json:"items"`
	Next  uint64        `json:"next_before,omitempty"`
}
type CommandStore interface {
	Append(context.Context, string, []CommandEvent) error
	SetStatus(context.Context, string, string) error
	Search(context.Context, string, string, uint64) (CommandPage, error)
}

// Avoid partially masking a value with spaces, quoting or redirects. Hide the
// complete arguments of sensitive commands, then encrypt what remains at rest.
var sensitive = regexp.MustCompile(`(?i)(pass(word|wd|phrase)?|secret|token|api[_-]?key|private[_-]?key|access[_-]?key|authorization|bearer|credential|cookie|://[^/ ]+@|(^|[[:space:]])(-p[^[:space:]]+|-p[[:space:]]+|-u[[:space:]]+[^ ]+:|--header|--data)|[[:alpha:]_][[:alnum:]_]*=)`)
var safeCommand = regexp.MustCompile(`^[[:alnum:]_./-]{1,100}$`)

func MaskCommand(s string) string {
	// Check before flattening control characters. Older hooks can include
	// a here-document body in BASH_COMMAND, even when stdin isn't echoed.
	inlineInput := strings.Contains(s, "<<") || strings.ContainsAny(s, "\r\n")
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return ' '
		}
		return r
	}, s))
	if inlineInput || sensitive.MatchString(s) {
		words := strings.Fields(s)
		if len(words) > 0 && safeCommand.MatchString(words[0]) && !sensitive.MatchString(words[0]) {
			return words[0] + " [REDACTED]"
		}
		return "[REDACTED]"
	}
	return s
}

// These budgets apply to the masked command text, independently of the
// recording. Leave room for ordinary interactive sessions, but bound both
// burst cardinality and total writes even when every command is different.
const (
	commandWindow          = 250 * time.Millisecond
	maxPendingCommands     = 64
	maxSessionCommands     = 10000
	maxSessionCommandBytes = 4 << 20
)

// Aggregate before enqueueing: Bash DEBUG typically alternates loop control
// and body commands. Consecutive-only deduplication misses that pattern.
type CommandWriter struct {
	mu          sync.Mutex
	pending     []CommandEvent
	index       map[string]int
	rows, bytes int
	lost        bool
	stop        chan struct{}
	done        chan bool
}

func NewCommandWriter(repo CommandStore, id string, log *slog.Logger) *CommandWriter {
	w := &CommandWriter{index: make(map[string]int), stop: make(chan struct{}), done: make(chan bool, 1)}
	go w.run(repo, id, log)
	return w
}

func (w *CommandWriter) Record(s string) bool {
	s = MaskCommand(s)
	if s == "" {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if i, ok := w.index[s]; ok {
		w.pending[i].Occurrences++
		return true
	}
	if len(w.pending) >= maxPendingCommands || w.rows >= maxSessionCommands || w.bytes+len(s) > maxSessionCommandBytes {
		w.lost = true
		return false
	}
	w.index[s] = len(w.pending)
	w.pending = append(w.pending, CommandEvent{At: time.Now().UTC(), Text: s, Occurrences: 1})
	w.rows++
	w.bytes += len(s)
	return true
}

func (w *CommandWriter) take() []CommandEvent {
	w.mu.Lock()
	defer w.mu.Unlock()
	events := w.pending
	w.pending = nil
	clear(w.index)
	return events
}

func (w *CommandWriter) run(repo CommandStore, id string, log *slog.Logger) {
	ticker := time.NewTicker(commandWindow)
	defer ticker.Stop()
	complete := true
	for {
		stopping := false
		select {
		case <-ticker.C:
		case <-w.stop:
			stopping = true
		}
		group := w.take()
		if len(group) > 0 && !writeCommandBatch(repo, id, group) {
			complete = false
			log.Warn("webshell: cannot store command events after retries", "session_id", id, "count", len(group))
		}
		if stopping {
			w.done <- complete
			return
		}
	}
}

// A lost commit acknowledgement is ambiguous. Reuse the same event keys
// on all attempts so a successful commit followed by a retry stores one row.
// Never hold the producer lock during database I/O or backoff.
func writeCommandBatch(repo CommandStore, id string, group []CommandEvent) bool {
	for i := range group {
		group[i].EventKey = uuid.NewString()
	}
	for _, delay := range []time.Duration{0, 50 * time.Millisecond, 150 * time.Millisecond} {
		time.Sleep(delay)
		ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
		err := repo.Append(ctx, id, group)
		cancel()
		if err == nil {
			return true
		}
	}
	return false
}

// Close is called once after both output readers finish.
func (w *CommandWriter) Close() bool {
	close(w.stop)
	return <-w.done && !w.lost
}
