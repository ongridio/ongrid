package webshell

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"
	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/webshell"
	"github.com/ongridio/ongrid/internal/manager/data/webshell/store"
	model "github.com/ongridio/ongrid/internal/manager/model/webshell"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

type localSSH string

func (addr localSSH) OpenStream(ctx context.Context, _ uint64) (io.ReadWriteCloser, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", string(addr))
}

// Perform a real SSH handshake on loopback. No host credentials or external
// daemon are needed. The channel deliberately does not echo the input.
func recordingSSH(t *testing.T, password string, run func(ssh.Channel, <-chan *ssh.Request)) (localSSH, string) {
	t.Helper()
	return sessionSSH(t, password, "shell", func(ch ssh.Channel, reqs <-chan *ssh.Request, _ []byte) {
		run(ch, reqs)
	})
}

func sessionSSH(t *testing.T, password, requestType string, run func(ssh.Channel, <-chan *ssh.Request, []byte)) (localSSH, string) {
	t.Helper()
	config := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
		if string(pass) != password {
			return nil, errors.New("bad password")
		}
		return nil, nil
	}}
	return serveSSH(t, config, requestType, run)
}

func serveSSH(t *testing.T, config *ssh.ServerConfig, requestType string, run func(ssh.Channel, <-chan *ssh.Request, []byte)) (localSSH, string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	t.Cleanup(func() { ln.Close(); <-stopped })
	handle := func(conn net.Conn) {
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		server, channels, requests, err := ssh.NewServerConn(conn, config)
		if err != nil {
			return
		}
		defer server.Close()
		go ssh.DiscardRequests(requests)
		for next := range channels {
			ch, reqs, err := next.Accept()
			if err != nil {
				return
			}
			defer ch.Close()
			for req := range reqs {
				if err = req.Reply(req.Type == "pty-req" || req.Type == requestType, nil); err != nil {
					return
				}
				if req.Type == requestType {
					run(ch, reqs, req.Payload)
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{0}))
					return
				}
			}
		}
	}
	go func() {
		defer close(stopped)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			handle(conn)
		}
	}()
	return localSSH(ln.Addr().String()), ssh.FingerprintSHA256(signer.PublicKey())
}

func recordingHandler(t *testing.T, dir string, addr localSSH) *Handler {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"))
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err = store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	repo := store.NewRepo(db)
	h := NewHandler(addr, biz.NewRouter(), store.NewRecorder(repo), biz.NewAccess(repo), nil, nil, nil)
	h.SetRecordings(store.NewRecordings(repo, dir, 24*time.Hour))
	h.SetCommands(store.NewCommands(repo, 180*24*time.Hour))
	return h
}

func openRecordingShell(t *testing.T, h *Handler, pass, fingerprint string, wantRecording bool) (*chi.Mux, *websocket.Conn) {
	t.Helper()
	mux := chi.NewRouter()
	h.Register(mux)
	h.RegisterPublic(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	token, _, err := h.mintTicket(shellTicket{UserID: 1, DeviceID: 9, EdgeID: 42, Port: 22, ClientIP: "127.0.0.1", SSHUser: "tester", Password: pass, AcceptedHostKey: fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/devices/9/shell?ticket="+token, http.Header{"Origin": {server.URL}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	if err := ws.WriteJSON(openMsg{Type: "open", Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	var ready struct {
		Type         string
		Recording    bool
		CommandAudit bool `json:"command_audit"`
	}
	if err = ws.ReadJSON(&ready); err != nil || ready.Type != "ready" || ready.Recording != wantRecording || ready.CommandAudit {
		t.Fatalf("open: %+v %v", ready, err)
	}
	return mux, ws
}

func TestDrainAfterSocketFailure(t *testing.T) {
	// A closed server socket makes the very first write fail deterministically,
	// while the SSH reader already holds additional output and another command.
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		accepted <- conn
	}))
	defer server.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	conn := <-accepted
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	h := recordingHandler(t, t.TempDir(), "")
	id := uuid.NewString()
	if err := h.audit.Open(t.Context(), &model.Session{ID: id, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	br := newBridge(conn, h.log)
	h.router.Register(id, br, biz.ActiveSession{SessionID: id})
	defer h.router.Unregister(id)
	var stops []string
	br.killHook = func(reason string) { stops = append(stops, reason) }
	br.recording, err = h.recordings.Start(t.Context(), id, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "\x1b]777;ongrid;test;"
	a := &shellAudit{prefix: []byte(prefix), writer: biz.NewCommandWriter(h.commands, id, h.log)}
	data := strings.Repeat("x", 20000)
	src := strings.NewReader(prefix + "R\a" + prefix + "Cecho hello\a" + data + prefix + "Cpwd\a" + "tail")
	pumpReaderToBridge(br, a.filter(src), h.router, id)
	a.finish(h.commands, id, h.log)
	if err := br.recording.Close(); err != nil {
		t.Fatal(err)
	}
	h.closeAudit(id, br, 0, model.TerminatedByDisconnect)
	if len(stops) != 1 || stops[0] != model.TerminatedByDisconnect {
		t.Errorf("expected one disconnect signal, got %v", stops)
	}
	if src.Len() != 0 || h.router.StdoutBytes(id) != uint64(len(data)+4) {
		t.Errorf("%d unread bytes, %d counted", src.Len(), h.router.StdoutBytes(id))
	}
	page, err := h.commands.Search(t.Context(), id, "", 0)
	if err != nil || len(page.Items) != 2 || page.Items[0].Command != "pwd" {
		t.Errorf("lost command after socket failure: count=%d err=%v", len(page.Items), err)
	}
	f, err := h.recordings.Open(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil || !bytes.Contains(raw, []byte("tail")) || bytes.Contains(raw, []byte("]777;ongrid;")) {
		t.Errorf("invalid recording tail: %v", err)
	}
}

// Keep the transport separate from the browser socket so a tunnel drop
// exercises Session.Wait without a simultaneous WebSocket read failure.
type observedSSH struct {
	localSSH
	opened chan io.ReadWriteCloser
}

func (s observedSSH) OpenStream(ctx context.Context, edgeID uint64) (io.ReadWriteCloser, error) {
	stream, err := s.localSSH.OpenStream(ctx, edgeID)
	if err == nil {
		s.opened <- stream
	}
	return stream, err
}

func TestSSHExitClassification(t *testing.T) {
	for _, tc := range []struct {
		name, reason, audit string
		code                int
	}{
		{"success", model.TerminatedBySSHExit, "bash", 0},
		{"nonzero", model.TerminatedBySSHExit, "bash", 7},
		{"missing-status", model.TerminatedByDisconnect, "partial", -1},
		{"tunnel-drop", model.TerminatedByDisconnect, "partial", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, fp := sessionSSH(t, "test", "exec", func(ch ssh.Channel, _ <-chan *ssh.Request, payload []byte) {
				var req struct{ Command string }
				if err := ssh.Unmarshal(payload, &req); err != nil {
					t.Error(err)
					return
				}
				_, rest, _ := strings.Cut(req.Command, "]777;ongrid;")
				nonce, _, _ := strings.Cut(rest, ";")
				prefix := "\x1b]777;ongrid;" + nonce + ";"
				if _, err := io.WriteString(ch, prefix+"R\a"+prefix+"Cpwd\a"+"ready"); err != nil {
					t.Error(err)
					return
				}
				switch tc.name {
				case "tunnel-drop":
					_, _ = io.Copy(io.Discard, ch)
				case "nonzero":
					if _, err := ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{7})); err != nil {
						t.Error(err)
					}
					_ = ch.Close()
				case "missing-status":
					_ = ch.Close()
				}
			})
			h := recordingHandler(t, t.TempDir(), addr)
			transport := observedSSH{addr, make(chan io.ReadWriteCloser, 1)}
			h.streamer = transport
			_, ws := openRecordingShell(t, h, "test", fp, true)
			stream := <-transport.opened
			var exit *int
			wantClose := websocket.CloseNormalClosure
			if tc.reason == model.TerminatedByDisconnect {
				wantClose = websocket.CloseInternalServerErr
			}
			for {
				kind, data, err := ws.ReadMessage()
				if err != nil {
					if !websocket.IsCloseError(err, wantClose) {
						t.Errorf("WebSocket close: %v, want %d", err, wantClose)
					}
					break
				}
				if kind == websocket.BinaryMessage {
					if tc.name == "tunnel-drop" {
						if err := stream.Close(); err != nil {
							t.Fatal(err)
						}
					}
					continue
				}
				var frame struct {
					Type string
					Code *int `json:"exit_code"`
				}
				if err := json.Unmarshal(data, &frame); err != nil {
					t.Fatal(err)
				}
				if frame.Type == "exit" {
					if frame.Code == nil || exit != nil {
						t.Fatal("missing exit code or duplicate exit frame")
					}
					exit = frame.Code
				}
			}
			if (exit != nil) != (tc.reason == model.TerminatedBySSHExit) || (exit != nil && *exit != tc.code) {
				t.Errorf("incorrect exit frame for %s", tc.name)
			}
			hist, err := h.audit.List(t.Context(), 1, "")
			if err != nil || len(hist) != 1 {
				t.Fatal("missing session", err)
			}
			row := hist[0]
			if row.TerminatedBy != tc.reason || row.ExitCode != tc.code || row.CommandAudit != tc.audit {
				t.Errorf("reason=%q code=%d audit=%q", row.TerminatedBy, row.ExitCode, row.CommandAudit)
			}
			page, err := h.commands.Search(t.Context(), row.ID, "", 0)
			if err != nil || len(page.Items) != 1 || page.Items[0].Command != "pwd" || !h.recordings.Available(row.ID) {
				t.Fatal("lost buffered command or recording", err)
			}
		})
	}
}

func TestBrowserDisconnectMarksPartial(t *testing.T) {
	addr, fp := sessionSSH(t, "test", "exec", func(ch ssh.Channel, _ <-chan *ssh.Request, payload []byte) {
		var req struct{ Command string }
		if err := ssh.Unmarshal(payload, &req); err != nil {
			t.Error(err)
			return
		}
		_, rest, _ := strings.Cut(req.Command, "]777;ongrid;")
		nonce, _, _ := strings.Cut(rest, ";")
		prefix := "\x1b]777;ongrid;" + nonce + ";"
		if _, err := io.WriteString(ch, prefix+"R\a"+prefix+"Cpwd\a"+"ready"); err != nil {
			t.Error(err)
			return
		}
		_, _ = io.Copy(io.Discard, ch)
	})
	h := recordingHandler(t, t.TempDir(), addr)
	_, ws := openRecordingShell(t, h, "test", fp, true)
	for {
		kind, data, err := ws.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if kind == websocket.BinaryMessage && string(data) == "ready" {
			break
		}
	}
	if err := ws.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(h.router.Active()) != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond * 5)
	}
	hist, err := h.audit.List(t.Context(), 1, "")
	if err != nil || len(hist) != 1 {
		t.Fatal("missing audit session", err)
	}
	row := hist[0]
	if row.TerminatedBy != model.TerminatedByDisconnect || row.ExitCode != -1 || row.CommandAudit != "partial" || !h.recordings.Available(row.ID) {
		t.Fatalf("unexpected disconnect audit: cause=%q code=%d state=%q", row.TerminatedBy, row.ExitCode, row.CommandAudit)
	}
}

func TestWebSSHRecording(t *testing.T) {
	const hidden = "input-without-echo"
	const pass = "ephemeral-test-login"
	dir := t.TempDir()
	tail := strings.Repeat("z", 20000) + "终端结束\r\n"
	addr, fingerprint := recordingSSH(t, pass, func(ch ssh.Channel, reqs <-chan *ssh.Request) {
		if r := <-reqs; r == nil || r.Type != "window-change" {
			return
		}
		data := make([]byte, len(hidden))
		if _, err := io.ReadFull(ch, data); err != nil || string(data) != hidden {
			return
		}
		_, _ = ch.Stderr().Write([]byte("stderr\r\n"))
		_, _ = ch.Write([]byte(tail))
	})
	h := recordingHandler(t, dir, addr)
	mux, ws := openRecordingShell(t, h, pass, fingerprint, true)
	sid := h.router.Active()[0].SessionID
	path := "/v1/webshell/sessions/" + sid + "/recording"
	get := func(role, path string) *httptest.ResponseRecorder {
		t.Helper()
		ctx := auditctx.WithSlot(t.Context())
		if role != "" {
			ctx = tenantctx.With(ctx, tenantctx.Tenant{UserID: 5, Role: role})
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil).WithContext(ctx))
		if w.Code == 200 && strings.HasSuffix(path, "/recording") {
			ev, ok := auditctx.GetAuditEvent(ctx)
			if !ok || ev.Action != auditctx.ActionWebshellReplay || ev.ResourceID != sid || ev.Payload != nil {
				t.Fatalf("audit: %+v", ev)
			}
		}
		return w
	}
	if w := get("admin", path); w.Code != 404 {
		t.Fatalf("active recording: %d", w.Code)
	}
	if err := ws.WriteJSON(ctlMsg{Type: "resize", Cols: 120, Rows: 30}); err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, []byte(hidden)); err != nil {
		t.Fatal(err)
	}
	var seen bytes.Buffer
	for {
		mt, p, err := ws.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if mt == websocket.TextMessage {
			if !bytes.Contains(p, []byte(`"type":"exit"`)) {
				t.Fatalf("unexpected frame %s", p)
			}
			break
		}
		seen.Write(p)
	}
	if !strings.Contains(seen.String(), "终端结束") || !strings.Contains(seen.String(), "stderr") {
		t.Fatal("last output lost")
	}
	for role, want := range map[string]int{"": 401, "viewer": 403, "user": 403} {
		if w := get(role, path); w.Code != want {
			t.Fatalf("role %q status %d", role, w.Code)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(h.router.Active()) != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	for _, role := range []string{"viewer", "admin"} {
		list := get(role, "/v1/webshell/sessions")
		if list.Code != 200 || strings.Contains(list.Body.String(), "recording_available") != (role == "admin") {
			t.Fatalf("list %s: %s", role, list.Body.String())
		}
	}
	w := get("admin", path)
	disk, err := os.ReadFile(filepath.Join(dir, sid+".cast.gz"))
	if err != nil {
		t.Fatal(err)
	}
	z, err := gzip.NewReader(bytes.NewReader(disk))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	raw, err := io.ReadAll(z)
	if err != nil || w.Code != 200 || !bytes.Equal(w.Body.Bytes(), raw) || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("replay: %d %v", w.Code, err)
	}
	if bytes.Contains(raw, []byte(hidden)) || bytes.Contains(raw, []byte(pass)) {
		t.Fatal("input or credentials recorded")
	}
	var replay strings.Builder
	var resized bool
	lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
	for _, line := range lines[1:] {
		var event []any
		if err = json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		switch event[1] {
		case "o":
			replay.WriteString(event[2].(string))
		case "r":
			resized = event[2] == "120x30"
		default:
			t.Fatal("unexpected event")
		}
	}
	if !resized || replay.String() != seen.String() {
		t.Fatal("replay differs from websocket")
	}
}

func TestOlderRecordingPages(t *testing.T) {
	h := recordingHandler(t, t.TempDir(), "")
	now := time.Now().UTC()
	for i := 0; i < 52; i++ {
		if err := h.audit.Open(t.Context(), &model.Session{ID: uuid.NewString(), StartedAt: now, EndedAt: &now}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(role, before string) *httptest.ResponseRecorder {
		ctx := tenantctx.With(t.Context(), tenantctx.Tenant{UserID: 2, Role: role})
		w := httptest.NewRecorder()
		h.listSessions(w, httptest.NewRequest("GET", "/v1/webshell/sessions?before="+before, nil).WithContext(ctx))
		return w
	}
	seen := map[string]bool{}
	before := ""
	for _, count := range []int{50, 2} {
		var page struct {
			Items []struct{ ID string } `json:"items"`
			Next  string                `json:"next_before"`
		}
		w := get("admin", before)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != count {
			t.Fatalf("expected %d sessions, got %s", count, w.Body.String())
		}
		for _, row := range page.Items {
			if seen[row.ID] || row.ID == "" {
				t.Fatal("duplicate or empty ID")
			}
			seen[row.ID] = true
		}
		before = page.Next
		if count == 50 && (before == "" || get("viewer", before).Code != 403) {
			t.Fatal("older history must be restricted to administrators")
		}
	}
	if before != "" || get("admin", "bad").Code != 400 {
		t.Fatal("invalid cursor handling")
	}
}

func TestWebSSHAdminKillAndRecordingFallback(t *testing.T) {
	for _, mode := range []string{"enabled", "disabled", "unwritable"} {
		t.Run(mode, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "recordings")
			if mode == "unwritable" {
				if err := os.WriteFile(dir, []byte("blocked"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			addr, fp := recordingSSH(t, "test", func(ch ssh.Channel, _ <-chan *ssh.Request) {
				_, _ = ch.Write([]byte("connected"))
				_, _ = io.Copy(io.Discard, ch)
			})
			h := recordingHandler(t, dir, addr)
			if mode == "disabled" {
				h.SetRecordings(nil)
			}
			_, ws := openRecordingShell(t, h, "test", fp, mode == "enabled")
			buf := make([]byte, 0, 9)
			for len(buf) < 9 {
				mt, data, err := ws.ReadMessage()
				if err != nil || mt != websocket.BinaryMessage {
					t.Fatalf("output: %v %v", mt, err)
				}
				buf = append(buf, data...)
			}
			sid := h.router.Active()[0].SessionID
			if string(buf) != "connected" || !h.router.Kill(sid, model.TerminatedByAdminKill) {
				t.Fatal("session unavailable")
			}
			if _, _, err := ws.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				t.Fatalf("close: %v", err)
			}
			rows, err := h.audit.List(t.Context(), 1, "")
			if err != nil || len(rows) != 1 || rows[0].TerminatedBy != model.TerminatedByAdminKill || rows[0].BytesStdout != 9 {
				t.Fatalf("audit lost: %v %v", rows, err)
			}
			if mode == "enabled" {
				f, err := h.recordings.Open(t.Context(), sid)
				if err != nil {
					t.Fatal(err)
				}
				f.Close()
			} else if mode == "disabled" {
				if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("recorded when disabled")
				}
			}
		})
	}
}

func TestReplayNeverServesCorruptGzipPrefix(t *testing.T) {
	dir := t.TempDir()
	h := recordingHandler(t, dir, "")
	id := uuid.NewString()
	now := time.Now().UTC()
	if err := h.audit.Open(t.Context(), &model.Session{ID: id, SSHUser: "tester", StartedAt: now, EndedAt: &now}); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	_, _ = io.WriteString(z, "{\"version\":2,\"width\":80,\"height\":24}\n[0,\"o\",\"first\"]\n")
	if err := z.Flush(); err != nil {
		t.Fatal(err)
	}
	prefix := b.Len()
	_, _ = io.WriteString(z, "[2,\"o\",\"last\"]\n")
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	badCRC := bytes.Clone(b.Bytes())
	badCRC[len(badCRC)-8] ^= 1
	mux := chi.NewRouter()
	h.Register(mux)
	ctx := tenantctx.With(t.Context(), tenantctx.Tenant{Role: "admin", UserID: 1})
	for name, raw := range map[string][]byte{"truncated": b.Bytes()[:prefix], "bad checksum": badCRC, "trailing bytes": append(bytes.Clone(b.Bytes()), 1), "bad header": []byte("broken")} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, id+".cast.gz"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest("GET", "/v1/webshell/sessions/"+id+"/recording", nil).WithContext(ctx))
			if w.Code != http.StatusUnprocessableEntity || strings.Contains(w.Body.String(), "first") {
				t.Fatalf("damaged recording served, HTTP %d", w.Code)
			}
		})
	}
}
