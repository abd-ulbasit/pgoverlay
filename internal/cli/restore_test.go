package cli

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abd-ulbasit/pgoverlay/internal/api"
	"github.com/abd-ulbasit/pgoverlay/internal/registry"
)

func envFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "repo.env")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

var restoreAdd = []string{"source", "add", "prod", "--via", "restore", "--image", "img", "--restore-command", "restore.sh"}

func TestSourceAddRestoreFlagErrors(t *testing.T) {
	t.Setenv("PGOVERLAY_TOKEN", "tok")
	srv := unreachable(t)
	with := func(extra ...string) []string { return append(append([]string{}, restoreAdd...), extra...) }
	noServer := "there is no source server to connect to"
	for name, tc := range map[string]struct {
		args []string
		want []string
	}{
		"host":             {with("--host", "db"), []string{"--host", noServer}},
		"port":             {with("--port", "5432"), []string{"--port", noServer}},
		"password env":     {with("--password-env", "X"), []string{"--password-env", noServer}},
		"no password":      {with("--no-password"), []string{"--no-password", noServer}},
		"dump schema":      {with("--dump-schema", "public"), []string{"--dump-schema", noServer}},
		"no command":       {[]string{"source", "add", "prod", "--via", "restore", "--image", "img"}, []string{"--restore-command"}},
		"blank command":    {with("--restore-command", " "), []string{"--restore-command"}},
		"no image":         {[]string{"source", "add", "prod", "--via", "restore", "--restore-command", "c"}, []string{"--image"}},
		"empty env path":   {with("--restore-env-file", ""), []string{"--restore-env-file must not be empty"}},
		"missing env file": {with("--restore-env-file", "/no/such/file"), []string{"restore env file", "/no/such/file"}},
		"command without restore": {[]string{"source", "add", "prod", "--host", "db", "--restore-command", "c"},
			[]string{"--restore-command", "--via restore"}},
		"env file without restore": {[]string{"source", "add", "prod", "--host", "db", "--via", "dump", "--restore-env-file", "f"},
			[]string{"--restore-env-file", "--via restore"}},
		"host still required": {[]string{"source", "add", "prod"}, []string{`required flag(s) "host" not set`}},
		"refresh env and password env": {[]string{"source", "refresh", "prod", "--restore-env-file", "f", "--password-env", "X"},
			[]string{"restore-env-file", "password-env"}},
		"refresh env and no password": {[]string{"source", "refresh", "prod", "--restore-env-file", "f", "--no-password"},
			[]string{"restore-env-file", "no-password"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runErr(t, append(tc.args, "--server", srv)...)
			wantErr(t, err, tc.want...)
		})
	}
}

func TestServerModeRestoreSource(t *testing.T) {
	var created api.CreateSourceRequest
	var refreshed api.RefreshSourceRequest
	restoredTo := ""
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/refresh") {
			refreshed = api.RefreshSourceRequest{}
			json.NewDecoder(r.Body).Decode(&refreshed)
		} else {
			json.NewDecoder(r.Body).Decode(&created)
			w.WriteHeader(http.StatusCreated)
		}
		json.NewEncoder(w).Encode(api.Source{Name: "prod", Via: "restore", State: "ready", Generation: 2, RestoredTo: restoredTo})
	}))
	defer ts.Close()
	t.Setenv("PGOVERLAY_TOKEN", "tok")
	// a set PGPASSWORD must not travel with a restore
	t.Setenv("PGPASSWORD", "not-for-this")
	file := envFile(t, "REPO_KEY=k\n", 0o600)
	env := map[string]string{"REPO_KEY": "k"}
	server := []string{"--server", ts.URL}

	for _, tc := range []struct{ to, ending string }{
		{"2026-12-31T12:41:59Z", " (recovered up to 2026-12-31T12:41:59Z)\n"},
		{"", " (no transaction replayed after the backup)\n"},
	} {
		restoredTo = tc.to
		out := run(t, append(append(append([]string{}, restoreAdd...), "--restore-env-file", file), server...)...)
		if want := `source "prod" seeded and ready` + tc.ending; out != want {
			t.Fatalf("add printed %q, want %q", out, want)
		}
		if created.Via != "restore" || created.Host != "" || created.Port != 0 || created.Password != "" ||
			created.RestoreCommand != "restore.sh" || created.Image != "img" || !maps.Equal(created.RestoreEnv, env) {
			t.Fatalf("add sent %+v", created)
		}
		out = run(t, append([]string{"source", "refresh", "prod", "--restore-env-file", file}, server...)...)
		if want := `source "prod" refreshed (generation 2)` + tc.ending; out != want {
			t.Fatalf("refresh printed %q, want %q", out, want)
		}
		if refreshed.Password != "" || !maps.Equal(refreshed.RestoreEnv, env) {
			t.Fatalf("refresh sent %+v", refreshed)
		}
	}
}

func TestRestoreEnvFilePermissionWarning(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(api.Source{Name: "prod", Via: "restore"})
	}))
	defer ts.Close()
	t.Setenv("PGOVERLAY_TOKEN", "tok")
	for mode, warns := range map[os.FileMode]bool{0o600: false, 0o640: true, 0o604: true} {
		root := NewRootCmd()
		var out, errOut bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&errOut)
		root.SetArgs([]string{"source", "refresh", "prod", "--restore-env-file", envFile(t, "A=hunter2", mode), "--server", ts.URL})
		if err := root.Execute(); err != nil {
			t.Fatalf("%o: %v", mode, err)
		}
		if got := strings.Contains(errOut.String(), "readable by group or others"); got != warns {
			t.Errorf("%o: stderr %q, want warning=%v", mode, errOut.String(), warns)
		}
		if strings.Contains(errOut.String()+out.String(), "hunter2") {
			t.Errorf("%o: output quotes a value", mode)
		}
	}
}

// Local mode hands the environment to the engine, which refuses it for a
// source that is not restored from a backup, before touching Docker.
func TestLocalModeRefreshPassesRestoreEnv(t *testing.T) {
	home := t.TempDir()
	localMode(t)
	t.Setenv("PGOVERLAY_HOME", home)
	reg, err := registry.Open(filepath.Join(home, "pgoverlay.db"))
	if err != nil {
		t.Fatal(err)
	}
	src := &registry.Source{Name: "main", PGVersion: "17", Volume: "v"}
	if err := reg.CreateSource(src); err != nil {
		t.Fatal(err)
	}
	if err := reg.SetSourceState(src.ID, registry.SourceReady, "seeded"); err != nil {
		t.Fatal(err)
	}
	reg.Close()
	_, err = runErr(t, "source", "refresh", "main", "--restore-env-file", envFile(t, "A=b", 0o600))
	wantErr(t, err, "not restored from a backup")
}

// Without a server pgb runs the engine itself, and the file must reach it. A
// variable the engine refuses shows that it did, before anything starts.
func TestSourceAddRestoreLocalPassesTheEnvironment(t *testing.T) {
	localMode(t)
	t.Setenv("PGOVERLAY_HOME", t.TempDir())
	_, err := runErr(t, append(append([]string{}, restoreAdd...), "--restore-env-file", envFile(t, "PGB_USER=x\n", 0o600))...)
	if err == nil || !strings.Contains(err.Error(), "the restore environment sets PGB_USER") {
		t.Errorf("err = %v, want the engine's refusal", err)
	}
}
