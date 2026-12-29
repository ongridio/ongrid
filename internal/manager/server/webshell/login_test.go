package webshell

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"

	edgebiz "github.com/ongridio/ongrid/internal/manager/biz/edge"
	"github.com/ongridio/ongrid/internal/manager/model/device"
	"github.com/ongridio/ongrid/internal/manager/model/edge"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

// Recordings and login credentials share the process-wide secretbox key.
func TestMain(m *testing.M) {
	if err := os.Setenv("ONGRID_SECRET_KEY", "webssh-test-vault-key"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

type loginDevices struct{ DeviceRepo }

func (loginDevices) Get(_ context.Context, id uint64) (*device.Device, error) {
	edgeID := uint64(42)
	return &device.Device{ID: id, CurrentEdgeID: &edgeID}, nil
}

type loginEdges struct{ edgebiz.Repo }

func (loginEdges) GetByID(_ context.Context, id uint64) (*edge.Edge, error) {
	deviceID := uint64(9)
	return &edge.Edge{ID: id, DeviceID: &deviceID, Status: edge.StatusOnline}, nil
}

func loginRoutes(t *testing.T, addr localSSH) *chi.Mux {
	t.Helper()
	h := recordingHandler(t, t.TempDir(), addr)
	h.devices, h.edges = loginDevices{}, loginEdges{}
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := tenantctx.With(r.Context(), tenantctx.Tenant{UserID: 1, Role: "admin", IsSuperuser: true})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
	h.Register(r)
	h.RegisterPublic(r)
	return r
}

func loginRequest(t *testing.T, r http.Handler, method, endpoint string, body any, want int) []byte {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, "/v1/devices/9/shell/"+endpoint, bytes.NewReader(data))
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), "PRIVATE KEY") || strings.Contains(rec.Body.String(), "test-passphrase") {
		t.Fatal("secret exposed in response")
	}
	if rec.Code != want {
		t.Fatalf("%s %s = %d, want %d: %s", method, endpoint, rec.Code, want, rec.Body.String())
	}
	return rec.Body.Bytes()
}

func openLogin(t *testing.T, server *httptest.Server, input map[string]any, want string) map[string]any {
	t.Helper()
	var response struct{ Ticket string }
	data := loginRequest(t, server.Config.Handler, "POST", "tickets", input, 200)
	if err := json.Unmarshal(data, &response); err != nil || response.Ticket == "" {
		t.Fatalf("ticket: %v", err)
	}
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/devices/9/shell?ticket="+response.Ticket, http.Header{"Origin": {server.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	if err = ws.WriteJSON(openMsg{Type: "open", Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	var frame map[string]any
	if err = ws.ReadJSON(&frame); err != nil || frame["type"] != want {
		t.Fatalf("want %s, got %v (%v)", want, frame, err)
	}
	if want == "ready" {
		if frame["recording"] != true {
			t.Error("recording disabled")
		}
		_, output, err := ws.ReadMessage()
		if err != nil || string(output) != "login ok" {
			t.Fatalf("SSH output = %q %v", output, err)
		}
		if err = ws.ReadJSON(&frame); err != nil || frame["type"] != "exit" {
			t.Fatalf("want exit, got %v (%v)", frame, err)
		}
	}
	return frame
}

func TestPrivateKeyLogin(t *testing.T) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte("test-passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	addr, fp := serveSSH(t, &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if meta.User() != "ops" || string(meta.ClientVersion()) != tunnel.WebshellSSHClientVersion(2222) || !bytes.Equal(key.Marshal(), signer.PublicKey().Marshal()) {
			return nil, errors.New("denied")
		}
		return nil, nil
	}}, "exec", func(ch ssh.Channel, _ <-chan *ssh.Request, _ []byte) { _, _ = ch.Write([]byte("login ok")) })
	routes := loginRoutes(t, addr)
	server := httptest.NewServer(routes)
	defer server.Close()
	input := map[string]any{"ssh_user": "denied", "ssh_port": 2222, "ssh_private_key": string(pem.EncodeToMemory(block)), "ssh_passphrase": "test-passphrase", "save_credential": true}
	if f := openLogin(t, server, input, "host_key_unknown"); f["fingerprint"] != fp {
		t.Fatal(f)
	}
	input["accept_host_key"] = fp
	if f := openLogin(t, server, input, "auth_error"); f["code"] != "private_key_rejected" {
		t.Fatal(f)
	}
	if data := loginRequest(t, routes, "GET", "credentials", nil, 200); !bytes.Contains(data, []byte(`"items":[]`)) {
		t.Fatalf("saved after failure: %s", data)
	}
	input["ssh_user"] = "ops"
	delete(input, "save_credential")
	openLogin(t, server, input, "ready")
	if data := loginRequest(t, routes, "GET", "credentials", nil, 200); !bytes.Contains(data, []byte(`"items":[]`)) {
		t.Fatal("temporary key persisted without opt-in")
	}
	input["save_credential"] = true
	openLogin(t, server, input, "ready")
	var list struct{ Items []map[string]any }
	data := loginRequest(t, routes, "GET", "credentials", nil, 200)
	if err := json.Unmarshal(data, &list); err != nil || len(list.Items) != 1 || list.Items[0]["auth_type"] != "private_key" || bytes.Contains(data, []byte("ciphertext")) {
		t.Fatalf("unexpected metadata: %s", data)
	}
	openLogin(t, server, map[string]any{"credential_id": list.Items[0]["id"]}, "ready")
}

func TestInvalidLogin(t *testing.T) {
	r := loginRoutes(t, "")
	badPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("unreadable")})
	data := loginRequest(t, r, "POST", "tickets", map[string]any{"ssh_user": "ops", "ssh_private_key": string(badPEM)}, 400)
	if !bytes.Contains(data, []byte(`"invalid_ec_pem"`)) {
		t.Fatal("missing EC PEM guidance")
	}
	for _, body := range []map[string]any{
		{"ssh_user": "root", "ssh_pass": "x", "ssh_private_key": ""},
		{"ssh_user": "root", "ssh_pass": "x", "ssh_passphrase": "test-passphrase"},
		{"ssh_user": "root", "ssh_private_key": "not a key"},
		{"credential_id": 1, "ssh_private_key": "key"},
		{"credential_id": 1, "ssh_passphrase": "test-passphrase"},
		{"credential_id": 1, "save_credential": true},
		{"test-passphrase": true},
	} {
		loginRequest(t, r, "POST", "tickets", body, 400)
	}
}

func TestGenerateKeyLogin(t *testing.T) {
	// Simulate the operator provisioning just the returned public key.
	var authorized atomic.Value
	addr, fp := serveSSH(t, &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if meta.User() != "ops" || key.Type() != ssh.KeyAlgoED25519 || strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) != authorized.Load() {
			return nil, errors.New("denied")
		}
		return nil, nil
	}}, "exec", func(ch ssh.Channel, _ <-chan *ssh.Request, _ []byte) { _, _ = ch.Write([]byte("login ok")) })
	routes := loginRoutes(t, addr)
	server := httptest.NewServer(routes)
	defer server.Close()
	loginRequest(t, routes, "POST", "credentials/generate", map[string]any{"ssh_user": "ops", "ssh_private_key": "invalid"}, 400)
	in := map[string]any{"ssh_user": "ops", "ssh_port": 2222}
	data := loginRequest(t, routes, "POST", "credentials/generate", in, 201)
	var view struct {
		ID        uint64
		PublicKey string `json:"public_key"`
	}
	if err := json.Unmarshal(data, &view); err != nil || view.ID == 0 || !strings.HasPrefix(view.PublicKey, "ssh-ed25519 ") {
		t.Fatalf("generate: %s", data)
	}
	loginRequest(t, routes, "POST", "credentials/generate", in, 409)
	authorized.Store(view.PublicKey)
	openLogin(t, server, map[string]any{"credential_id": view.ID, "accept_host_key": fp}, "ready")
}
