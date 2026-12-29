package k8s

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestNewInClusterAPIClientUsesConfiguredServiceAccountDirectory(t *testing.T) {
	dir := t.TempDir()
	for name, contents := range map[string]string{
		"token":     "node-token\n",
		"namespace": "ongrid-system\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	t.Setenv("ONGRID_K8S_SERVICE_ACCOUNT_DIR", dir)
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "6443")

	client, err := newInClusterAPIClient()
	if err != nil {
		t.Fatalf("newInClusterAPIClient() error = %v", err)
	}
	if client.tokenFile != filepath.Join(dir, "token") || client.token != "" {
		t.Fatal("in-cluster client must retain only the configured token path")
	}
	if client.namespace != "ongrid-system" {
		t.Fatalf("namespace = %q, want ongrid-system", client.namespace)
	}
	if client.baseURL != "https://10.0.0.1:6443" {
		t.Fatalf("baseURL = %q, want https://10.0.0.1:6443", client.baseURL)
	}
}

func TestInClusterClientReloadsProjectedToken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ONGRID_K8S_SERVICE_ACCOUNT_DIR", dir)
	// Kubelet swaps the ..data symlink while the visible token link stays put.
	if err := os.Symlink("..data/token", filepath.Join(dir, "token")); err != nil {
		t.Fatal(err)
	}
	project := func(generation, token string) {
		t.Helper()
		if err := os.Mkdir(filepath.Join(dir, generation), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, generation, "token"), []byte(token+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		next := filepath.Join(dir, "..data_tmp")
		if err := os.Symlink(generation, next); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, filepath.Join(dir, "..data")); err != nil {
			t.Fatal(err)
		}
	}
	var accepted atomic.Value
	accepted.Store("Bearer first")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != accepted.Load().(string) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("watch") == "1" {
			_, _ = w.Write([]byte(`{"type":"BOOKMARK","object":{"metadata":{"resourceVersion":"42"}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"metadata":{"resourceVersion":"42"},"items":[]}`))
	}))
	defer srv.Close()

	project("..one", "first")
	c, err := newInClusterAPIClient()
	if err != nil {
		t.Fatal(err)
	}
	c.baseURL = srv.URL
	ctx := t.Context()
	const pods = "/api/v1/pods"
	if rv, err := c.watch(ctx, pods, "41", nil); err != nil || rv != "42" {
		t.Fatalf("initial watch: rv=%q err=%v", rv, err)
	}
	accepted.Store("Bearer second")
	if _, err := c.watch(ctx, pods, "42", nil); err == nil || !strings.Contains(err.Error(), "status=401") {
		t.Fatalf("expected 401 before rotation, got %v", err)
	}
	project("..two", "second")
	if rv, err := c.watch(ctx, pods, "42", nil); err != nil || rv != "42" {
		t.Errorf("reconnected watch: rv=%q err=%v", rv, err)
	}
	if _, rv, err := c.listPods(ctx, ""); err != nil || rv != "42" {
		t.Errorf("list after rotation: rv=%q err=%v", rv, err)
	}
	project("..three", "third")
	accepted.Store("Bearer third")
	if _, err := c.getRaw(ctx, "/api/v1/namespaces/ongrid-system/services/ongrid-edge-telemetry-gateway"); err != nil {
		t.Errorf("service lookup after second rotation: %v", err)
	}
}

func TestInClusterClientRejectsUnavailableTokenAndRecovers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ONGRID_K8S_SERVICE_ACCOUNT_DIR", dir)
	path := filepath.Join(dir, "token")
	write := func(contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("first")
	c, err := newInClusterAPIClient()
	if err != nil {
		t.Fatal(err)
	}
	request := func() (*http.Request, error) {
		return c.newRequest(t.Context(), http.MethodPatch, "/api/v1/nodes/node", nil)
	}
	write(" \n")
	if req, err := request(); err == nil || req != nil {
		t.Fatal("expected empty token to prevent the request")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if req, err := request(); err == nil || req != nil {
		t.Fatal("expected missing token to prevent the request")
	}
	write("recovered\n")
	req, err := request()
	if err != nil || req.Header.Get("Authorization") != "Bearer recovered" {
		t.Fatalf("request did not recover after token was restored: %v", err)
	}
}
