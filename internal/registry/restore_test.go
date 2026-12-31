package registry

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func restoreSource(t *testing.T, r *Registry) *Source {
	t.Helper()
	s := &Source{Name: "prod", PGVersion: "17", Volume: "v", SeedVia: SeedViaRestore,
		Image: "pg17-pgbackrest", RestoreCommand: "pgbackrest restore"}
	if err := r.CreateSource(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRestoreColumnsRoundTrip(t *testing.T) {
	r := openTest(t)
	restoreSource(t, r)
	byName, err := r.GetSourceByName("prod")
	if err != nil {
		t.Fatal(err)
	}
	list, err := r.ListSources()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Source{byName, list[0]} {
		if s.SeedVia != SeedViaRestore || s.RestoreCommand != "pgbackrest restore" || s.RestoredTo != "" {
			t.Fatalf("source = %+v", s)
		}
	}
}

// restored_to belongs to the generation being served: it arrives with the
// state change that publishes the seed, and a refresh that replayed nothing
// must clear the previous generation's time.
func TestRestoredToFollowsTheSeed(t *testing.T) {
	r := openTest(t)
	s := restoreSource(t, r)
	ctx := context.Background()
	check := func(want string) {
		t.Helper()
		got, err := r.GetSourceByName("prod")
		if err != nil {
			t.Fatal(err)
		}
		if got.RestoredTo != want {
			t.Fatalf("restored_to = %q, want %q", got.RestoredTo, want)
		}
	}
	if err := r.SetSourceStateCtx(ctx, s.ID, SourceReady, "seed complete", WithRestoredTo("2026-12-31T12:00:00Z")); err != nil {
		t.Fatal(err)
	}
	check("2026-12-31T12:00:00Z")
	// a refused transition records nothing
	if err := r.SetSourceStateCtx(ctx, s.ID, SourceReady, "again", WithRestoredTo("2030-01-01T00:00:00Z")); err == nil {
		t.Fatal("ready -> ready was allowed")
	}
	check("2026-12-31T12:00:00Z")
	if err := r.BumpSourceGenerationCtx(ctx, s.ID, "v2", WithRestoredTo("2026-12-31T13:00:00Z")); err != nil {
		t.Fatal(err)
	}
	check("2026-12-31T13:00:00Z")
	if err := r.BumpSourceGenerationCtx(ctx, s.ID, "v3", WithRestoredTo("")); err != nil {
		t.Fatal(err)
	}
	check("")
}

// TestMigrateV16AddsRestoreColumns: existing sources get empty restore
// columns and stay readable.
func TestMigrateV16AddsRestoreColumns(t *testing.T) {
	const v15 = 15
	path := filepath.Join(t.TempDir(), "pre-v16.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:v15] {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version=%d`, v15)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sources (id,name,pg_version,volume,state) VALUES ('s1','main','17','v','ready')`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var cmd, to string
	if err := r.db.QueryRow(`SELECT restore_command, restored_to FROM sources WHERE id='s1'`).Scan(&cmd, &to); err != nil {
		t.Fatalf("restore columns missing after v16: %v", err)
	}
	if cmd != "" || to != "" {
		t.Fatalf("restore columns = %q, %q, want empty", cmd, to)
	}
	if _, err := r.GetSourceByName("main"); err != nil {
		t.Fatal(err)
	}
}
