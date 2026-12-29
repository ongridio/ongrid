package webshell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/creack/pty"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"

	biz "github.com/ongridio/ongrid/internal/manager/biz/webshell"
	model "github.com/ongridio/ongrid/internal/manager/model/webshell"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

type commandLog struct {
	events []biz.CommandEvent
	status string
}

func (s *commandLog) Append(_ context.Context, _ string, e []biz.CommandEvent) error {
	s.events = append(s.events, e...)
	return nil
}
func (s *commandLog) SetStatus(_ context.Context, _ string, status string) error {
	s.status = status
	return nil
}
func (s *commandLog) Search(context.Context, string, string, uint64) (biz.CommandPage, error) {
	return biz.CommandPage{}, nil
}

func TestCommandFramesAcrossReads(t *testing.T) {
	var store commandLog
	prefix := "\x1b]777;ongrid;test;"
	a := &shellAudit{prefix: []byte(prefix), writer: biz.NewCommandWriter(&store, "test", slog.Default())}
	visible := "\x1b[31m$ echo forged\r\n\x1b[0m"
	wire := visible + prefix + "R\a" + prefix + "Ccd /tmp\a" + prefix + "Ccurl --header 'Authorization: Bearer private-value'\a" + "\x1b]0;title\aend"
	out, err := io.ReadAll(a.filter(iotest.OneByteReader(strings.NewReader(wire))))
	a.finish(&store, "test", slog.Default())
	if err != nil || string(out) != visible+"\x1b]0;title\aend" {
		t.Fatalf("visible: %q %v", out, err)
	}
	if store.status != "bash" || len(store.events) != 2 || store.events[0].Text != "cd /tmp" || store.events[1].Text != "curl [REDACTED]" {
		t.Fatal("command recognition or masking failed")
	}
}

func TestBashAuditRedirectsAndInlineInput(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("Bash unavailable")
	}
	for _, mode := range []string{"pty", "pipes"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			home := t.TempDir()
			launch := strings.Replace(auditLaunch("test"), " -il", " --noprofile --norc -i", 1)
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", launch)
			cmd.Dir = home
			cmd.Env = []string{"SHELL=" + bash, "HOME=" + home, "HISTFILE=/dev/null", "TERM=dumb", "PATH=/bin:/usr/bin"}
			script := "cat >/dev/null <<'END'\nsample-body\nEND\n" +
				"{ : --token sample-arg; echo grouped; } 2>group.log\n" +
				"exec 2>shell.log\npwd\necho finished\nexit\n"
			var raw []byte
			var err error
			if mode == "pty" {
				tty, startErr := pty.Start(cmd)
				if startErr != nil {
					t.Fatal(startErr)
				}
				defer tty.Close()
				if _, err = io.WriteString(tty, script); err == nil {
					raw, err = io.ReadAll(tty)
					// Linux reports EIO on the master once the last slave closes.
					if errors.Is(err, syscall.EIO) {
						err = nil
					}
				}
				if err != nil {
					cancel()
				}
				err = errors.Join(err, cmd.Wait())
			} else {
				cmd.Stdin = strings.NewReader(script)
				raw, err = cmd.CombinedOutput()
			}
			if err != nil {
				t.Fatal(err)
			}

			prefix := []byte("\x1b]777;ongrid;test;")
			for _, name := range []string{"group.log", "shell.log"} {
				logData, err := os.ReadFile(filepath.Join(home, name))
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(logData, prefix) || bytes.Contains(logData, []byte("sample-arg")) {
					t.Errorf("audit event leaked to %s", name)
				}
			}
			// The terminal itself can echo input. Only inspect event bodies.
			for _, part := range bytes.Split(raw, prefix)[1:] {
				payload, _, _ := bytes.Cut(part, []byte{'\a'})
				if bytes.Contains(payload, []byte("sample-body")) {
					t.Error("here-document body sent in audit event")
				}
			}
			var store commandLog
			a := &shellAudit{prefix: prefix, writer: biz.NewCommandWriter(&store, "test", slog.Default())}
			visible, err := io.ReadAll(a.filter(bytes.NewReader(raw)))
			a.finish(&store, "test", slog.Default())
			if err != nil || store.status != "bash" || bytes.Contains(visible, prefix) {
				t.Fatalf("command stream status=%q error=%v", store.status, err)
			}
			got := map[string]bool{}
			for _, e := range store.events {
				got[e.Text] = true
			}
			for _, want := range []string{"cat [REDACTED]", "[REDACTED]", "echo grouped", "pwd", "echo finished", "exit"} {
				if !got[want] {
					t.Errorf("missing command %q", want)
				}
			}
		})
	}
}

func TestBashIntegrationHidesNonEchoInput(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("Bash not installed")
	}
	for _, mode := range []string{"disabled", "storage-error"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			addr, fp := sessionSSH(t, "test", "exec", func(ch ssh.Channel, _ <-chan *ssh.Request, payload []byte) {
				var request struct{ Command string }
				if ssh.Unmarshal(payload, &request) != nil {
					t.Error("invalid SSH exec request")
					return
				}
				_, rest, _ := strings.Cut(request.Command, "]777;ongrid;")
				nonce, _, _ := strings.Cut(rest, ";")
				id, err := uuid.Parse(nonce)
				if err != nil || request.Command != auditLaunch(id.String()) {
					t.Error("missing or invalid command integration")
					return
				}
				// Run only our own launcher, with no developer login scripts.
				launch := strings.Replace(auditLaunch(id.String()), " -il", " --noprofile --norc -i", 1)
				cmd := exec.CommandContext(ctx, "/bin/sh", "-c", launch)
				cmd.Env = []string{"SHELL=" + bash, "PATH=/bin:/usr/bin", "HOME=" + home, "HISTFILE=/dev/null", "TERM=dumb"}
				cmd.Stdin = strings.NewReader("cd /tmp\ncat >/dev/null <<'END'\nsample-body\nEND\nread -s value\nprivate-value\necho hello\nexit\n")
				raw, err := cmd.CombinedOutput()
				if err != nil {
					t.Errorf("bash integration: %v", err)
					return
				}
				_, _ = ch.Write(raw)
			})
			dir := filepath.Join(home, "recordings")
			h := recordingHandler(t, dir, addr)
			if mode == "disabled" {
				h.SetRecordings(nil)
			} else if err := os.WriteFile(dir, []byte("not a directory"), 0600); err != nil {
				t.Fatal(err)
			}
			_, ws := openRecordingShell(t, h, "test", fp, false)
			var output bytes.Buffer
			confirmed := false
			for {
				kind, frame, err := ws.ReadMessage()
				if err != nil {
					t.Fatal(err)
				}
				if kind == websocket.TextMessage {
					if bytes.Contains(frame, []byte(`"type":"command_audit"`)) && bytes.Contains(frame, []byte(`"enabled":true`)) {
						if confirmed {
							t.Fatal("duplicate acknowledgement")
						}
						confirmed = true
						continue
					}
					if !bytes.Contains(frame, []byte(`"type":"exit"`)) {
						t.Fatal("expected SSH exit")
					}
					break
				}
				output.Write(frame)
			}
			if !confirmed {
				t.Fatal("Bash acknowledgement missing")
			}
			if !strings.Contains(output.String(), "hello") || strings.Contains(output.String(), "]777;ongrid;") {
				t.Fatal("WebSSH output missing or contained an audit marker")
			}
			page, err := h.commands.Search(t.Context(), "", "", 0)
			if err != nil || len(page.Items) != 5 {
				t.Fatalf("expected 5 commands, got %d, error %v", len(page.Items), err)
			}
			for i, want := range []string{"exit", "echo hello", "read -s value", "cat [REDACTED]", "cd /tmp"} {
				if page.Items[i].Command != want {
					t.Fatalf("unexpected command at index %d", i)
				}
			}
		})
	}
}

func TestCommandSearchIndependentAndAdminOnly(t *testing.T) {
	h := recordingHandler(t, t.TempDir(), "")
	h.SetRecordings(nil)
	id := uuid.NewString()
	if err := h.audit.Open(t.Context(), &model.Session{ID: id, StartedAt: time.Now(), SSHUser: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := h.commands.Append(t.Context(), id, []biz.CommandEvent{{At: time.Now(), Text: "whoami"}}); err != nil {
		t.Fatal(err)
	}
	mux := chi.NewRouter()
	h.Register(mux)
	for role, status := range map[string]int{"": 401, "viewer": 403, "user": 403, "admin": 200} {
		ctx := auditctx.WithSlot(t.Context())
		if role != "" {
			ctx = tenantctx.With(ctx, tenantctx.Tenant{Role: role, UserID: 5})
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/v1/webshell/commands/search", strings.NewReader(`{"query":"who"}`)).WithContext(ctx))
		if w.Code != status {
			t.Fatalf("role %s: %d", role, w.Code)
		}
		if role == "admin" {
			var res biz.CommandPage
			if json.Unmarshal(w.Body.Bytes(), &res) != nil || len(res.Items) != 1 || res.Items[0].Command != "whoami" || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
				t.Fatal("missing result")
			}
			ev, ok := auditctx.GetAuditEvent(ctx)
			if !ok || ev.Action != auditctx.ActionWebshellCommands || ev.Payload != nil {
				t.Fatal("missing audit event or exposed query")
			}
		}
	}
}

func TestShellLauncherCompatibility(t *testing.T) {
	for _, name := range []string{"bash", "csh", "tcsh", "zsh", "dash", "ksh", "sh"} {
		t.Run(name, func(t *testing.T) {
			shell, err := exec.LookPath(name)
			if err != nil {
				t.Skip("not installed")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			home := t.TempDir()
			launch := auditLaunch("test")
			if strings.ContainsAny(launch, "\r\n") {
				t.Fatal("multiline launch string")
			}
			// Use the real outer parser, but skip Bash login files in CI.
			if name == "bash" {
				launch = strings.Replace(launch, " -il", " --noprofile --norc -i", 1)
			}
			cmd := exec.CommandContext(ctx, shell, "-c", launch)
			cmd.Dir = home
			cmd.Env = []string{"SHELL=" + shell, "PATH=/usr/bin:/bin", "HOME=" + home, "ZDOTDIR=" + home, "TERM=dumb", "HISTFILE=/dev/null"}
			cmd.Stdin = strings.NewReader("echo connected\nexit\n")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil || !bytes.Contains(out, []byte("connected")) {
				t.Fatalf("shell failed: %v", err)
			}
			if strings.Contains(stderr.String(), ";test;R") != (name == "bash") {
				t.Fatal("incorrect command capture status")
			}
		})
	}
}

func TestNoCommandConfirmationWithoutMarker(t *testing.T) {
	addr, fp := sessionSSH(t, "test", "exec", func(ch ssh.Channel, _ <-chan *ssh.Request, _ []byte) { _, _ = ch.Write([]byte("plain shell\r\n")) })
	h := recordingHandler(t, t.TempDir(), addr)
	_, ws := openRecordingShell(t, h, "test", fp, true)
	for {
		kind, data, err := ws.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if kind == websocket.TextMessage {
			if !bytes.Contains(data, []byte(`"type":"exit"`)) {
				t.Fatal("unconfirmed audit reported as active")
			}
			break
		}
	}
	hist, err := h.audit.List(t.Context(), 1, "")
	if err != nil || len(hist) != 1 || hist[0].CommandAudit != "unavailable" || !h.recordings.Available(hist[0].ID) {
		t.Fatal("unsupported shell should retain a recording only")
	}
}

func TestBashLoopAuditBounded(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("Bash unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	id := uuid.NewString()
	h := recordingHandler(t, t.TempDir(), "")
	if err := h.audit.Open(ctx, &model.Session{ID: id, SSHUser: "tester", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	launch := strings.Replace(auditLaunch(id), " -il", " --noprofile --norc -i", 1)
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", launch)
	cmd.Env = []string{"SHELL=" + bash, "HOME=" + t.TempDir(), "HISTFILE=/dev/null", "TERM=dumb", "PATH=/bin:/usr/bin"}
	cmd.Stdin = strings.NewReader("for i in {1..1000}; do :; done\necho after-loop\nexit\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	prefix := []byte("\x1b]777;ongrid;" + id + ";")
	a := &shellAudit{prefix: prefix, writer: biz.NewCommandWriter(h.commands, id, slog.Default())}
	_, err = io.Copy(io.Discard, a.filter(bytes.NewReader(out)))
	a.finish(h.commands, id, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	page, err := h.commands.Search(ctx, id, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var total uint64
	var after bool
	for _, item := range page.Items {
		total += item.Occurrences
		after = after || item.Command == "echo after-loop"
	}
	want := bytes.Count(out, append(bytes.Clone(prefix), 'C'))
	t.Logf("events=%d stored rows=%d counted=%d follow-up=%v", want, len(page.Items), total, after)
	if want < 1000 || total != uint64(want) || len(page.Items) > 20 || !after {
		t.Fatal("loop inflated history or lost command events")
	}
}
