package apiclient

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abd-ulbasit/pgoverlay/internal/api"
	"github.com/abd-ulbasit/pgoverlay/internal/engine"
)

// newStub records the last request and replies with the given status/body.
func newStub(t *testing.T, status int, body any) (*httptest.Server, *http.Request, *[]byte) {
	t.Helper()
	var lastReq http.Request
	var lastBody []byte
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastReq = *r
		b := make([]byte, r.ContentLength)
		if r.ContentLength > 0 {
			r.Body.Read(b)
		}
		lastBody = b
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(ts.Close)
	return ts, &lastReq, &lastBody
}

func TestClientSendsBearerTokenAndPaths(t *testing.T) {
	ts, req, _ := newStub(t, http.StatusOK, []api.Branch{{Name: "pr-1", Port: 5}})
	c := New(ts.URL+"/", "tok") // trailing slash must not double up

	branches, err := c.ListBranches(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(branches) != 1 || branches[0].Name != "pr-1" {
		t.Fatalf("branches=%v", branches)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer tok" {
		t.Fatalf("auth header %q", got)
	}
	if req.Method != "GET" || req.URL.Path != "/v1/branches" {
		t.Fatalf("%s %s", req.Method, req.URL.Path)
	}
}

func TestCreateBranchRequestBody(t *testing.T) {
	ts, req, body := newStub(t, http.StatusCreated, api.Branch{Name: "pr-1", Port: 5432, ProxyDatabase: "postgres@pr-1"})
	c := New(ts.URL, "tok")

	b, err := c.CreateBranch(context.Background(), api.CreateBranchRequest{Name: "pr-1", Source: "main", TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if b.ProxyDatabase != "postgres@pr-1" {
		t.Fatalf("branch=%+v", b)
	}
	if req.Method != "POST" || req.URL.Path != "/v1/branches" {
		t.Fatalf("%s %s", req.Method, req.URL.Path)
	}
	var sent api.CreateBranchRequest
	if err := json.Unmarshal(*body, &sent); err != nil {
		t.Fatalf("body %q: %v", *body, err)
	}
	if sent != (api.CreateBranchRequest{Name: "pr-1", Source: "main", TTLSeconds: 60}) {
		t.Fatalf("sent %+v", sent)
	}
}

func TestPathsForNamedResources(t *testing.T) {
	cases := []struct {
		call         func(c *Client) error
		method, path string
		status       int
	}{
		{func(c *Client) error { return c.DestroyBranch(context.Background(), "pr/1") },
			"DELETE", "/v1/branches/pr%2F1", http.StatusNoContent},
		{func(c *Client) error { _, err := c.ResetBranch(context.Background(), "pr-1"); return err },
			"POST", "/v1/branches/pr-1/reset", http.StatusOK},
		{func(c *Client) error { _, err := c.RecoverBranch(context.Background(), "pr-1"); return err },
			"POST", "/v1/branches/pr-1/recover", http.StatusOK},
		{func(c *Client) error { _, err := c.GetBranch(context.Background(), "pr-1"); return err },
			"GET", "/v1/branches/pr-1", http.StatusOK},
		{func(c *Client) error { return c.RemoveSource(context.Background(), "main") },
			"DELETE", "/v1/sources/main", http.StatusNoContent},
		{func(c *Client) error {
			_, err := c.RefreshSource(context.Background(), "main", api.RefreshSourceRequest{Password: "pw"})
			return err
		},
			"POST", "/v1/sources/main/refresh", http.StatusOK},
		{func(c *Client) error { _, err := c.ListSources(context.Background()); return err },
			"GET", "/v1/sources", http.StatusOK},
		{func(c *Client) error {
			_, err := c.CreateSource(context.Background(), api.CreateSourceRequest{Name: "main", Host: "h", Password: "pw"})
			return err
		}, "POST", "/v1/sources", http.StatusCreated},
	}
	for _, tc := range cases {
		var rbody any = api.Source{}
		if strings.Contains(tc.path, "branches") {
			rbody = api.Branch{}
		}
		if tc.method == "GET" && !strings.Contains(tc.path, "/v1/branches/") {
			rbody = []api.Source{}
		}
		ts, req, _ := newStub(t, tc.status, rbody)
		if err := tc.call(New(ts.URL, "tok")); err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		if req.Method != tc.method || req.URL.EscapedPath() != tc.path {
			t.Fatalf("got %s %s want %s %s", req.Method, req.URL.EscapedPath(), tc.method, tc.path)
		}
	}
}

func TestMaskScriptsClient(t *testing.T) {
	scripts := []api.MaskScript{
		{Name: "emails.sql", SQL: "UPDATE users SET email = 'x@invalid'"},
		{Name: "names.sql", SQL: "UPDATE users SET name = 'redacted'"},
	}
	ts, req, body := newStub(t, http.StatusOK, scripts)
	c := New(ts.URL, "tok")

	got, err := c.SetMaskScripts(context.Background(), "main", scripts)
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != "PUT" || req.URL.Path != "/v1/sources/main/mask" {
		t.Fatalf("%s %s", req.Method, req.URL.Path)
	}
	var sent []api.MaskScript
	if err := json.Unmarshal(*body, &sent); err != nil {
		t.Fatalf("body %q: %v", *body, err)
	}
	if len(sent) != 2 || sent[0] != scripts[0] || sent[1] != scripts[1] {
		t.Fatalf("sent %v", sent)
	}
	if len(got) != 2 || got[0] != scripts[0] {
		t.Fatalf("got %v", got)
	}

	ts2, req2, _ := newStub(t, http.StatusOK, scripts)
	got, err = New(ts2.URL, "tok").GetMaskScripts(context.Background(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if req2.Method != "GET" || req2.URL.Path != "/v1/sources/main/mask" {
		t.Fatalf("%s %s", req2.Method, req2.URL.Path)
	}
	if len(got) != 2 || got[1] != scripts[1] {
		t.Fatalf("got %v", got)
	}
}

func TestBranchUsage(t *testing.T) {
	ts, req, _ := newStub(t, http.StatusOK, map[string]int64{"bytes": 5242880})
	c := New(ts.URL, "tok")

	n, err := c.BranchUsage(context.Background(), "pr-1")
	if err != nil {
		t.Fatal(err)
	}
	if n != 5242880 {
		t.Fatalf("usage = %d want 5242880", n)
	}
	if req.Method != "GET" || req.URL.Path != "/v1/branches/pr-1/usage" {
		t.Fatalf("%s %s", req.Method, req.URL.Path)
	}
}

func TestErrorResponsesSurfaceMessage(t *testing.T) {
	ts, _, _ := newStub(t, http.StatusConflict, map[string]string{"error": "branch exists already"})
	c := New(ts.URL, "tok")
	_, err := c.CreateBranch(context.Background(), api.CreateBranchRequest{Name: "pr-1", Source: "main"})
	if err == nil || !strings.Contains(err.Error(), "branch exists already") {
		t.Fatalf("err=%v", err)
	}
}

func TestNotFoundErrorsAreDetectable(t *testing.T) {
	ts, _, _ := newStub(t, http.StatusNotFound, map[string]string{"error": "not found"})
	c := New(ts.URL, "tok")
	_, err := c.GetBranch(context.Background(), "pr-404")
	if err == nil || !IsNotFound(err) {
		t.Fatalf("want IsNotFound, got %v", err)
	}

	ts2, _, _ := newStub(t, http.StatusConflict, map[string]string{"error": "boom"})
	_, err = New(ts2.URL, "tok").CreateBranch(context.Background(), api.CreateBranchRequest{Name: "x"})
	if err == nil || IsNotFound(err) {
		t.Fatalf("409 must not be IsNotFound: %v", err)
	}
}

// TestHTTPSBaseURL: the client works against https servers; with a
// self-signed cert it fails verification by default and succeeds when
// PGOVERLAY_TLS_SKIP_VERIFY=1 is set (escape hatch for self-signed branchd).
func TestHTTPSBaseURL(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]api.Branch{{Name: "pr-1"}})
	}))
	t.Cleanup(ts.Close)
	if !strings.HasPrefix(ts.URL, "https://") {
		t.Fatalf("test server URL %q is not https", ts.URL)
	}

	// default client: self-signed cert must be rejected
	if _, err := New(ts.URL, "tok").ListBranches(context.Background()); err == nil {
		t.Fatal("expected certificate verification error against self-signed server")
	}

	// escape hatch: PGOVERLAY_TLS_SKIP_VERIFY=1
	t.Setenv("PGOVERLAY_TLS_SKIP_VERIFY", "1")
	got, err := New(ts.URL, "tok").ListBranches(context.Background())
	if err != nil {
		t.Fatalf("with PGOVERLAY_TLS_SKIP_VERIFY=1: %v", err)
	}
	if len(got) != 1 || got[0].Name != "pr-1" {
		t.Fatalf("branches = %+v", got)
	}
}

// TestPlaintextTokenLeakDetection: the warn-decision helper warns only for
// plaintext http to a non-loopback host. https, loopback http (by name or IP),
// and non-http schemes never warn.
func TestPlaintextTokenLeakDetection(t *testing.T) {
	cases := []struct {
		url  string
		warn bool
	}{
		{"http://branchd.example:7070", true},
		{"http://10.0.0.5:7070", true},
		{"http://[2001:db8::1]:7070", true},
		{"https://branchd.example:7070", false}, // TLS: not cleartext
		{"http://localhost:7070", false},        // loopback by name
		{"http://127.0.0.1:7070", false},        // loopback IPv4
		{"http://127.0.0.5:7070", false},        // 127.0.0.0/8 is all loopback
		{"http://[::1]:7070", false},            // loopback IPv6
		{"https://localhost:7070", false},
		{"not a url", false},
	}
	for _, tc := range cases {
		if got := plaintextTokenLeak(tc.url); got != tc.warn {
			t.Errorf("plaintextTokenLeak(%q) = %v, want %v", tc.url, got, tc.warn)
		}
	}
}

// TestCACertBuildsRootPool: PGOVERLAY_CA_CERT loaded via tlsConfigWithCA yields
// a tls.Config whose RootCAs is non-nil (the self-signed cert is trusted via
// the pool, not via skip-verify). A bad path / non-PEM file errors instead.
func TestCACertBuildsRootPool(t *testing.T) {
	pemPath := writeTestCACert(t)

	cfg, err := tlsConfigWithCA(pemPath)
	if err != nil {
		t.Fatalf("tlsConfigWithCA: %v", err)
	}
	if cfg.RootCAs == nil {
		t.Fatal("RootCAs is nil; CA cert was not loaded into the pool")
	}
	if cfg.InsecureSkipVerify {
		t.Fatal("InsecureSkipVerify must stay false when a CA is provided")
	}

	if _, err := tlsConfigWithCA(filepath.Join(t.TempDir(), "nope.pem")); err == nil {
		t.Error("expected an error for a missing CA file")
	}
	notPEM := filepath.Join(t.TempDir(), "garbage.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tlsConfigWithCA(notPEM); err == nil {
		t.Error("expected an error for a non-PEM file")
	}
}

// TestNewWithCACertUsesPool: New() wired with PGOVERLAY_CA_CERT installs an
// http transport whose TLS config carries the loaded root pool (no network).
func TestNewWithCACertUsesPool(t *testing.T) {
	t.Setenv("PGOVERLAY_CA_CERT", writeTestCACert(t))
	c := New("https://branchd.example:7070", "tok")
	tr, ok := c.HTTP.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T, want *http.Transport", c.HTTP.Transport)
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.RootCAs == nil {
		t.Fatal("CA cert env did not install a root pool on the client transport")
	}
}

// The custom-TLS transports keep http.DefaultTransport's behaviour (proxy
// from the environment, handshake timeout), and a loaded CA wins over
// PGOVERLAY_TLS_SKIP_VERIFY instead of being silently replaced by it.
func TestCustomTLSTransportKeepsDefaults(t *testing.T) {
	check := func(label string, c *Client) *http.Transport {
		t.Helper()
		tr, ok := c.HTTP.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("%s: transport = %T, want *http.Transport", label, c.HTTP.Transport)
		}
		if tr.Proxy == nil {
			t.Errorf("%s: transport ignores HTTPS_PROXY (no Proxy func)", label)
		}
		if tr.TLSHandshakeTimeout <= 0 {
			t.Errorf("%s: transport has no TLS handshake timeout", label)
		}
		return tr
	}

	t.Setenv("PGOVERLAY_TLS_SKIP_VERIFY", "1")
	tr := check("skip-verify", New("https://branchd.example:7070", "tok"))
	if !tr.TLSClientConfig.InsecureSkipVerify {
		t.Error("skip-verify alone did not disable verification")
	}

	t.Setenv("PGOVERLAY_CA_CERT", writeTestCACert(t))
	tr = check("ca+skip-verify", New("https://branchd.example:7070", "tok"))
	if tr.TLSClientConfig.InsecureSkipVerify || tr.TLSClientConfig.RootCAs == nil {
		t.Errorf("with a loaded CA, verification must stay on against it: skip=%v roots=%v",
			tr.TLSClientConfig.InsecureSkipVerify, tr.TLSClientConfig.RootCAs != nil)
	}
	if tr == http.DefaultTransport.(*http.Transport) {
		t.Error("New modified http.DefaultTransport instead of a clone")
	}
}

// writeTestCACert writes a fresh self-signed CA PEM to a temp file and returns
// its path.
func writeTestCACert(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "pgoverlay-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := pem.Encode(f, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDiffBranch(t *testing.T) {
	ts, req, _ := newStub(t, http.StatusOK, engine.DiffResult{
		SchemaDiff: "@@ -1 +1,2 @@\n stay\n+added\n",
		Tables:     []engine.TableDelta{{Table: "added", BranchRows: 7, Delta: 7}},
	})
	c := New(ts.URL, "tok")

	res, err := c.DiffBranch(context.Background(), "pr-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != "GET" || req.URL.Path != "/v1/branches/pr-1/diff" {
		t.Fatalf("%s %s", req.Method, req.URL.Path)
	}
	if req.URL.RawQuery != "" {
		t.Fatalf("dataSample 0 sent a query: %q", req.URL.RawQuery)
	}
	if !strings.Contains(res.SchemaDiff, "+added") {
		t.Fatalf("schema diff = %q", res.SchemaDiff)
	}
	want := engine.TableDelta{Table: "added", BranchRows: 7, Delta: 7}
	if len(res.Tables) != 1 || res.Tables[0].Table != want.Table ||
		res.Tables[0].BranchRows != want.BranchRows || res.Tables[0].Delta != want.Delta {
		t.Fatalf("tables = %+v", res.Tables)
	}

	// dataSample > 0 appends ?data=N
	if _, err := c.DiffBranch(context.Background(), "pr-1", 5); err != nil {
		t.Fatal(err)
	}
	if req.URL.RawQuery != "data=5" {
		t.Fatalf("query = %q, want data=5", req.URL.RawQuery)
	}
}
