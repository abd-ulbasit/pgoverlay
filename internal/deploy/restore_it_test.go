package deploy

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// testRestoreFromBackup does what docs/restore.md says with pgb itself: it
// restores a WAL-G backup from an S3 server in the cluster, branches from it
// and refreshes it. The source and the S3 server have a namespace of their
// own. The credentials may write and delete, as people's often may, and still
// nothing in the repository may change.
func testRestoreFromBackup(t *testing.T, kc, base string) {
	const (
		ns      = "pgoverlay-it-backup"
		image   = "pgoverlay-it-wal-g:17"
		s3Image = "rclone/rclone:1.76.1"
		keyID   = "KUBEITKEYID"
		secret  = "s3cr3t-of-the-kube-it-repository"
	)
	run(t, "docker", "build", "-t", image, "examples/restore/wal-g")
	run(t, "docker", "pull", "-q", s3Image)
	loadImages(t, image, s3Image)

	kubectl := func(ns string, args ...string) string {
		t.Helper()
		return strings.TrimSpace(run(t, "kubectl", append([]string{"--kubeconfig", kc, "-n", ns}, args...)...))
	}
	kubectl(ns, "create", "namespace", ns)
	t.Cleanup(func() {
		exec.Command("kubectl", "--kubeconfig", kc, "delete", "namespace", ns, "--ignore-not-found", "--wait=false").Run()
	})
	dumpOnFailure(t, kc, ns)
	t.Cleanup(func() {
		for _, pod := range []string{"prod", "s3"} {
			if t.Failed() {
				out, err := exec.Command("kubectl", "--kubeconfig", kc, "-n", ns, "logs", pod, "--tail=100").CombinedOutput()
				t.Logf("=== log of %s (err=%v) ===\n%s", pod, err, out)
			}
		}
	})

	env := []string{
		"WALG_S3_PREFIX=s3://backups/walg",
		"AWS_ENDPOINT=http://s3." + ns + ".svc:80",
		"AWS_REGION=us-east-1",
		"AWS_S3_FORCE_PATH_STYLE=true",
		"AWS_ACCESS_KEY_ID=" + keyID,
		"AWS_SECRET_ACCESS_KEY=" + secret,
		"PGHOST=/var/run/postgresql",
		"PGUSER=postgres",
	}
	envFile := filepath.Join(t.TempDir(), "walg.env")
	if err := os.WriteFile(envFile, []byte(strings.Join(env, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	kubectl(ns, "run", "s3", "--image="+s3Image, "--restart=Never", "--port=80", "--expose", "--command", "--",
		"sh", "-c", "mkdir -p /data/backups; exec rclone serve s3 /data --dir-cache-time 500ms --addr :80 --auth-key "+keyID+","+secret)
	waitPodReady(t, kc, ns, "s3", 2*time.Minute)
	source := []string{"run", "prod", "--image=" + image, "--restart=Never", "--env=POSTGRES_PASSWORD=secret"}
	for _, e := range env {
		source = append(source, "--env="+e)
	}
	kubectl(ns, append(source, "--", "-c", "wal_level=replica", "-c", "archive_mode=on")...)
	waitPostgresReady(t, kc, ns, "prod")

	prod := func(script string) string {
		t.Helper()
		return kubectl(ns, "exec", "prod", "--", "gosu", "postgres", "sh", "-ec", script)
	}
	// events adds 100 rows and waits until their WAL is in the repository.
	events := func(upTo int) {
		t.Helper()
		prod(fmt.Sprintf(`psql -qc "INSERT INTO events SELECT generate_series(%d, %d)"
s=$(psql -Atc "SELECT pg_walfile_name(pg_switch_wal())")
for i in $(seq 300); do
  if [ "$(psql -Atc "SELECT last_archived_wal >= '$s' FROM pg_stat_archiver")" = t ]; then exit 0; fi
  sleep 0.2
done
psql -xc "SELECT * FROM pg_stat_archiver"; exit 1`, upTo-99, upTo))
	}
	// objects lists the repository with sizes, times and checksums.
	objects := func() []string {
		t.Helper()
		return strings.Split(kubectl(ns, "exec", "s3", "--", "sh", "-c",
			`cd /data && find . -type f | sort | while read -r f; do echo "$(stat -c '%n %s %y' "$f") $(md5sum < "$f")"; done`), "\n")
	}

	prod(`psql -qc "ALTER SYSTEM SET archive_command = 'wal-g wal-push %p'" -c "SELECT pg_reload_conf()" -c "CREATE TABLE events(id int PRIMARY KEY)"`)
	events(100)
	prod(`wal-g backup-push "$PGDATA"`)
	events(200) // only in the archive
	repo := objects()

	bin := filepath.Join(t.TempDir(), "pgb")
	run(t, "go", "build", "-o", bin, "./cmd/pgb")
	pgb := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), "PGOVERLAY_SERVER="+base, "PGOVERLAY_TOKEN="+apiToken)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("pgb %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	query := func(branch, sql string) string {
		t.Helper()
		return kubectl(helmNS, "exec", "-q", "pgoverlay-br-"+branch, "--", "psql", "-U", "postgres", "-h", "/var/run/postgresql", "-Atqc", sql)
	}
	// branch creates a branch, expects the first n events in it and the
	// repository as it was. A branch has no credentials, so the repository
	// would not show that it tries to archive: archive_mode does.
	branch := func(name string, n int) {
		t.Helper()
		pgb("branch", "create", name, "--from", "restored")
		if got, want := query(name, "SELECT count(*), max(id) FROM events"), fmt.Sprintf("%d|%d", n, n); got != want {
			t.Errorf("branch %s: count and last event are %s, want %s", name, got, want)
		}
		if got := query(name, "SHOW archive_mode"); got != "off" {
			t.Errorf("branch %s: archive_mode is %s, want off", name, got)
		}
		if now := objects(); !slices.Equal(now, repo) {
			t.Errorf("the repository changed:\nbefore:\n%s\nafter:\n%s", strings.Join(repo, "\n"), strings.Join(now, "\n"))
		}
	}

	start := time.Now()
	t.Log(pgb("source", "add", "restored", "--via", "restore", "--image", image, "--restore-env-file", envFile,
		"--restore-command", `wal-g backup-fetch "$PGDATA" LATEST
touch "$PGDATA/recovery.signal"
cat >> "$PGDATA/postgresql.auto.conf" <<'EOF'
restore_command = 'wal-g wal-fetch %f %p'
EOF`))
	t.Logf("restored in %s", time.Since(start))
	branch("restored-1", 200)

	events(300)
	before := repo
	if repo = objects(); slices.Equal(repo, before) {
		t.Fatal("100 more events did not change the list of the repository, so comparing it proves nothing")
	}
	t.Log(pgb("source", "refresh", "restored", "--restore-env-file", envFile))
	branch("restored-2", 300)
	if got := query("restored-1", "SELECT count(*) FROM events"); got != "200" {
		t.Errorf("the branch from before the refresh has %s events now, want 200", got)
	}

	if left := kubectl(helmNS, "get", "secrets", "-l", "pgoverlay.role=helper", "-o", "name"); left != "" {
		t.Errorf("the credentials are still in the cluster: %s", left)
	}

	pgb("branch", "destroy", "restored-1")
	pgb("branch", "destroy", "restored-2")
	pgb("source", "rm", "restored")
}
