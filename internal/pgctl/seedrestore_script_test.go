package pgctl

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/abd-ulbasit/pgoverlay/internal/runtime"
)

// Stubs restoreScript needs on top of settleScriptStubs. postgres answers -V
// and -C restore_command (read from the restored auto.conf, as the real one
// does); the rest is the settle's.
var restoreScriptStubs = map[string]string{
	"postgres": `echo "$*" >> "$REC/postgres"
case "$1" in
-V) echo "postgres (PostgreSQL) ${STUB_IMAGE_VERSION:-17.2} (Debian 17.2-1)" ;;
-C)
  if [ -n "${STUB_CONFIG_FAIL:-}" ]; then echo "$STUB_CONFIG_FAIL" >&2; exit 1; fi
  sed -n "s/^$2 = '\(.*\)'$/\1/p" "$PGDATA/postgresql.auto.conf" | tail -n 1 ;;
esac`,
	// what the server would do with the archive is one line in the log here
	"pg_ctl": strings.Replace(settleScriptStubs["pg_ctl"], `  : > "$REC/up"`,
		`  : > "$REC/up"
  if [ -n "${STUB_REPLAY:-}" ]; then (cd "$d" && eval "$STUB_REPLAY") >> "$log" 2>&1; fi`, 1),
	"psql": strings.Replace(settleScriptStubs["psql"], `case "$sql" in
`, `case "$sql" in
'SELECT 1')
  if [ -n "${STUB_ROLE_FAIL:-}" ]; then echo "$STUB_ROLE_FAIL" >&2; exit 2; fi ;;
*pg_last_xact_replay_timestamp*) echo "${STUB_RESTORED-2026-12-31T12:41:59.694792Z}" ;;
`, 1),
	"pg_controldata": settleScriptStubs["pg_controldata"] + `
echo "Bytes per WAL segment:                16777216"
echo "Latest checkpoint's REDO WAL file:    000000010000000000000004"`,
}

// goodRestore is a restore command that leaves what pgBackRest leaves: a
// data directory with the source's settings, recovery.signal and a
// restore_command.
const goodRestore = `mkdir -p "$PGDATA/pg_wal/.wal-g" "$PGDATA/pg_tblspc" "$PGDATA/base" "$PGDATA/global"
echo 17 > "$PGDATA/PG_VERSION"
printf '%s\n' "shared_buffers = 1GB" "#archive_mode = off" "Archive_Mode = on" "  archive_command = 'push %p --key hunter2hunter2'" > "$PGDATA/postgresql.conf"
printf '%s\n' "work_mem = '8MB'" "primary_conninfo = 'host=prod password=oldprodpass'" \
  "# primary_slot_name = 'x'" "archive_cleanup_command = 'rm -f /archive/*'" "recovery_target_timeline = 'latest'" \
  "restore_command = 'cp \"$ARCHIVE/%f\" \"%p\"'" > "$PGDATA/postgresql.auto.conf"
echo "START WAL LOCATION: 0/4000028 (file 000000010000000000000004)" > "$PGDATA/backup_label"
: > "$PGDATA/recovery.signal"
chmod 0755 "$PGDATA"
`

type restoreRun struct {
	settleRun
	archive string
}

// runRestoreScript runs the helper SeedRestore starts, against the stubs and
// an archive that holds the WAL segment the backup starts in. s.Command is
// put into a file the actual command reads: the fixtures spell out what
// Validate rightly refuses to store.
func runRestoreScript(t *testing.T, s SeedRestoreSpec, extraEnv ...string) restoreRun {
	t.Helper()
	d := &recordingDriver{respond: func(i int, h runtime.HelperSpec) (string, error) {
		return "pgoverlay-data-version=17\npgoverlay-server-version=postgres (PostgreSQL) 17.2\n", nil
	}}
	body := filepath.Join(t.TempDir(), "restore")
	if err := os.WriteFile(body, []byte(s.Command+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.Image, s.Volume, s.Command = "img", "v", `. "$RESTORE"`
	extraEnv = slices.DeleteFunc(extraEnv, func(e string) bool {
		note, ok := strings.CutPrefix(e, "COMMAND_NOTE=")
		if ok {
			s.Command += " # " + note
		}
		return ok
	})
	if s.User == "" {
		s.User = "app"
	}
	if _, err := SeedRestore(t.Context(), d, s); err != nil {
		t.Fatal(err)
	}
	h := d.helpers[1]
	stubs, rec, archive := t.TempDir(), t.TempDir(), t.TempDir()
	data := filepath.Join(t.TempDir(), "data")
	all := maps.Clone(settleScriptStubs)
	maps.Copy(all, restoreScriptStubs)
	for name, body := range all {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	addTruncateStub(t, stubs)
	addTimeoutStub(t, stubs)
	if err := os.WriteFile(filepath.Join(archive, "000000010000000000000004"), []byte("wal"), 0o600); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(extraEnv, "LEFTOVER=1") {
		if err := os.Mkdir(data, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	args := append([]string{}, h.Cmd[1:]...)
	args[3] = data // the script's $1, /seed/data in the helper
	cmd := exec.Command(h.Cmd[0], args...)
	cmd.Env = append([]string{
		"PATH=" + stubs + string(os.PathListSeparator) + os.Getenv("PATH"),
		"REC=" + rec, "TMPDIR=" + t.TempDir(), "ARCHIVE=" + archive, "RESTORE=" + body,
		"STUB_LOGIN_OK=postgres app",
	}, append(h.Env, extraEnv...)...)
	out, err := cmd.CombinedOutput()
	return restoreRun{settleRun{rec: rec, data: data, out: string(out), failed: err != nil}, archive}
}

func (r restoreRun) dataFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.data, name))
	if err != nil {
		t.Fatalf("%v (script output:\n%s)", err, r.out)
	}
	return string(b)
}

func TestRestoreScript(t *testing.T) {
	t.Parallel()
	r := runRestoreScript(t, SeedRestoreSpec{Command: goodRestore, Database: "shop",
		Env: map[string]string{"REPO_SECRET": "s3cr3ts3cr3t"}})
	if r.failed {
		t.Fatalf("script failed:\n%s", r.out)
	}
	if got := strings.Join(strings.Fields(r.file(t, "order")), " "); got != "start vacuum statistics statistics statistics statistics checkpoint switch stop sync" {
		t.Errorf("steps = %q", got)
	}
	// Postgres gets the wrapper instead of the configured command, and never
	// the source's own archive commands
	start, _, _ := strings.Cut(r.file(t, "pg_ctl"), "\n")
	for _, want := range []string{
		"-c archive_mode=off ", "-c archive_cleanup_command= ", "-c recovery_end_command= ",
		"-c recovery_target_action=promote ", "-c primary_conninfo= ", "-c lc_messages=C",
		"-c recovery_min_apply_delay=0 ",
		`/fetch-wal "%f" "%p" "%r"'`,
	} {
		if !strings.Contains(start, want) {
			t.Errorf("pg_ctl start lacks %q:\n%s", want, start)
		}
	}
	if auto := r.dataFile(t, "postgresql.auto.conf"); auto != "work_mem = '8MB'\narchive_mode = off\n" {
		t.Errorf("postgresql.auto.conf = %q", auto)
	}
	if conf := r.dataFile(t, "postgresql.conf"); conf != "shared_buffers = 1GB\n" {
		t.Errorf("postgresql.conf = %q", conf)
	}
	if _, err := os.Stat(filepath.Join(r.data, "pg_wal/.wal-g")); err == nil {
		t.Error("WAL-G's prefetch directory is in the seed")
	}
	if fi, err := os.Stat(r.data); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("data directory: %v, %v", fi, err)
	}
	// branches are served as this role and database, so both are tried
	if psql := r.file(t, "psql"); !strings.Contains(psql, "app@shop: SELECT 1\n") {
		t.Errorf("the role and the database were not tried: %q", psql)
	}
	if !strings.Contains(r.out, "pgoverlay-restored-to=2026-12-31T12:41:59.694792Z\n") {
		t.Errorf("no replay time in the report:\n%s", r.out)
	}
	if !strings.Contains(r.out, "pgoverlay-recovery-target=\n") {
		t.Errorf("no recovery target in the report:\n%s", r.out)
	}
	if left, _ := os.ReadDir(filepath.Join(r.data, "pg_wal")); len(left) > 0 {
		t.Errorf("left in pg_wal: %v", left)
	}
	if lines := strings.Count(r.out, "\n"); lines > 20 {
		t.Errorf("the report is %d lines; the runtime keeps 20:\n%s", lines, r.out)
	}
	if entries, _ := filepath.Glob(filepath.Join(r.rec, "../*/pgoverlay-settle.*")); len(entries) > 0 {
		t.Errorf("temporary files left: %v", entries)
	}
}

// Files the restore command keeps outside the data directory must be there
// while Postgres replays.
func TestRestoreScriptKeepsTheCommandsFiles(t *testing.T) {
	t.Parallel()
	r := runRestoreScript(t, SeedRestoreSpec{Command: goodRestore + `: > "$REC/key"
echo "restore_command = 'test -e \"$REC/key\" && cp \"$ARCHIVE/%f\" \"%p\"'" >> "$PGDATA/postgresql.auto.conf"`})
	if r.failed {
		t.Fatalf("script failed:\n%s", r.out)
	}
}

// A server that was itself restored to a point in time still has that target
// in its configuration, and so has a backup of it. Replay would stop there,
// which is not what a command without a target asks for.
func TestRestoreScriptRecoveryTarget(t *testing.T) {
	const at = "2020-01-01 00:00:00+00"
	for _, tc := range []struct {
		name, setting, command string
		env                    map[string]string
		want                   string // the refusal, or the report
	}{
		{"left over", "recovery_target_time = '" + at + "'", "restore", nil,
			"the restored configuration sets recovery_target_time to " + at + ", which the restore command does not ask for"},
		{"a timeline left over", "recovery_target_timeline = '3'", "restore", nil,
			"the restored configuration sets recovery_target_timeline to 3, which"},
		{"in the command", "recovery_target_time = '" + at + "'", "restore '" + at + "'", nil,
			"pgoverlay-recovery-target=recovery_target_time " + at + "\n"},
		{"computed in the command", "recovery_target_time = '" + at + "'", "restore --target=$(date)", nil,
			"pgoverlay-recovery-target=recovery_target_time " + at + "\n"},
		{"in the environment", "recovery_target = 'immediate'", "restore", map[string]string{"TYPE": "immediate"},
			"pgoverlay-recovery-target=recovery_target immediate\n"},
		{"a timeline chosen", "recovery_target_timeline = 'current'", "restore", nil, "pgoverlay-recovery-target=\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := runRestoreScript(t, SeedRestoreSpec{Command: goodRestore + `echo "` + tc.setting + `" >> "$PGDATA/postgresql.auto.conf"`, Env: tc.env},
				"COMMAND_NOTE="+tc.command)
			if refused := !strings.HasPrefix(tc.want, "pgoverlay-"); r.failed != refused || !strings.Contains(r.out, tc.want) {
				t.Fatalf("failed %v, want %q:\n%s", r.failed, tc.want, r.out)
			}
		})
	}
}

// A backup tool may leave pg_wal out, and a restore_command may name the
// data directory.
func TestRestoreScriptWithoutPgWal(t *testing.T) {
	t.Parallel()
	r := runRestoreScript(t, SeedRestoreSpec{Command: goodRestore + `rm -r "$PGDATA/pg_wal"
echo "restore_command = 'cp \"$ARCHIVE/%f\" \"\$PGDATA/%p\"'" >> "$PGDATA/postgresql.auto.conf"`})
	if r.failed {
		t.Fatalf("script failed:\n%s", r.out)
	}
}

// A configuration file is bytes. In a UTF-8 locale GNU grep takes one with a
// Latin-1 letter for binary and drops that line, which can be a setting.
func TestRestoreScriptKeepsOtherEncodings(t *testing.T) {
	t.Parallel()
	r := runRestoreScript(t, SeedRestoreSpec{Command: goodRestore + `printf 'work_mem = 7MB\n# M\374nchen\nmaintenance_work_mem = 77MB\n' > "$PGDATA/postgresql.conf"`},
		"LC_ALL="+utf8Locale(t))
	if r.failed {
		t.Fatalf("script failed:\n%s", r.out)
	}
	if got, want := r.dataFile(t, "postgresql.conf"), "work_mem = 7MB\n# M\374nchen\nmaintenance_work_mem = 77MB\n"; got != want {
		t.Errorf("postgresql.conf = %q, want %q", got, want)
	}
}

func utf8Locale(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("locale", "-a").Output()
	if err != nil {
		t.Fatalf("list the locales: %v", err)
	}
	for _, l := range strings.Fields(string(out)) {
		if strings.EqualFold(l, "C.UTF-8") || strings.EqualFold(l, "C.utf8") || l == "en_US.UTF-8" {
			return l
		}
	}
	t.Fatalf("no UTF-8 locale among %s", out)
	return ""
}

// Who chose a timeline does not care that a newer one is incomplete.
func TestRestoreScriptChosenTimeline(t *testing.T) {
	const replay = `STUB_REPLAY=echo 3 > "$ARCHIVE/00000003.history"
eval "$(sed -n "s/.*restore_command=\(sh [^ ]*fetch-wal\).*/\1/p" "$REC/pg_ctl") 00000002.history x 000000010000000000000004" || echo "exit $?" > "$REC/history"`
	for timeline, want := range map[string]string{"latest": "exit 200\n", "current": "exit 1\n"} {
		t.Run(timeline, func(t *testing.T) {
			t.Parallel()
			r := runRestoreScript(t, SeedRestoreSpec{Command: goodRestore + `echo "recovery_target_timeline = '` + timeline + `'" >> "$PGDATA/postgresql.auto.conf"`}, replay)
			if got := r.file(t, "history"); got != want {
				t.Errorf("the missing 00000002.history ended with %q, want %q:\n%s", got, want, r.out)
			}
		})
	}
}

// A copied standby need not have an archive. What it has is its own WAL.
func TestRestoreScriptStandbyWithoutArchive(t *testing.T) {
	t.Parallel()
	r := runRestoreScript(t, SeedRestoreSpec{Command: goodRestore + `rm "$PGDATA/recovery.signal"
: > "$PGDATA/standby.signal"
echo "primary_conninfo = 'host=prod'" > "$PGDATA/postgresql.auto.conf"`},
		`STUB_REPLAY=ls > "$REC/files"`)
	if r.failed {
		t.Fatalf("script failed:\n%s", r.out)
	}
	if got := r.file(t, "files"); strings.Contains(got, ".signal") {
		t.Errorf("a signal file is there at the start: %q", got)
	}
}

// Without recovery.signal the backup's own WAL is all there is: the restore
// command's settings are not used, and no archive is asked for anything.
func TestRestoreScriptWithoutArchive(t *testing.T) {
	t.Parallel()
	r := runRestoreScript(t, SeedRestoreSpec{Command: goodRestore + `rm "$PGDATA/recovery.signal"`}, "STUB_RESTORED=")
	if r.failed {
		t.Fatalf("script failed:\n%s", r.out)
	}
	if start := r.file(t, "pg_ctl"); strings.Contains(start, "fetch-wal") {
		t.Errorf("the archive wrapper is set without an archive recovery:\n%s", start)
	}
	if !strings.Contains(r.out, "pgoverlay-restored-to=\n") {
		t.Errorf("report:\n%s", r.out)
	}
}

func TestRestoreScriptStandbyBecomesRecovery(t *testing.T) {
	t.Parallel()
	r := runRestoreScript(t, SeedRestoreSpec{Command: goodRestore + `mv "$PGDATA/recovery.signal" "$PGDATA/standby.signal"`},
		`STUB_REPLAY=ls *.signal > "$REC/signals"`)
	if r.failed {
		t.Fatalf("script failed:\n%s", r.out)
	}
	if got := r.file(t, "signals"); got != "recovery.signal\n" {
		t.Errorf("signal files at the start = %q", got)
	}
}

func TestRestoreScriptRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		env           []string
		want          string
	}{
		{"the command fails", `echo "ERROR: [075]: no backup set found to restore" >&2; exit 75`, nil,
			"ERROR: [075]: no backup set found to restore\nthe restore command failed (exit 75)\n"},
		{"a line of the command fails", `false
` + goodRestore, nil, "the restore command failed (exit 1)\n"},
		{"nothing restored", `true`, nil,
			"the restore command succeeded but left no PostgreSQL data directory in $PGDATA"},
		{"a tablespace", goodRestore + `ln -s /mnt/fast "$PGDATA/pg_tblspc/16400"`, nil,
			"the backup has a tablespace outside the data directory (/mnt/fast), which a seed cannot hold"},
		// Postgres makes the link from this file when it starts
		{"a tablespace the tool left out", goodRestore + `echo "16400 /mnt/fast" > "$PGDATA/tablespace_map"`, nil,
			"the backup has a tablespace outside the data directory (/mnt/fast), which a seed cannot hold"},
		{"a tablespace made after the backup", goodRestore, []string{`STUB_REPLAY=ln -s /mnt/fast pg_tblspc/16400`},
			"a tablespace outside the data directory (/mnt/fast) was created after the backup, and a seed cannot hold it"},
		{"pg_wal elsewhere", goodRestore + `rm -r "$PGDATA/pg_wal"; ln -s /wal "$PGDATA/pg_wal"`, nil,
			"the restored data directory has a symbolic link (pg_wal to /wal), and what it points to would be lost"},
		{"no restore_command", goodRestore + `echo "work_mem = '1MB'" > "$PGDATA/postgresql.auto.conf"`, nil,
			"the restored data directory has recovery.signal but no restore_command"},
		{"unreadable configuration", goodRestore, []string{"STUB_CONFIG_FAIL=syntax error in file postgresql.conf line 3"},
			"postgres cannot read the restored configuration: syntax error in file postgresql.conf line 3\n"},
		{"the first segment is gone", goodRestore + `rm "$ARCHIVE"/*4`, nil,
			"the archive did not deliver 000000010000000000000004, the first WAL segment the backup needs (restore_command exited 1)"},
		{"no such role", goodRestore, []string{`STUB_ROLE_FAIL=psql: error: FATAL:  role "app" does not exist`},
			`branches connect as role app to database postgres, which the restored backup refuses (set --user and --database to ones it has): psql: error: FATAL:  role "app" does not exist`},
		{"replay ends inside a segment", goodRestore, []string{`STUB_REPLAY=echo wal > "$ARCHIVE/000000010000000000000005"`},
			"replay ended in 000000010000000000000004 or right after it, where postgres could not read on, but the archive goes on (000000010000000000000005 is there)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := runRestoreScript(t, SeedRestoreSpec{Command: tc.command}, tc.env...)
			if !r.failed {
				t.Fatalf("the script succeeded:\n%s", r.out)
			}
			if !strings.Contains(r.out, tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, r.out)
			}
		})
	}
}

// A replay that stopped at its target, or at the end of the archive, may
// well leave later segments behind.
func TestRestoreScriptAcceptsAnEarlyEnd(t *testing.T) {
	for name, replay := range map[string]string{
		"target":         `echo wal > "$ARCHIVE/000000010000000000000005"; echo "LOG:  recovery stopping before commit of transaction 7"`,
		"end of archive": `eval "$(sed -n "s/.*restore_command=\(sh [^ ]*fetch-wal\).*/\1/p" "$REC/pg_ctl") 000000010000000000000005 x 000000010000000000000004" || true; echo wal > "$ARCHIVE/000000010000000000000005"`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if r := runRestoreScript(t, SeedRestoreSpec{Command: goodRestore}, "STUB_REPLAY="+replay); r.failed {
				t.Fatalf("script failed:\n%s", r.out)
			}
		})
	}
}

// The image's major version is reported before anything starts on the data
// directory, and SeedRestore turns it into ErrVersionMismatch.
func TestRestoreScriptOtherMajor(t *testing.T) {
	t.Parallel()
	r := runRestoreScript(t, SeedRestoreSpec{Command: goodRestore}, "STUB_IMAGE_VERSION=16.4")
	if !r.failed || r.has("pg_ctl") {
		t.Fatalf("failed %v, started %v:\n%s", r.failed, r.has("pg_ctl"), r.out)
	}
	if c := parseSeededCluster(r.out); c.dataMajor != "17" || c.serverMajor != "16" {
		t.Errorf("reported %+v", c)
	}
}

func TestRestoreScriptFindsSecretsInTheSeed(t *testing.T) {
	const secret = "abc$def/ghi*jkl"
	spec := func(extra string) SeedRestoreSpec {
		return SeedRestoreSpec{Command: goodRestore + extra,
			Env: map[string]string{"REPO_SECRET": secret, "REPO_BUCKET": "bucket-name"}}
	}
	for _, tc := range []struct{ name, command, file string }{
		{"a config of the tool", `echo "key=$REPO_SECRET" > "$PGDATA/pgbackrest.conf"`, "pgbackrest.conf"},
		{"an included config", `mkdir "$PGDATA/conf.d"; echo "restore_command = 'x $REPO_SECRET'" > "$PGDATA/conf.d/r.conf"`, "conf.d/r.conf"},
		{"a config named pg_", `echo "$REPO_SECRET" > "$PGDATA/pg_ident.conf"`, "pg_ident.conf"},
		{"an old log", `mkdir "$PGDATA/pg_log"; echo "$REPO_SECRET" > "$PGDATA/pg_log/restore.log"`, "pg_log/restore.log"},
		{"next to the data directory", `echo "$REPO_SECRET" > "$PGDATA/../repo.conf"`, "../repo.conf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := runRestoreScript(t, spec(tc.command))
			if !r.failed || !strings.Contains(r.out, "the value of REPO_SECRET is in "+tc.file+" of the restored data directory") {
				t.Fatalf("failed %v:\n%s", r.failed, r.out)
			}
			if strings.Contains(r.out, secret) {
				t.Errorf("the message shows the secret:\n%s", r.out)
			}
		})
	}
	// A key has several lines. Its first is in every key file, and the empty
	// one after its last is in every file.
	const key = "-----BEGIN PLACEHOLDER-----\nMIIEvQIBADANBgkqhkiG9w0B\n-----END PLACEHOLDER-----\n"
	pem := func(command string) SeedRestoreSpec {
		s := spec(command)
		s.Env["REPO_PRIVATE_KEY"] = key
		return s
	}
	t.Run("key", func(t *testing.T) {
		t.Parallel()
		r := runRestoreScript(t, pem(`printf '%s' "$REPO_PRIVATE_KEY" > "$PGDATA/repo.pem"`))
		if !r.failed || !strings.Contains(r.out, "the value of REPO_PRIVATE_KEY is in repo.pem of the restored data directory") {
			t.Fatalf("failed %v:\n%s", r.failed, r.out)
		}
	})
	t.Run("another key", func(t *testing.T) {
		t.Parallel()
		r := runRestoreScript(t, pem(`printf -- '-----BEGIN PLACEHOLDER-----\nc2VydmVyIGtleQ==\n-----END PLACEHOLDER-----\n' > "$PGDATA/server.key"`))
		if r.failed {
			t.Fatalf("the server's own key was taken for the repository's:\n%s", r.out)
		}
	})
	// in a setting that is removed anyway it does no harm, and a value that
	// is no secret may be anywhere
	t.Run("harmless", func(t *testing.T) {
		t.Parallel()
		r := runRestoreScript(t, spec(`echo "restore_command = 'KEY=$REPO_SECRET cp \"$ARCHIVE/%f\" \"%p\"'" >> "$PGDATA/postgresql.auto.conf"
echo "cluster_name = 'bucket-name'" >> "$PGDATA/postgresql.conf"`))
		if r.failed {
			t.Fatalf("script failed:\n%s", r.out)
		}
		if strings.Contains(r.dataFile(t, "postgresql.auto.conf"), secret) {
			t.Error("the secret is still in postgresql.auto.conf")
		}
	})
}

// What an interrupted seed left on a volume is no place for a restore.
func TestRestoreScriptNeedsAnEmptyVolume(t *testing.T) {
	t.Parallel()
	r := runRestoreScript(t, SeedRestoreSpec{Command: goodRestore}, "LEFTOVER=1")
	if !r.failed || !strings.Contains(r.out, "the seed's volume already holds a data directory") {
		t.Fatalf("failed %v:\n%s", r.failed, r.out)
	}
	if _, err := os.Stat(filepath.Join(r.data, "PG_VERSION")); err == nil {
		t.Error("the restore command ran")
	}
}
