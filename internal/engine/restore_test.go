package engine

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abd-ulbasit/pgoverlay/internal/pgctl"
	"github.com/abd-ulbasit/pgoverlay/internal/registry"
	"github.com/abd-ulbasit/pgoverlay/internal/runtime"
)

func newRestoreSource() *registry.Source {
	return &registry.Source{Name: "prod", PGVersion: "17", ConnUser: "postgres", ConnDB: "appdb",
		Network: "repo-net", SeedVia: registry.SeedViaRestore, Image: "pg17-pgbackrest",
		RestoreCommand: "pgbackrest restore"}
}

// storedRestoreSource puts a ready restore source in the registry without
// seeding it, for tests of what comes after.
func storedRestoreSource(t *testing.T, r *registry.Registry, command string) *registry.Source {
	t.Helper()
	s := newRestoreSource()
	s.Volume, s.RestoreCommand = "pgoverlay-src-prod", command
	if err := r.CreateSource(s); err != nil {
		t.Fatal(err)
	}
	if err := r.SetSourceState(s.ID, registry.SourceReady, "seeded"); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAddSourceRefusesBadRestoreSettings(t *testing.T) {
	env := WithRestoreEnv(map[string]string{"REPO_KEY": "k"})
	cases := map[string]struct {
		change   func(*registry.Source)
		password string
		opts     []SeedOption
		engine   []Option
		want     string
	}{
		"host":         {change: func(s *registry.Source) { s.ConnHost = "db" }, want: "takes no host"},
		"port":         {change: func(s *registry.Source) { s.ConnPort = 5432 }, want: "takes no port"},
		"password":     {password: "pw", want: "takes no password"},
		"dump schemas": {change: func(s *registry.Source) { s.DumpSchemas = []string{"public"} }, want: "schemas"},
		"no image":     {change: func(s *registry.Source) { s.Image = "" }, want: "--via restore needs an image"},
		"no command":   {change: func(s *registry.Source) { s.RestoreCommand = "" }, want: "restore command"},
		"bad env name": {opts: []SeedOption{WithRestoreEnv(map[string]string{"PGDATA": "/x"})}, want: "PGDATA"},
		"settle off":   {engine: []Option{WithSeedSettle(pgctl.SettleOff)}, want: "settle"},
		"command with basebackup": {change: func(s *registry.Source) {
			s.SeedVia, s.ConnHost, s.ConnPort = registry.SeedViaBasebackup, "db", 5432
		}, want: "restore command"},
		"env with dump": {change: func(s *registry.Source) {
			s.SeedVia, s.ConnHost, s.ConnPort, s.RestoreCommand = registry.SeedViaDump, "db", 5432, ""
		}, opts: []SeedOption{env}, want: "environment"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := newFake()
			e, r := testEngine(t, d, tc.engine...)
			s := newRestoreSource()
			if tc.change != nil {
				tc.change(s)
			}
			err := e.AddSource(context.Background(), s, tc.password, tc.opts...)
			if !errors.Is(err, pgctl.ErrInvalidSpec) {
				t.Fatalf("AddSource err = %v, want pgctl.ErrInvalidSpec", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("AddSource err = %q, want it to mention %q", err, tc.want)
			}
			// a restore must be judged as a restore: the live-server checks
			// reject its empty host with the same sentinel
			if strings.Contains(err.Error(), "source host") {
				t.Fatalf("AddSource applied the live-server checks: %v", err)
			}
			if list, _ := r.ListSources(); len(list) != 0 {
				t.Fatalf("source row created: %+v", list)
			}
			if len(d.helpers) != 0 || len(d.volumes) != 0 {
				t.Fatalf("touched the runtime: helpers=%d volumes=%v", len(d.helpers), d.volumes)
			}
		})
	}
}

func TestRefreshSourceRefusesRestoreMisuse(t *testing.T) {
	cases := map[string]struct {
		source   func(*testing.T, *registry.Registry)
		name     string
		password string
		opts     []SeedOption
		want     string
	}{
		"env for a basebackup source": {
			source: func(t *testing.T, r *registry.Registry) { readySource(t, r) }, name: "main", password: "pw",
			opts: []SeedOption{WithRestoreEnv(map[string]string{"REPO_KEY": "k"})}, want: "not restored from a backup",
		},
		"password for a restore source": {
			source: func(t *testing.T, r *registry.Registry) { storedRestoreSource(t, r, "restore.sh") },
			name:   "prod", password: "pw", want: "no source server",
		},
		"invalid spec": {
			source: func(t *testing.T, r *registry.Registry) { storedRestoreSource(t, r, "") },
			name:   "prod",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := newFake()
			e, r := testEngine(t, d)
			tc.source(t, r)
			err := e.RefreshSource(context.Background(), tc.name, tc.password, tc.opts...)
			if !errors.Is(err, pgctl.ErrInvalidSpec) {
				t.Fatalf("RefreshSource err = %v, want pgctl.ErrInvalidSpec", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RefreshSource err = %q, want it to mention %q", err, tc.want)
			}
			if len(d.helpers) != 0 || len(d.volumes) != 0 {
				t.Fatalf("touched the runtime: helpers=%d volumes=%v", len(d.helpers), d.volumes)
			}
		})
	}
}

func TestRestoreSeedSpecAndRestoredTo(t *testing.T) {
	d := &ownerDriver{fakeDriver: newFake(), owner: "70:70"}
	e, r := testEngine(t, d)
	var specs []pgctl.SeedRestoreSpec
	results := []string{"2026-12-31T12:00:00Z", "2026-12-31T13:00:00Z", ""}
	e.seedRestore = func(_ context.Context, _ runtime.Driver, s pgctl.SeedRestoreSpec) (string, error) {
		specs = append(specs, s)
		return results[len(specs)-1], nil
	}
	env := map[string]string{"REPO_KEY": "hunter2"}
	s := newRestoreSource()
	if err := e.AddSource(context.Background(), s, "", WithRestoreEnv(env)); err != nil {
		t.Fatal(err)
	}
	if s.RestoredTo != results[0] {
		t.Fatalf("caller's source restored_to = %q, want %q", s.RestoredTo, results[0])
	}
	for i := 1; i < 3; i++ {
		if err := e.RefreshSource(context.Background(), "prod", "", WithRestoreEnv(env)); err != nil {
			t.Fatal(err)
		}
		got, err := r.GetSourceByName("prod")
		if err != nil {
			t.Fatal(err)
		}
		if got.RestoredTo != results[i] || got.Generation != i+1 {
			t.Fatalf("after refresh %d: restored_to=%q generation=%d", i, got.RestoredTo, got.Generation)
		}
	}
	for i, spec := range specs {
		if spec.Image != "pg17-pgbackrest" || spec.Network != "repo-net" || spec.User != "postgres" ||
			spec.Database != "appdb" || spec.Command != "pgbackrest restore" || spec.MountKind != runtime.MountVolume ||
			spec.Owner != "70:70" || spec.Host != "" || spec.Port != 0 || spec.Password != "" || !maps.Equal(spec.Env, env) {
			t.Errorf("seed %d: spec = %+v", i, spec)
		}
		if want := e.planner.SourceLayerName("prod", i+1); spec.Volume != want {
			t.Errorf("seed %d: volume = %q, want %q", i, spec.Volume, want)
		}
	}
}

// A restore can take hours, and cron does not wait for the last one. A second
// refresh would build the same generation in the same place.
func TestOverlappingRefreshIsRefused(t *testing.T) {
	d := newFake()
	e, r := testEngine(t, d)
	storedRestoreSource(t, r, "restore.sh")
	seeds := 0
	e.seedRestore = func(ctx context.Context, _ runtime.Driver, s pgctl.SeedRestoreSpec) (string, error) {
		if seeds++; seeds > 1 {
			return "", nil
		}
		if err := e.RefreshSource(ctx, "prod", ""); err == nil || !strings.Contains(err.Error(), "being refreshed already") {
			t.Errorf("second refresh: %v, want a refusal", err)
		}
		live, err := r.LiveVolumeSet()
		if err != nil {
			t.Fatal(err)
		}
		if !live[s.Volume] {
			t.Errorf("volume %s is no longer claimed while it is being restored", s.Volume)
		}
		return "", nil
	}
	for i := 1; i <= 2; i++ { // the second time: the claim is gone afterwards
		if err := e.RefreshSource(context.Background(), "prod", ""); err != nil {
			t.Fatal(err)
		}
		if seeds != i {
			t.Fatalf("%d restores after %d refreshes", seeds, i)
		}
	}
}

// A restore tool can print its own configuration when it fails. The
// repository's credentials must not reach the caller, the registry or the log.
func TestRestoreEnvNeverLeaks(t *testing.T) {
	const secret = "s3cr3t-repo-key-9f2c"
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	path := filepath.Join(t.TempDir(), "t.db")
	r, err := registry.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	d := newFake()
	failed := false
	d.onRunHelper = func(h runtime.HelperSpec) {
		if strings.Contains(strings.Join(h.Env, "\n"), secret) {
			failed = true
			d.helperOut = "repo1-s3-key-secret=" + secret
			d.helperErr = errors.New("helper exited 1: repo1-s3-key-secret=" + secret)
		}
	}
	e := New(r, d, "postgres:17")

	err = e.AddSource(context.Background(), newRestoreSource(), "", WithRestoreEnv(map[string]string{"REPO_KEY": secret}))
	if !failed {
		t.Fatalf("no helper got the environment, so nothing was tested; err = %v", err)
	}
	if err == nil {
		t.Fatal("want the seed to fail")
	}

	db, err2 := sql.Open("sqlite", path)
	if err2 != nil {
		t.Fatal(err2)
	}
	defer db.Close()
	stored := ""
	for _, table := range []string{"sources", "transitions"} {
		rows, err := db.Query(`SELECT * FROM ` + table)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		n := 0
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			stored += fmt.Sprintln(vals...)
			n++
		}
		rows.Close()
		if n == 0 {
			t.Fatalf("no rows in %s", table)
		}
	}
	for where, text := range map[string]string{"error": err.Error(), "registry": stored, "log": logs.String()} {
		if strings.Contains(text, secret) {
			t.Errorf("the %s holds the secret: %s", where, text)
		}
	}
}
