package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/abd-ulbasit/pgoverlay/internal/pgctl"
	"github.com/abd-ulbasit/pgoverlay/internal/pgctl/pgctltest"
	"github.com/abd-ulbasit/pgoverlay/internal/registry"
	"github.com/abd-ulbasit/pgoverlay/internal/runtime"
)

// restoreIT is an engine next to a source whose backups it restores. The
// source is quiet unless a test makes it do something, so every object that
// appears in or disappears from the repository is somebody else's doing.
type restoreIT struct {
	*pgctltest.BackupRig
	e      *Engine
	r      *registry.Registry
	d      *runtime.DockerDriver
	dbPath string
	log    *bytes.Buffer
}

func newRestoreIT(t *testing.T, ctx context.Context, tool pgctltest.BackupTool) *restoreIT {
	t.Helper()
	it := &restoreIT{log: &bytes.Buffer{}, dbPath: filepath.Join(t.TempDir(), "it.db")}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(it.log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	it.BackupRig = pgctltest.StartBackupRig(t, ctx, tool, "../..")
	var err error
	if it.d, err = runtime.NewDockerDriver(); err != nil {
		t.Fatal(err)
	}
	if it.r, err = registry.Open(it.dbPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { it.r.Close() })
	it.e = New(it.r, it.d, "postgres:17")
	return it
}

// add restores a backup as source name and removes the source when the test
// ends. It returns the source as registered.
func (it *restoreIT) add(t *testing.T, ctx context.Context, name, command string) *registry.Source {
	t.Helper()
	if err := it.tryAdd(t, ctx, name, command, it.Env); err != nil {
		t.Fatalf("%v\nlog:\n%s", err, it.log)
	}
	s, err := it.r.GetSourceByName(name)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (it *restoreIT) tryAdd(t *testing.T, ctx context.Context, name, command string, env map[string]string) error {
	t.Helper()
	t.Cleanup(func() {
		if err := it.e.RemoveSource(context.Background(), name); err != nil && !errors.Is(err, registry.ErrNotFound) {
			t.Errorf("remove source %s: %v", name, err)
		}
	})
	return it.e.AddSource(ctx, &registry.Source{
		Name: name, PGVersion: "17", Image: it.Image, ConnUser: "postgres", ConnDB: "postgres",
		Network: it.Network, SeedVia: registry.SeedViaRestore, RestoreCommand: command,
	}, "", WithRestoreEnv(env))
}

func (it *restoreIT) branch(t *testing.T, ctx context.Context, name, source string) *registry.Branch {
	t.Helper()
	b, err := it.e.CreateBranch(ctx, name, source, 0)
	if err != nil {
		t.Fatalf("%v\nlog:\n%s", err, it.log)
	}
	t.Cleanup(func() {
		if err := it.e.DestroyBranch(context.Background(), name); err != nil {
			t.Errorf("destroy %s: %v", name, err)
		}
	})
	return b
}

// rows counts events and checks that they are the first n: a hole in the
// middle, or anything after the point asked for, is not a restore to it.
func rows(t *testing.T, ctx context.Context, b *registry.Branch, want int) {
	t.Helper()
	if n := mustQueryInt(t, ctx, branchConn(b), `SELECT count(*) FROM events`); n != want {
		t.Errorf("branch %s has %d events, want %d", b.Name, n, want)
	}
	if n := mustQueryInt(t, ctx, branchConn(b), `SELECT coalesce(max(id), 0) FROM events`); n != want {
		t.Errorf("branch %s: last event is %d, want %d", b.Name, n, want)
	}
}

// event batches of 100 on the source, each in a WAL segment of its own.
func (it *restoreIT) events(t *testing.T, ctx context.Context, upTo int) (segment string) {
	t.Helper()
	mustExec(t, ctx, it.HostConn, fmt.Sprintf(`INSERT INTO events SELECT i, repeat('x', 100)
		FROM generate_series((SELECT coalesce(max(id), 0) + 1 FROM events), %d) i`, upTo))
	return it.Archive(t, ctx)
}

// sameObjects fails when the repository is not exactly as it was.
func (it *restoreIT) sameObjects(t *testing.T, ctx context.Context, before []string, after string) {
	t.Helper()
	now := it.Objects(t, ctx)
	for _, o := range now {
		if !slices.Contains(before, o) {
			t.Errorf("after %s the repository has a new or changed object: %s", after, o)
		}
	}
	for _, o := range before {
		if !slices.Contains(now, o) {
			t.Errorf("after %s the repository lost %s", after, o)
		}
	}
}

func (it *restoreIT) noVolume(t *testing.T, name string) {
	t.Helper()
	if exec.Command("docker", "volume", "inspect", name).Run() == nil {
		t.Errorf("volume %s was left behind", name)
	}
}

// filesWith lists the files on a volume that contain text.
func (it *restoreIT) filesWith(t *testing.T, ctx context.Context, volume, text string) string {
	t.Helper()
	out, err := it.d.RunHelper(ctx, runtime.HelperSpec{
		Image: "postgres:17", Cmd: []string{"sh", "-c", `grep -rlF -e "$TEXT" /v || true`},
		Env: []string{"TEXT=" + text}, Mounts: []runtime.Mount{{Volume: volume, Target: "/v", ReadOnly: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

func skipUnlessIT(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	if os.Getenv("PGOVERLAY_IT") != "1" {
		t.Skip("set PGOVERLAY_IT=1")
	}
	return context.WithTimeout(context.Background(), 20*time.Minute)
}

const pgbackrestLatest = `pgbackrest restore --pg1-path="$PGDATA"`

// The whole life of a source restored with pgBackRest from an S3 server. The
// parts share one rig because starting it is most of the time; they run in
// order and each leaves the source as it says.
func TestRestorePgBackRestIT(t *testing.T) {
	ctx, cancel := skipUnlessIT(t)
	defer cancel()
	it := newRestoreIT(t, ctx, pgctltest.PgBackRest)
	mustExec(t, ctx, it.HostConn, `CREATE TABLE events(id int PRIMARY KEY, pad text)`)
	it.events(t, ctx, 100)
	it.Backup(t, ctx)
	mustExec(t, ctx, it.HostConn, `CHECKPOINT`) // a replay can have a restartpoint here
	it.events(t, ctx, 200)                      // only in the archive
	target := it.Now(t, ctx)
	gone := it.events(t, ctx, 300) // after the target
	it.events(t, ctx, 400)
	quiet := it.Objects(t, ctx)

	pitr := it.add(t, ctx, "pitr", pgbackrestLatest+` --type=time --target="`+target+`"`)
	latest := it.add(t, ctx, "latest", pgbackrestLatest)

	t.Run("point in time and latest", func(t *testing.T) {
		rows(t, ctx, it.branch(t, ctx, "pitr-1", "pitr"), 200)
		rows(t, ctx, it.branch(t, ctx, "latest-1", "latest"), 400)
		stop, err := time.Parse("2006-01-02 15:04:05.999999-07", target)
		if err != nil {
			t.Fatal(err)
		}
		if at, err := time.Parse(time.RFC3339, pitr.RestoredTo); err != nil || at.After(stop) || stop.Sub(at) > time.Minute {
			t.Errorf("restored_to = %q (%v), want just before the target %s", pitr.RestoredTo, err, target)
		}
		if latest.RestoredTo <= pitr.RestoredTo {
			t.Errorf("restored_to: latest %q is not after point in time %q", latest.RestoredTo, pitr.RestoredTo)
		}
		if state, _ := seedCheckpoint(t, ctx, it.d, latest.Volume); state != "shut down" {
			t.Errorf("the seed is %q, not settled", state)
		}
	})

	// The worst this feature could do is let a branch write into
	// production's backup archive.
	t.Run("the archive is never written", func(t *testing.T) {
		b := it.branch(t, ctx, "writer", "latest")
		churn := func() {
			t.Helper()
			mustExec(t, ctx, branchConn(b), `CREATE TABLE IF NOT EXISTS junk(x text)`)
			for range 3 {
				mustExec(t, ctx, branchConn(b), `INSERT INTO junk SELECT repeat('y', 1000) FROM generate_series(1, 2000)`)
				mustExec(t, ctx, branchConn(b), `SELECT pg_switch_wal()`)
			}
			mustExec(t, ctx, branchConn(b), `CHECKPOINT`)
			if n := mustQueryInt(t, ctx, branchConn(b), `SELECT count(*) FROM pg_settings WHERE name = 'archive_mode' AND setting = 'off'`); n != 1 {
				t.Error("archive_mode is not off in the branch")
			}
		}
		churn()
		// not even when its owner asks for it
		mustExec(t, ctx, branchConn(b), `ALTER SYSTEM SET archive_mode = on`)
		mustExec(t, ctx, branchConn(b), `ALTER SYSTEM SET archive_command = 'touch /tmp/archived-%f'`)
		if out, err := exec.Command("docker", "restart", b.ContainerID).CombinedOutput(); err != nil {
			t.Fatalf("restart the branch: %v: %s", err, out)
		}
		waitConn(t, ctx, b)
		churn()
		if out, _ := exec.Command("docker", "exec", b.ContainerID, "sh", "-c", "ls /tmp/archived-* 2>/dev/null").CombinedOutput(); len(out) > 0 {
			t.Errorf("the branch archived %s", out)
		}
		it.sameObjects(t, ctx, quiet, "two restores and a busy branch")

		// The listing above proves nothing unless this image, network and
		// credentials can write there. A copy of the seed as it is, with
		// credentials and an archive_command, still does not; the same copy
		// with archive_mode forced on does.
		serve := func(options string) {
			t.Helper()
			out, err := it.d.RunHelper(ctx, runtime.HelperSpec{
				Image: it.Image, User: "postgres", Network: it.Network, Env: it.EnvList(),
				Mounts: []runtime.Mount{{Volume: latest.Volume, Target: "/seed", ReadOnly: true}},
				Cmd: []string{"sh", "-c", `cp -a /seed/data /tmp/d
echo "archive_command = 'pgbackrest --pg1-path=/tmp/d archive-push %p'" >> /tmp/d/postgresql.auto.conf
pg_ctl -D /tmp/d -l /tmp/log -o "-c shared_buffers=32MB ` + options + `" -w start >/dev/null || { tail /tmp/log; exit 1; }
psql -qc 'CREATE TABLE junk(x int)' -c 'SELECT pg_switch_wal()' >/dev/null
sleep 5
pg_ctl -D /tmp/d -m fast -w stop >/dev/null`},
			})
			if err != nil {
				t.Fatalf("serve a copy of the seed: %v: %s", err, out)
			}
		}
		serve("")
		it.sameObjects(t, ctx, quiet, "serving the seed's files with the repository's credentials")
		serve("-c archive_mode=on")
		if now := it.Objects(t, ctx); len(now) <= len(quiet) {
			t.Fatal("control: a copy of the seed with archiving on wrote nothing to the repository, so the checks above prove nothing")
		} else {
			quiet = now
		}
	})

	// The other half: a standby's configuration deletes the WAL it no longer
	// needs from the archive, and Postgres runs these commands in a replay
	// whatever archive_mode says. Here they delete a marker each, and the
	// credentials allow it.
	t.Run("the archive is never cleaned up", func(t *testing.T) {
		const restore = pgbackrestLatest + `
cat >> "$PGDATA/postgresql.auto.conf" <<'EOF'
max_wal_size = '32MB'
min_wal_size = '32MB'
archive_cleanup_command = 'pgbackrest repo-rm marker-cleanup'
recovery_end_command = 'pgbackrest repo-rm marker-end'
EOF
`
		it.Put(t, ctx, "marker-cleanup")
		it.Put(t, ctx, "marker-end")
		marked := it.Objects(t, ctx)
		if len(marked) != len(quiet)+2 {
			t.Fatalf("%d objects with the two markers, %d without", len(marked), len(quiet))
		}
		it.add(t, ctx, "standby", restore)
		rows(t, ctx, it.branch(t, ctx, "standby-1", "standby"), 400)
		it.sameObjects(t, ctx, marked, "restoring a backup whose configuration deletes from the repository")

		// control: plain Postgres on the same files, with archive_mode off
		out, err := it.d.RunHelper(ctx, runtime.HelperSpec{
			Image: it.Image, User: "postgres", Network: it.Network, Env: it.EnvList(),
			Cmd: []string{"sh", "-ec", `export PGDATA=/tmp/d; mkdir -m 700 /tmp/d
` + restore + `
pg_ctl -l /tmp/log -o "-c shared_buffers=32MB -c archive_mode=off" -w start >/dev/null || { tail /tmp/log; exit 1; }
for i in $(seq 120); do [ "$(psql -Atc 'SELECT pg_is_in_recovery()')" = f ] && break; sleep 1; done
pg_ctl -m fast -w stop >/dev/null`},
		})
		if err != nil {
			t.Fatalf("control: %v: %s", err, out)
		}
		for _, o := range it.Objects(t, ctx) {
			if strings.Contains(o, "marker-") {
				t.Errorf("control: plain Postgres did not delete %s, so the check above proves nothing", o)
			}
		}
		it.sameObjects(t, ctx, quiet, "the control")
	})

	t.Run("refresh", func(t *testing.T) {
		old := it.branch(t, ctx, "before-refresh", "latest")
		it.events(t, ctx, 500)
		quiet = it.Objects(t, ctx)
		for _, name := range []string{"latest", "pitr"} {
			if err := it.e.RefreshSource(ctx, name, "", WithRestoreEnv(it.Env)); err != nil {
				t.Fatalf("refresh %s: %v", name, err)
			}
		}
		rows(t, ctx, it.branch(t, ctx, "latest-2", "latest"), 500) // the newest moved on
		rows(t, ctx, it.branch(t, ctx, "pitr-2", "pitr"), 200)     // a fixed time repeats
		rows(t, ctx, old, 400)
		after, err := it.r.GetSourceByName("latest")
		if err != nil || after.Generation != 2 || after.RestoredTo <= latest.RestoredTo {
			t.Errorf("after the refresh: %+v, %v; restored_to was %s", after, err, latest.RestoredTo)
		}
		latest = after
		it.sameObjects(t, ctx, quiet, "two refreshes")
	})

	t.Run("wrong credentials", func(t *testing.T) {
		env := maps.Clone(it.Env)
		const wrong = "not-the-secret-of-the-repository"
		env["PGBACKREST_REPO1_S3_KEY_SECRET"] = wrong
		err := it.e.RefreshSource(ctx, "latest", "", WithRestoreEnv(env))
		if !errors.Is(err, pgctl.ErrSeedFailed) || !strings.Contains(err.Error(), "the restore command failed (exit ") {
			t.Fatalf("refresh with wrong credentials: %v", err)
		}
		t.Logf("message: %v", err)
		if strings.Contains(err.Error(), wrong) {
			t.Error("the error shows the secret")
		}
		s, err := it.r.GetSourceByName("latest")
		if err != nil || s.Generation != latest.Generation || s.Volume != latest.Volume {
			t.Errorf("the failed refresh changed the source: %+v, %v", s, err)
		}
		it.noVolume(t, it.e.planner.SourceLayerName("latest", latest.Generation+1))
		rows(t, ctx, it.branch(t, ctx, "still-there", "latest"), 500)
	})

	// Postgres takes a segment that is missing for the end of the archive.
	t.Run("missing segment", func(t *testing.T) {
		defer it.Hide(t, ctx, gone)()
		err := it.tryAdd(t, ctx, "gap", pgbackrestLatest, it.Env)
		if !errors.Is(err, pgctl.ErrSeedFailed) || !strings.Contains(err.Error(), "the archive has a gap: "+gone+" is missing, but ") {
			t.Fatalf("restore over a gap: %v", err)
		}
		it.noVolume(t, it.e.planner.SourceLayerName("gap", 1))
	})

	// The repository answers, and then it does not: from the first segment
	// after the backup on, the archive's address is wrong.
	t.Run("outage", func(t *testing.T) {
		err := it.tryAdd(t, ctx, "outage", pgbackrestLatest+`
cat >> "$PGDATA/postgresql.auto.conf" <<'E'
restore_command = 'case %f in *`+gone+`) touch /tmp/down ;; esac; if [ -e /tmp/down ]; then exit 103; fi; pgbackrest --pg1-path=/seed/data archive-get %f "%p"'
E`, it.Env)
		if !errors.Is(err, pgctl.ErrSeedFailed) || !strings.Contains(err.Error(), "the archive stopped answering: restore_command failed for "+gone) {
			t.Fatalf("restore over an outage: %v", err)
		}
	})

	t.Run("secrets", func(t *testing.T) {
		b := it.branch(t, ctx, "looked-at", "latest")
		db := ""
		for _, suffix := range []string{"", "-wal"} {
			if raw, err := os.ReadFile(it.dbPath + suffix); err == nil {
				db += string(raw)
			}
		}
		inspect, err := exec.Command("docker", "inspect", b.ContainerID).Output()
		if err != nil {
			t.Fatal(err)
		}
		logs, err := exec.Command("docker", "logs", b.ContainerID).CombinedOutput()
		if err != nil {
			t.Fatal(err)
		}
		for where, text := range map[string]string{"registry": db, "log": it.log.String(), "branch container": string(inspect), "branch log": string(logs)} {
			if strings.Contains(text, pgctltest.S3Secret) {
				t.Errorf("the repository's secret is in the %s", where)
			}
			if where == "registry" && !strings.Contains(text, "pgbackrest restore") || text == "" {
				t.Errorf("control: the %s is not what this test thinks it is", where)
			}
		}
		if f := it.filesWith(t, ctx, latest.Volume, pgctltest.S3Secret); f != "" {
			t.Errorf("the repository's secret is in the seed: %s", f)
		}
		if f := it.filesWith(t, ctx, latest.Volume, "archive_mode = off"); !strings.Contains(f, "/v/data/postgresql.auto.conf") {
			t.Errorf("control: the search does not find what is in the seed: %q", f)
		}
	})

	// last: it changes what every later backup holds
	t.Run("tablespace", func(t *testing.T) {
		it.Source(t, ctx, `mkdir -p /tmp/fast && psql -qc "CREATE TABLESPACE fast LOCATION '/tmp/fast'"`)
		it.Backup(t, ctx)
		err := it.tryAdd(t, ctx, "ts", pgbackrestLatest, it.Env)
		if !errors.Is(err, pgctl.ErrSeedFailed) || !strings.Contains(err.Error(), "the backup has a tablespace outside the data directory (/tmp/fast)") {
			t.Fatalf("restore with a tablespace: %v", err)
		}
	})
}

// WAL-G leaves recovery.signal and restore_command to its user, and its
// environment is one people copy from the source, PGHOST and all.
func TestRestoreWALGIT(t *testing.T) {
	ctx, cancel := skipUnlessIT(t)
	defer cancel()
	it := newRestoreIT(t, ctx, pgctltest.WALG)
	mustExec(t, ctx, it.HostConn, `CREATE TABLE events(id int PRIMARY KEY, pad text)`)
	it.events(t, ctx, 100)
	it.Backup(t, ctx)
	it.events(t, ctx, 200)
	target := it.Now(t, ctx)
	it.events(t, ctx, 300)
	it.events(t, ctx, 400)
	quiet := it.Objects(t, ctx)

	// as docs/restore.md has it
	command := func(target string) string {
		return `wal-g backup-fetch "$PGDATA" LATEST
touch "$PGDATA/recovery.signal"
cat >> "$PGDATA/postgresql.auto.conf" <<'EOF'
restore_command = 'wal-g wal-fetch %f %p'
` + target + `EOF`
	}
	latest := it.add(t, ctx, "walg-latest", command(""))
	it.add(t, ctx, "walg-pitr", command("recovery_target_time = '"+target+"'\n"))
	b := it.branch(t, ctx, "walg-latest-1", "walg-latest")
	rows(t, ctx, b, 400)
	rows(t, ctx, it.branch(t, ctx, "walg-pitr-1", "walg-pitr"), 200)
	mustExec(t, ctx, branchConn(b), `CREATE TABLE junk AS SELECT 1 AS x`)
	mustExec(t, ctx, branchConn(b), `SELECT pg_switch_wal()`)
	it.sameObjects(t, ctx, quiet, "two restores and a branch")
	if f := it.filesWith(t, ctx, latest.Volume, pgctltest.S3Secret); f != "" {
		t.Errorf("the repository's secret is in the seed: %s", f)
	}
	if f := it.filesWith(t, ctx, latest.Volume, "wal-g"); f != "" {
		t.Errorf("WAL-G left something in the seed: %s", f)
	}
}

// waitConn waits until a restarted branch takes connections again.
func waitConn(t *testing.T, ctx context.Context, b *registry.Branch) {
	t.Helper()
	port, err := publishedPort(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	b.Port = port
	for range 100 {
		if exec.Command("docker", "exec", b.ContainerID, "pg_isready", "-h", "127.0.0.1", "-U", "postgres").Run() == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("branch %s did not come back", b.Name)
}

// publishedPort is the branch's published port, which a restart changes.
func publishedPort(ctx context.Context, b *registry.Branch) (int, error) {
	out, err := exec.CommandContext(ctx, "docker", "port", b.ContainerID, "5432/tcp").Output()
	if err != nil {
		return 0, fmt.Errorf("read the branch's port: %w", err)
	}
	line, _, _ := strings.Cut(string(out), "\n")
	var port int
	if _, err := fmt.Sscanf(line[strings.LastIndex(line, ":")+1:], "%d", &port); err != nil {
		return 0, fmt.Errorf("read the branch's port from %q: %w", line, err)
	}
	return port, nil
}
