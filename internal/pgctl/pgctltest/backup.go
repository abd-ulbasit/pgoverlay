package pgctltest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"math/big"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	tc "github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/abd-ulbasit/pgoverlay/internal/runtime"
)

// S3Secret is the secret key of BackupRig's object store. Tests look for it
// in places it must never reach.
const S3Secret = "s3cr3t-of-the-backup-repository"

const s3KeyID = "BACKUPRIGKEYID"

// BackupTool is a backup tool BackupRig can archive with: a directory of
// examples/restore, whose Dockerfile builds the image.
type BackupTool string

const (
	PgBackRest BackupTool = "pgbackrest"
	WALG       BackupTool = "wal-g"
)

// BackupRig is a source Postgres that archives its WAL to an S3 server
// (rclone) on the same docker network.
type BackupRig struct {
	Tool     BackupTool
	Image    string // the tool's example image, tagged for these tests
	Network  string
	HostConn string            // the source, from the host
	Env      map[string]string // what a restore needs to reach the repository
	source   tc.Container
	s3       tc.Container
}

// StartBackupRig starts the source and the S3 server, with archiving on (in
// the source's own configuration, so every backup carries it) and no backup
// taken yet. repoRoot is the path to the repository's root.
func StartBackupRig(t *testing.T, ctx context.Context, tool BackupTool, repoRoot string) *BackupRig {
	t.Helper()
	if os.Getenv("DOCKER_HOST") == "" {
		if h := runtime.DockerHostFromCLIContext(); h != "" {
			os.Setenv("DOCKER_HOST", h)
		}
	}
	net, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { net.Remove(context.Background()) })
	r := &BackupRig{Tool: tool, Image: "pgoverlay-it-" + string(tool) + ":17", Network: net.Name}

	// pgBackRest speaks TLS only; WAL-G gets plain HTTP. The directory cache
	// is short because Hide works behind the server's back, and not 0, with
	// which rclone spins on two cores and hardly answers.
	cert, key := selfSigned(t, "s3")
	serve := "rclone serve s3 /data --dir-cache-time 500ms --auth-key " + s3KeyID + "," + S3Secret
	r.s3 = start(t, ctx, tc.ContainerRequest{
		Image:          "rclone/rclone:1.76.1",
		Entrypoint:     []string{"sh", "-c", "mkdir -p /data/backups; " + serve + " --addr :80 & exec " + serve + " --addr :443 --cert /s3.crt --key /s3.key"},
		Networks:       []string{net.Name},
		NetworkAliases: map[string][]string{net.Name: {"s3"}},
		Files: []tc.ContainerFile{
			{Reader: strings.NewReader(cert), ContainerFilePath: "/s3.crt", FileMode: 0o644},
			{Reader: strings.NewReader(key), ContainerFilePath: "/s3.key", FileMode: 0o644},
		},
		HostConfigModifier: limit(256),
		WaitingFor:         wait.ForLog("Starting s3 server").WithOccurrence(2).WithStartupTimeout(60 * time.Second),
	})

	switch tool {
	case PgBackRest:
		r.Env = map[string]string{
			"PGBACKREST_STANZA":                   "prod",
			"PGBACKREST_REPO1_TYPE":               "s3",
			"PGBACKREST_REPO1_PATH":               "/repo",
			"PGBACKREST_REPO1_S3_BUCKET":          "backups",
			"PGBACKREST_REPO1_S3_ENDPOINT":        "s3",
			"PGBACKREST_REPO1_S3_REGION":          "us-east-1",
			"PGBACKREST_REPO1_S3_URI_STYLE":       "path",
			"PGBACKREST_REPO1_STORAGE_VERIFY_TLS": "n",
			"PGBACKREST_REPO1_S3_KEY":             s3KeyID,
			"PGBACKREST_REPO1_S3_KEY_SECRET":      S3Secret,
		}
	case WALG:
		r.Env = map[string]string{
			"WALG_S3_PREFIX":          "s3://backups/walg",
			"AWS_ENDPOINT":            "http://s3:80",
			"AWS_REGION":              "us-east-1",
			"AWS_S3_FORCE_PATH_STYLE": "true",
			"AWS_ACCESS_KEY_ID":       s3KeyID,
			"AWS_SECRET_ACCESS_KEY":   S3Secret,
			// for wal-g on the source; people copy the file as it is
			"PGHOST": "/var/run/postgresql",
			"PGUSER": "postgres",
		}
	}
	env := maps.Clone(r.Env)
	env["POSTGRES_PASSWORD"] = "secret"
	if tool == PgBackRest {
		env["PGBACKREST_PG1_PATH"] = "/var/lib/postgresql/data"
		env["PGBACKREST_REPO1_RETENTION_FULL"] = "9"
	}
	// not testcontainers' FromDockerfile: that builder has no cache to speak
	// of, and installs the backup tool again in every run
	if out, err := exec.CommandContext(ctx, "docker", "build", "-t", r.Image, repoRoot+"/examples/restore/"+string(tool)).CombinedOutput(); err != nil {
		t.Fatalf("build the example image: %v: %s", err, out)
	}
	r.source = start(t, ctx, tc.ContainerRequest{
		Image:          r.Image,
		Env:            env,
		Networks:       []string{net.Name},
		NetworkAliases: map[string][]string{net.Name: {"prod"}},
		ExposedPorts:   []string{"5432/tcp"},
		// archive_mode needs a restart, so it is on from the start; with no
		// archive_command yet, the archiver waits
		Cmd:                []string{"-c", "wal_level=replica", "-c", "archive_mode=on"},
		HostConfigModifier: limit(512),
		WaitingFor: wait.ForAll(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			wait.ForListeningPort("5432/tcp"),
		).WithStartupTimeoutDefault(120 * time.Second),
	})
	mp, err := r.source.MappedPort(ctx, "5432")
	if err != nil {
		t.Fatal(err)
	}
	r.HostConn = fmt.Sprintf("postgres://postgres:secret@localhost:%d/postgres", mp.Num())
	push := "wal-g wal-push %p"
	if tool == PgBackRest {
		push = "pgbackrest archive-push %p"
		r.Source(t, ctx, "pgbackrest stanza-create")
	}
	// a source configured in the usual way: the backup's own files say
	// "archive to production's repository"
	r.Source(t, ctx, `psql -qc "ALTER SYSTEM SET archive_mode = on" -c "ALTER SYSTEM SET archive_command = '`+push+`'" -c "SELECT pg_reload_conf()"`)
	return r
}

// Source runs a shell command in the source container as postgres and
// returns its output.
func (r *BackupRig) Source(t *testing.T, ctx context.Context, script string) string {
	t.Helper()
	return run(t, ctx, r.source, "postgres", script)
}

// Backup takes a full backup.
func (r *BackupRig) Backup(t *testing.T, ctx context.Context) {
	t.Helper()
	if r.Tool == WALG {
		r.Source(t, ctx, `wal-g backup-push "$PGDATA"`)
		return
	}
	// pgBackRest notes the end of a backup in whole seconds and takes a
	// backup for a target only if it ended in an earlier one.
	r.Source(t, ctx, "pgbackrest --type=full --start-fast backup && sleep 1.1")
}

// Now is the source's clock in the form pgBackRest's --target and Postgres's
// recovery_target_time take.
func (r *BackupRig) Now(t *testing.T, ctx context.Context) string {
	t.Helper()
	return strings.TrimSpace(r.Source(t, ctx, `psql -Atc "SELECT to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.US') || '+00'"`))
}

// Archive closes the current WAL segment, waits until it is in the
// repository and returns its name.
func (r *BackupRig) Archive(t *testing.T, ctx context.Context) string {
	t.Helper()
	out := r.Source(t, ctx, `s=$(psql -Atc "SELECT pg_walfile_name(pg_switch_wal())")
for i in $(seq 600); do
  [ "$(psql -Atc "SELECT last_archived_wal >= '$s' FROM pg_stat_archiver")" = t ] && echo "$s" && exit 0
  sleep 0.2
done
psql -xc "SELECT * FROM pg_stat_archiver" >&2; exit 1`)
	return strings.TrimSpace(out)
}

// Objects lists every object in the repository with its size, its
// modification time and its checksum.
func (r *BackupRig) Objects(t *testing.T, ctx context.Context) []string {
	t.Helper()
	out := run(t, ctx, r.s3, "", `cd /data && find . -type f | sort | while read -r f; do echo "$(stat -c '%n %s %y' "$f") $(md5sum < "$f")"; done`)
	return strings.Split(strings.TrimSpace(out), "\n")
}

// Put adds a small object to the root of the repository.
func (r *BackupRig) Put(t *testing.T, ctx context.Context, name string) {
	t.Helper()
	run(t, ctx, r.s3, "", `d=$(find /data -type d -name archive | head -n 1) && [ -n "$d" ] && echo x > "${d%/archive}/`+name+`" && sleep 1`)
}

// Hide takes the WAL segment out of the repository until the returned
// function is called.
func (r *BackupRig) Hide(t *testing.T, ctx context.Context, segment string) (restore func()) {
	t.Helper()
	run(t, ctx, r.s3, "", `cd /data && f=$(find . -name "`+segment+`*" ! -name "*.backup*") && [ -n "$f" ] && echo "$f" > /hidden.name && mv "$f" /hidden && sleep 1`)
	return func() {
		t.Helper()
		run(t, ctx, r.s3, "", `cd /data && mv /hidden "$(cat /hidden.name)" && sleep 1`)
	}
}

func run(t *testing.T, ctx context.Context, c tc.Container, user, script string) string {
	t.Helper()
	opts := []tcexec.ProcessOption{tcexec.Multiplexed()}
	if user != "" {
		opts = append(opts, tcexec.WithUser(user))
	}
	code, out, err := c.Exec(ctx, []string{"sh", "-c", script}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(out)
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Fatalf("%s: exit %d: %s", script, code, b)
	}
	return string(b)
}

func start(t *testing.T, ctx context.Context, req tc.ContainerRequest) tc.Container {
	t.Helper()
	c, err := tc.GenericContainer(ctx, tc.GenericContainerRequest{ContainerRequest: req, Started: true})
	if c != nil {
		t.Cleanup(func() { c.Terminate(context.Background()) })
	}
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func limit(megabytes int64) func(*container.HostConfig) {
	return func(h *container.HostConfig) {
		h.Memory = megabytes << 20
		h.NanoCPUs = 2e9
	}
}

// selfSigned makes a certificate for host.
func selfSigned(t *testing.T, host string) (cert, key string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}))
}

// EnvList is r.Env as NAME=value entries.
func (r *BackupRig) EnvList() []string {
	var env []string
	for _, k := range slices.Sorted(maps.Keys(r.Env)) {
		env = append(env, k+"="+r.Env[k])
	}
	return env
}
