package webshell

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	biz "github.com/ongridio/ongrid/internal/manager/biz/webshell"
)

// These are host shell events, not proof of process execution. The shell
// owner can replace the hook. Never infer commands from login secrets,
// keystrokes, prompt regexps or arbitrary lines in the PTY transcript.
type shellAudit struct {
	prefix         []byte
	writer         *biz.CommandWriter
	onReady        func()
	ready, partial atomic.Bool
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

// Install only in this interactive Bash, after its normal login files. If a
// profile replaces PROMPT_COMMAND or has its own DEBUG trap, leave it alone.
// The launch string contains no login, credentials or other user input.
func auditLaunch(nonce string) string {
	// sshd passes the command through the account's own shell first.
	// csh and tcsh reject quoted newlines, and require -l as a single
	// option. Keep the entire outer command on one line.

	// In a PTY write directly to the controlling terminal. A group redirect or
	// exec 2>file must never redirect unmasked events to an application log.
	// For pipe-only transports save the original stream before login scripts.
	// Only these two constant redirects can become part of PROMPT_COMMAND.
	init := `unset PROMPT_COMMAND; if [[ -z $(trap -p DEBUG) ]]; then ` +
		`__ongrid_event() { local msg="${2:0:2048}"; ` +
		// BASH_COMMAND includes here-document bodies. Suppress inline input
		// before emitting even the private control sequence.
		`if [[ $msg == *"<<"* || $msg == *$'\n'* || $msg == *$'\r'* ]]; then ` +
		`msg="${msg%%[[:space:]<]*} [REDACTED]"; ` +
		`elif (( ${#2} > 2048 )); then msg+="…"; fi; msg=${msg//$'\a'/ }; ` +
		`builtin printf '\033]777;ongrid;` + nonce + `;%s%s\007' "$1" "$msg" `
	hook := `; }; if __ongrid_event R ""; then trap '__ongrid_event C "$BASH_COMMAND"' DEBUG; fi; fi`
	script := `case "$SHELL" in */bash) ` +
		`if [ -t 0 ] || [ -t 1 ] || [ -t 2 ]; then _ongrid_out='>/dev/tty'; ` +
		`else exec 9>&2; _ongrid_out='>&9'; fi; ` +
		`export PROMPT_COMMAND=` + shellQuote(init) + `"$_ongrid_out"` + shellQuote(hook) +
		` ;; */csh|*/tcsh) exec "$SHELL" -l ;; esac; exec "${SHELL:-/bin/sh}" -il`
	return "exec /bin/sh -c " + shellQuote(script)
}

func startShell(sess *ssh.Session, store biz.CommandStore, sid string, log *slog.Logger) (*shellAudit, error) {
	if store == nil {
		return nil, sess.Shell()
	}
	nonce := uuid.NewString()
	if err := sess.Start(auditLaunch(nonce)); err != nil {
		// Appliances may support only SSH shell requests.
		if err = sess.Shell(); err != nil {
			return nil, err
		}
		return &shellAudit{}, nil
	}
	return &shellAudit{prefix: []byte("\x1b]777;ongrid;" + nonce + ";"), writer: biz.NewCommandWriter(store, sid, log)}, nil
}

func (a *shellAudit) finish(store biz.CommandStore, sid string, log *slog.Logger) {
	status := "unavailable"
	if a.writer != nil {
		if a.ready.Load() {
			status = "bash"
		}
		if !a.writer.Close() || a.partial.Load() {
			status = "partial"
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := store.SetStatus(ctx, sid, status); err != nil || status == "partial" {
		log.Warn("webshell: incomplete command audit", "session_id", sid, "state", status)
	}
}

// Consume only our per-session control sequence, including when it spans
// network reads. Pass other ANSI sequences through immediately. The parser
// never buffers an unbounded string from a broken or hostile terminal.
func (a *shellAudit) filter(src io.Reader) io.Reader {
	if a == nil || a.writer == nil {
		return src
	}
	return &eventReader{src: src, a: a}
}

type eventReader struct {
	src     io.Reader
	a       *shellAudit
	pending []byte
	out     []byte
	err     error
}

func (r *eventReader) Read(p []byte) (int, error) {
	for len(r.out) == 0 && r.err == nil {
		n, err := r.src.Read(p)
		if err != nil && err != io.EOF {
			r.a.partial.Store(true)
		}
		r.err = err
		b := append(r.pending, p[:n]...)
		r.pending = nil
		prefix := r.a.prefix
		for len(b) > 0 {
			i := bytes.Index(b, prefix)
			if i < 0 {
				// A partial prefix must start at the final escape byte.
				j := bytes.LastIndexByte(b, 0x1b)
				if err == nil && j >= 0 && bytes.HasPrefix(prefix, b[j:]) {
					r.pending = append(r.pending, b[j:]...)
					b = b[:j]
				}
				r.out = append(r.out, b...)
				break
			}
			r.out = append(r.out, b[:i]...)
			b = b[i:]
			end := bytes.IndexByte(b, '\a')
			if end < 0 {
				if len(b) > 12<<10 || err != nil {
					r.a.partial.Store(true)
				} else {
					r.pending = append(r.pending, b...)
				}
				break
			}
			payload := b[len(prefix):end]
			if len(payload) == 1 && payload[0] == 'R' {
				if r.a.ready.CompareAndSwap(false, true) && r.a.onReady != nil {
					r.a.onReady()
				}
			} else if len(payload) > 1 && len(payload) <= 12<<10 && payload[0] == 'C' && r.a.ready.Load() {
				if !r.a.writer.Record(string(payload[1:])) {
					r.a.partial.Store(true)
				}
			} else {
				r.a.partial.Store(true)
			}
			b = b[end+1:]
		}
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	if len(r.out) == 0 {
		return n, r.err
	}
	return n, nil
}
