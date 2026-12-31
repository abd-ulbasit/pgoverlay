package pgctl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/abd-ulbasit/pgoverlay/internal/runtime"
)

// SeedRestoreSpec is a seed built by restoring a physical backup instead of
// copying a live server. Of the embedded SeedSpec it uses Image, Volume,
// MountKind, Network, User, Settle and Owner; there is no source server, so
// Host, Port, Password and SSLMode stay empty.
type SeedRestoreSpec struct {
	SeedSpec
	// Database is the database branches are served as ("" = postgres). It
	// and User must exist in the backup.
	Database string
	// Command is the shell command that restores the backup into $PGDATA.
	// The registry stores it and the API shows it, so it must name secrets
	// as variables, never spell them out.
	Command string
	// Env is the environment of the restore command and of the
	// restore_command it leaves behind: the repository's settings and
	// credentials. It exists only in the seed helper.
	Env map[string]string
}

var (
	envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// secretNameRe matches the names of variables and options that carry a
	// secret, and notSecretRe those that only say where one is kept or of
	// what kind it is (PGBACKREST_REPO1_S3_KEY_TYPE=shared).
	secretNameRe = regexp.MustCompile(`(?i)secret|passw|passphrase|token|credential|connection[_-]?string|access[_-]?key|cipher[_-]?pass|key$|(^|[_-])sas([_-]|$)`)
	notSecretRe  = regexp.MustCompile(`(?i)(file|path|dir|type|fd)$|^google_application_credentials$|^no-`)
	// targetRe finds the word that a command, script or variable which asks
	// for a recovery target will hold somewhere.
	targetRe = regexp.MustCompile(`(?i)target`)
	// givenRes find the usual ways to give an option or variable a value, up
	// to the value: NAME=, name = and --name, and "name": in JSON.
	givenRes = []*regexp.Regexp{
		regexp.MustCompile(`(?:^|[^\w${-])-{0,2}([A-Za-z_][\w-]*)\s*=\s*`),
		regexp.MustCompile(`--([A-Za-z][\w-]*)\s+`),
		regexp.MustCompile(`([A-Za-z_][\w-]*)\\?["']\s*:\s*`),
	}
	// choiceRe matches values that choose a method (barman's
	// --azure-credential, ssh -o PasswordAuthentication=no), and pathRe the
	// path of the file that holds a key (--repo1-gcs-key=/etc/gcs.json).
	// secretItselfRe names what is never given as a path; an AWS secret can
	// look like one.
	choiceRe       = regexp.MustCompile(`^(yes|no|on|off|true|false|none|default|azure-cli|managed-identity)$`)
	pathRe         = regexp.MustCompile(`^(/[\w.@-]+)+$`)
	secretItselfRe = regexp.MustCompile(`(?i)secret|passw|passphrase|token|access`)
	// urlPasswordRe finds scheme://user:password@host with a literal password.
	urlPasswordRe = regexp.MustCompile(`://[^/\s:@]*:[^$\s@/][^\s@/]*@`)
)

// isSecretName reports whether a variable or option of this name holds a
// secret itself.
func isSecretName(name string) bool {
	return secretNameRe.MatchString(name) && !notSecretRe.MatchString(name)
}

// minSecretLen is the shortest value treated as a secret when helper output
// and the restored files are searched: shorter ones ("n", "1", "true") are
// settings, and would match everywhere.
const minSecretLen = 6

// Validate rejects a restore that can never seed, or that would put a
// secret into the registry.
func (s SeedRestoreSpec) Validate() error {
	mode, err := ParseSettleMode(string(s.Settle))
	switch {
	case err != nil:
		return fmt.Errorf("%w: %v", ErrInvalidSpec, err)
	case mode == SettleOff:
		return fmt.Errorf("%w: a restored backup must be settled, and the seed settle is off: every branch would have to replay the archive itself, with the repository's credentials; use freeze or recover (--seed-settle, $%s)", ErrInvalidSpec, SettleEnv)
	case strings.TrimSpace(s.Command) == "":
		return fmt.Errorf("%w: the restore command is empty", ErrInvalidSpec)
	case strings.TrimSpace(s.User) == "":
		return fmt.Errorf("%w: the user branches connect as is empty", ErrInvalidSpec)
	case s.Owner != "" && !ownerSpecRe.MatchString(s.Owner):
		return fmt.Errorf("%w: owner %q is not a numeric uid:gid", ErrInvalidSpec, s.Owner)
	}
	for _, name := range slices.Sorted(maps.Keys(s.Env)) {
		switch value := s.Env[name]; {
		case !envNameRe.MatchString(name):
			return fmt.Errorf("%w: %q in the restore environment is not a variable name", ErrInvalidSpec, name)
		case name == "PGDATA" || name == "PGCTLTIMEOUT" || strings.HasPrefix(name, "PGB_") || strings.HasPrefix(name, "PGOVERLAY_"):
			return fmt.Errorf("%w: the restore environment sets %s, which pgoverlay sets itself; remove it", ErrInvalidSpec, name)
		case strings.ContainsRune(value, 0):
			return fmt.Errorf("%w: the value of %s in the restore environment contains a NUL byte", ErrInvalidSpec, name)
		case isSecretName(name) && len(value) >= minSecretLen && strings.Contains(s.Command, value):
			return fmt.Errorf("%w: the restore command contains the value of %s; the command is stored and shown, so write $%s there instead", ErrInvalidSpec, name, name)
		}
	}
	for form, re := range givenRes {
		for _, m := range re.FindAllStringSubmatchIndex(s.Command, -1) {
			name := s.Command[m[2]:m[3]]
			value, quoted := literalValue(s.Command[m[1]:])
			switch {
			case value == "" || !isSecretName(name) || choiceRe.MatchString(value):
			case form == 1 && !quoted && value[0] == '-': // the next option
			case form == 2 && !quoted: // not JSON
			case pathRe.MatchString(value) && !secretItselfRe.MatchString(name):
			default:
				return spelledOut(name)
			}
		}
	}
	if urlPasswordRe.MatchString(s.Command) {
		return spelledOut("the password in a URL")
	}
	return nil
}

// literalValue returns the word of a shell command that s starts with, without
// its quotes. It is empty if there is none, or if it is not a literal: a
// $VARIABLE, a command's output, a printf verb, or the second = of a test.
func literalValue(s string) (value string, quoted bool) {
	s = strings.TrimPrefix(s, `\`)
	end := " \t\n;|&()<>\"'\\"
	if s != "" && (s[0] == '"' || s[0] == '\'') {
		s, end, quoted = s[1:], s[:1]+`\`, true
	}
	if i := strings.IndexAny(s, end); i >= 0 {
		s = s[:i]
	}
	if s != "" && strings.ContainsRune("$`%=", rune(s[0])) {
		return "", quoted
	}
	return s, quoted
}

func spelledOut(what string) error {
	return fmt.Errorf("%w: the restore command spells out %s; the command is stored and shown, so put the value in the restore environment (--restore-env-file) and write a $VARIABLE there", ErrInvalidSpec, what)
}

// fetchWALScript stands between Postgres and the restored cluster's
// restore_command while the settle replays the archive. Postgres calls it as
// fetch-wal FILE PATH RESTARTFILE (%f %p %r).
//
// Postgres takes nearly every failure of restore_command as "the archive
// ends here": a network that drops, an expired token or a lost segment in
// the middle of a replay gives a healthy, writable server with older data
// than asked for, and no error. Only an exit status above 125 is fatal to
// it. So when a file is not delivered, the script finds out why:
//
//   - If the segment is in pg_wal (saved from a dead primary, or part of the
//     backup), Postgres will take it from there, and nothing is wrong.
//   - It fetches the last segment that was delivered once more. If that
//     fails too, the archive has stopped answering. (before_start in
//     restoreScript fetches the first segment the backup needs, so there
//     always is one.)
//   - It tries the file itself again, in case the failure was a passing one.
//   - For a WAL segment it looks for a later one: each of the next 32, then
//     in steps that grow by an eighth, up to 65536 further on (about 100
//     fetches). That finds every gap with at least an eighth of its length
//     after it. Archiving can run in parallel, so the missing segment gets
//     more tries before this counts as a gap.
//   - For the history file of a timeline newer than the backup's it looks for
//     the next eight. Postgres looks for timelines one by one and stops at
//     the first that is missing, so with 3 there and 2 lost it would stay on
//     1 and drop everything since the failover. It is no gap if the user
//     chose a timeline ($t/timeline is absent then), or if the file is the
//     backup's own, which Postgres asks for and does without.
//
// An archive that stopped answering, a gap, a look-up that was killed and a
// command that hangs ($PGB_SETTLE_STALL seconds) are errors: exit 200. A hang
// ends with a kill at once, because a command can ignore SIGTERM and timeout
// has no -k in the busybox of Alpine 3.15 and older. Its exit status depends
// on who wrote it (124 or 137), so the clock decides. Otherwise the file is not in the
// archive, which is how every "newest point" restore ends, and the command's
// own exit status is passed on. $t/ended then records that. The search for a
// later segment writes a dot for each fetch, because the settle takes a log
// that stops growing for a replay that stands still.
//
// It runs in the data directory, and that is where its probes go: %p is a
// path in there, which a command may write as "$PGDATA/%p". They have a
// directory of their own because WAL-G keeps files it fetched ahead next to
// the one it was asked for, and would answer from there in an outage. The
// script's state is in its own directory ($t): restore_command (the
// configured command), segments_per_log (how many segments share a log
// number, which depends on the segment size), timeline (the backup's), and
// good (the last segment delivered). fetch-wal --after SEGMENT prints the
// first later segment it finds, for after_recovery.
const fetchWALScript = `t=${0%/*} probe=pg_wal/.pgoverlay/probe
mark=$(printf '\001')
exec 3>&2
run() {
  code=0 from=$(date +%s)
  timeout -s KILL "$PGB_SETTLE_STALL" sh -c "$(sed -e "s/%%/$mark/g" -e "s|%f|$1|g" -e "s|%p|$2|g" -e "s|%r|$restart|g" -e "s/$mark/%/g" "$t/restore_command")" 3>&- || code=$?
  case $code in 124 | 137 | 143)
    if [ $(( $(date +%s) - from )) -ge "$PGB_SETTLE_STALL" ]; then
      echo "pgoverlay: restore_command did not finish within $PGB_SETTLE_STALL seconds for $1" >&3
      exit 200
    fi ;;
  esac
  return "$code"
}
there() {
  got=0
  run "$1" "$probe" >/dev/null 2>&1 || got=$?
  if [ "$got" -gt 125 ]; then
    echo "pgoverlay: restore_command was killed or could not run (exit $got) for $1" >&3
    exit 200
  fi
  if [ ! -s "$probe" ]; then got=1; fi
  if [ -e "$probe" ]; then rm -f "$probe"; fi
  return "$got"
}
is_segment() {
  case $1 in *[!0-9A-F]*) return 1 ;; ????????????????????????) return 0 ;; *) return 1 ;; esac
}
later() {
  read -r per < "$t/segments_per_log"
  low=${1#????????????????} high=${1%????????} timeline=${1%????????????????}
  n=$(( 0x${high#????????} * per + 0x$low ))
  step=1
  while [ "$step" -le 65536 ]; do
    printf '%s' "$sign" >&2
    next=$(printf '%s%08X%08X' "$timeline" $(( (n + step) / per )) $(( (n + step) % per )))
    if there "$next"; then echo "$next"; return 0; fi
    step=$(( step + 1 + (step >= 32) * (step / 8 - 1) ))
  done
  return 1
}
sign=
if [ "$1" = --after ]; then
  restart=$2
  later "$2"
  exit
fi
file=$1 path=$2 restart=$3 status=0
run "$file" "$path" || status=$?
if [ "$status" = 0 ]; then
  if is_segment "$file"; then echo "$file" > "$t/good"; fi
  exit 0
fi
if [ "$status" -gt 125 ] || [ ! -s "$t/good" ]; then exit "$status"; fi
case $file in *.history) ;; *) is_segment "$file" || exit "$status" ;; esac
if [ -s "pg_wal/$file" ]; then exit "$status"; fi
read -r good < "$t/good"
echo "pgoverlay: $file was not delivered (exit $status); checking that the archive still answers" >&2
if ! there "$good"; then
  echo "pgoverlay: the archive stopped answering: restore_command failed for $file, and now fails for $good too, which it delivered before" >&2
  exit 200
fi
if run "$file" "$path" >/dev/null 2>&1; then
  if is_segment "$file"; then echo "$file" > "$t/good"; fi
  exit 0
fi
if ! is_segment "$file"; then
  if [ ! -s "$t/timeline" ]; then exit "$status"; fi
  read -r own < "$t/timeline"
  n=$(( 0x${file%.history} ))
  if [ "$n" -le "$(( 0x$own ))" ]; then exit "$status"; fi
  for ahead in 1 2 3 4 5 6 7 8; do
    next=$(printf '%08X.history' $(( n + ahead )))
    if there "$next"; then
      echo "pgoverlay: the archive has a gap: $file is missing, but $next is there, and postgres would stay on an older timeline: put the file back, or choose a timeline (recovery_target_timeline)" >&2
      exit 200
    fi
  done
  exit "$status"
fi
looked=0 sign=.
next=$(later "$file") || looked=$?
echo >&2
if [ "$looked" -gt 1 ]; then exit "$looked"; fi
if [ "$looked" = 0 ]; then
  for try in 1 2 3 4 5 6 7 8 9 10; do
    sleep 3
    if run "$file" "$path" >/dev/null 2>&1; then echo "$file" > "$t/good"; exit 0; fi
  done
  echo "pgoverlay: the archive has a gap: $file is missing, but $next is there" >&2
  exit 200
fi
: > "$t/ended"
exit "$status"
`

// recoverySettings are the settings that make a server follow or recover
// from another one, as an extended regular expression.
const recoverySettings = `primary_conninfo|primary_slot_name|restore_command|archive_cleanup_command|recovery_end_command|recovery_min_apply_delay|promote_trigger_file|recovery_target[a-z_]*`

// restoreScript runs (sh -c, in the source's image, as postgres) with the
// data directory to make ($1), the restore command ($2) and fetchWALScript
// ($3). It restores the backup, replays its archive and settles the result
// in this one helper: what the command leaves outside the data directory (a
// key file, a config in /tmp) is still there while Postgres replays, and the
// repository's credentials exist in no other container.
//
// The command runs under sh -e: with several lines, one that fails must not
// be hidden by the next. After it the script checks what no later step could
// repair: that there is a data directory of the image's major version, and
// that no symbolic link leads out of it, since what is behind one (a
// tablespace, a pg_wal elsewhere) stays in this container and is gone with
// it. standby.signal, which would wait for new WAL for ever, becomes
// recovery.signal, or nothing if there is no restore_command: a copied
// standby then has the WAL it needs in pg_wal.
//
// Then settleSteps run with three hooks:
//
//   - before_start puts fetchWALScript in front of the restore_command and
//     fetches the first segment the backup needs, so an archive that cannot
//     be reached, or no longer holds it, is reported as that. Without
//     recovery.signal there is no archive to replay and the backup's own
//     WAL is all there is. A recovery target that nothing in the command or
//     its environment speaks of is refused: a server that was once restored
//     to a point in time keeps the setting, and so does its backup.
//   - after_recovery checks that the replay did not end inside a segment
//     Postgres could not read while later ones exist (the one early end
//     fetchWALScript does not see), and that the role and the database
//     branches are served as are in the backup. It reads the commit time of
//     the last replayed transaction.
//   - after_stop removes the recovery and archive settings from the config
//     files, whole lines, commented ones too (a source's primary_conninfo
//     or archive_command can carry a password, and pgBackRest comments out
//     what it replaces), and sets archive_mode off. Branches are started
//     with archive_mode off as well; this is for whoever starts the seed's
//     files in some other way. It removes what was fetched ahead or as a
//     probe, more than once if a WAL-G in the background is still at it.
//     Last, no file on the volume outside the relation and WAL directories
//     may hold a secret of the restore environment
//     ($PGB_SECRET_NAMES names the variables). Of a key with several lines
//     any one counts, except the "-----BEGIN" that all keys share and lines
//     too short to be told from other text: an empty one is in every file.
const restoreScript = settlePrelude + `fail() {
  echo "$*" >&2
  exit 1
}
remove() {
  for try in 1 2 3 4 5 6 7 8 9 10; do
    if rm -rf "$1" 2>/dev/null && [ ! -e "$1" ]; then return 0; fi
    sleep 1
  done
  fail "cannot remove ${1#"$d"/} from the restored data directory"
}
outside_tablespace() {
  link=$(find "$d/pg_tblspc" -type l | head -n 1)
  if [ -n "$link" ]; then readlink "$link"; fi
}
asked_for() {
  if [ -n "${PGB_TARGET_NAMED:-}" ]; then return 0; fi
  if [ "$1" = recovery_target_timeline ]; then return 1; fi
  case "$restore" in *"$2"*) return 0 ;; esac
  env | grep -qF -e "$2"
}
before_start() {
  if [ ! -e "$d/recovery.signal" ]; then return 0; fi
  if ! postgres -C restore_command $o > "$t/restore_command" 2> "$t/config.err"; then
    fail "postgres cannot read the restored configuration: $(tail -n 3 "$t/config.err")"
  fi
  if [ -z "$(cat "$t/restore_command")" ]; then
    if [ -n "$standby" ]; then rm -f "$d/recovery.signal"; return 0; fi
    fail "the restored data directory has recovery.signal but no restore_command, so there is no archive to replay: have the restore command write one to \$PGDATA/postgresql.auto.conf"
  fi
  segment=$(pg_field "$d" "Bytes per WAL segment")
  case $segment in '' | 0 | *[!0-9]*) fail "pg_controldata cannot read the restored data directory" ;; esac
  echo $(( 4294967296 / segment )) > "$t/segments_per_log"
  first=
  if [ -f "$d/backup_label" ]; then
    first=$(sed -n 's/^START WAL LOCATION: .*(file \([0-9A-F]*\)).*/\1/p' "$d/backup_label")
  fi
  if [ -z "$first" ]; then first=$(pg_field "$d" "Latest checkpoint's REDO WAL file"); fi
  echo "${first%????????????????}" > "$t/timeline"
  for name in recovery_target_timeline recovery_target recovery_target_name recovery_target_time recovery_target_xid recovery_target_lsn; do
    value=$(postgres -C "$name" $o 2>/dev/null) || value=
    case $name:$value in *: | recovery_target_timeline:latest) continue ;; esac
    if [ "$name" = recovery_target_timeline ]; then
      rm -f "$t/timeline"
      if [ "$value" = current ]; then continue; fi
    fi
    if ! asked_for "$name" "$value"; then
      fail "the restored configuration sets $name to $value, which the restore command does not ask for: it was left over in the backup, and replay would stop there. Have the command reset it (echo \"$name = ''\" >> \$PGDATA/postgresql.auto.conf), or name the target in the command, if only in a comment"
    fi
    target="$name $value"
  done
  mkdir -p "$d/pg_wal/.pgoverlay"
  printf '%s' "$fetch_wal" > "$t/fetch-wal"
  status=0
  (cd "$d" && sh "$t/fetch-wal" "$first" pg_wal/.pgoverlay/probe "$first") || status=$?
  rm -f "$d/pg_wal/.pgoverlay/probe"
  if [ "$status" -ne 0 ]; then
    fail "the archive did not deliver $first, the first WAL segment the backup needs (restore_command exited $status): the archive cannot be reached, or no longer holds it"
  fi
  o="$o -c 'restore_command=sh $t/fetch-wal \"%f\" \"%p\" \"%r\"'"
}
after_recovery() {
  tablespace=$(outside_tablespace)
  if [ -n "$tablespace" ]; then
    fail "a tablespace outside the data directory ($tablespace) was created after the backup, and a seed cannot hold it: choose a time before that, or move its tables to pg_default on the source and take a new backup"
  fi
  if [ -s "$t/good" ] && [ ! -e "$t/ended" ] && ! grep -q 'recovery stopping' "$log"; then
    good=$(cat "$t/good")
    status=0
    next=$(cd "$d" && sh "$t/fetch-wal" --after "$good") || status=$?
    if [ "$status" -gt 1 ]; then fail "replay ended in $good, and whether the archive goes on could not be found out"; fi
    if [ "$status" = 0 ]; then
      logtail
      fail "replay ended in $good or right after it, where postgres could not read on, but the archive goes on ($next is there)"
    fi
  fi
  if ! err=$(psql -X -A -t -U "$PGB_USER" -d "$PGB_DATABASE" -c 'SELECT 1' 2>&1 >/dev/null); then
    fail "branches connect as role $PGB_USER to database $PGB_DATABASE, which the restored backup refuses (set --user and --database to ones it has): $err"
  fi
  restored=$(psql -X -A -t -U "$PGB_USER" -d "$PGB_DATABASE" -c "SELECT to_char(pg_last_xact_replay_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"')")
}
after_stop() {
  settings='^[[:space:]]*#?[[:space:]]*(` + recoverySettings + `|archive_mode|archive_command|archive_library|archive_timeout)([[:space:]]|=|$)'
  for c in postgresql.auto.conf postgresql.conf; do
    if [ ! -f "$d/$c" ]; then continue; fi
    LC_ALL=C grep -Eiv "$settings" "$d/$c" > "$t/conf" || [ $? -eq 1 ]
    cat "$t/conf" > "$d/$c"
  done
  echo 'archive_mode = off' >> "$d/postgresql.auto.conf"
  remove "$d/pg_wal/.wal-g"
  remove "$d/pg_wal/.pgoverlay"
  for name in ${PGB_SECRET_NAMES:-}; do
    eval "printf '%s\n' \"\$$name\"" | sed -e '/^-----/d' -e '/^.\{0,5\}$/d' > "$t/secret"
    found=$(find "${d%/*}" \( -path "$d/base" -o -path "$d/global" -o -path "$d/pg_wal" -o -path "$d/pg_tblspc" \) -prune -o \
      -type f -size -2048 -exec env LC_ALL=C grep -lF -f "$t/secret" {} + 2>/dev/null | head -n 1) || found=
    rm -f "$t/secret"
    if [ -n "$found" ]; then
      case $found in "$d"/*) found=${found#"$d"/} ;; *) found=..${found#"${d%/*}"} ;; esac
      fail "the value of $name is in $found of the restored data directory, and would be in every branch: have the restore command write the variable's name there, or keep the file in /tmp"
    fi
  done
  echo "pgoverlay-recovery-target=$target"
  echo "pgoverlay-restored-to=$restored"
}
d=$1 restore=$2 fetch_wal=$3
umask 077
export PGDATA="$d"
if [ -e "$d" ]; then fail "the seed's volume already holds a data directory, from a seed that was interrupted or is still running; it is removed now, so try again"; fi
mkdir "$d"
status=0
(cd / && exec sh -ec "$restore") </dev/null || status=$?
if [ "$status" -ne 0 ]; then fail "the restore command failed (exit $status)"; fi
if [ ! -s "$d/PG_VERSION" ]; then
  fail "the restore command succeeded but left no PostgreSQL data directory in \$PGDATA ($d has no PG_VERSION)"
fi
chmod 0700 "$d"
have=$(cat "$d/PG_VERSION") image=$(postgres -V)
echo
echo "pgoverlay-data-version=$have"
echo "pgoverlay-server-version=$image"
runs=$(echo "$image" | sed -n 's/.*(PostgreSQL) \([0-9]*\).*/\1/p')
if [ "$have" != "$runs" ]; then fail "the backup is of PostgreSQL $have, but the image runs PostgreSQL ${runs:-of an unknown version}"; fi
tablespace=$(outside_tablespace)
if [ -z "$tablespace" ] && [ -s "$d/tablespace_map" ]; then
  tablespace=$(sed -n '1s/^[0-9]* //p' "$d/tablespace_map")
fi
if [ -n "$tablespace" ]; then
  fail "the backup has a tablespace outside the data directory ($tablespace), which a seed cannot hold: move its tables to pg_default on the source and take a new backup"
fi
link=$(find "$d" -type l | head -n 1)
if [ -n "$link" ]; then
  fail "the restored data directory has a symbolic link (${link#"$d"/} to $(readlink "$link")), and what it points to would be lost: have the restore command put the files themselves there"
fi
target= standby=
if [ -e "$d/standby.signal" ]; then
  standby=1
  rm -f "$d/standby.signal"
  : > "$d/recovery.signal"
fi
` + settleSteps

// redactedError is an error whose text had secrets replaced. The original
// stays reachable for errors.Is and errors.As, but not through Unwrap,
// which would hand out its text.
type redactedError struct {
	msg   string
	cause error
}

func (e redactedError) Error() string        { return e.msg }
func (e redactedError) Is(target error) bool { return errors.Is(e.cause, target) }
func (e redactedError) As(target any) bool   { return errors.As(e.cause, target) }

// redact replaces every value of the restore environment in text by
// [NAME]. A restore tool may well quote its own options in an error.
func (s SeedRestoreSpec) redact(text string) string {
	type pair struct{ value, name string }
	var pairs []pair
	for name, value := range s.Env {
		// a value of several lines (a key file) may be quoted in part
		for _, v := range append(strings.Split(value, "\n"), value) {
			if v = strings.TrimSpace(v); len(v) >= minSecretLen {
				pairs = append(pairs, pair{v, name})
			}
		}
	}
	// longest first: one value can contain another
	slices.SortFunc(pairs, func(a, b pair) int {
		if len(a.value) != len(b.value) {
			return len(b.value) - len(a.value)
		}
		return strings.Compare(a.value+a.name, b.value+b.name)
	})
	for _, p := range pairs {
		text = strings.ReplaceAll(text, p.value, "["+p.name+"]")
	}
	return text
}

// helperEnv is the restore helper's environment: the user's, then what the
// script needs.
func (s SeedRestoreSpec) helperEnv(mode SettleMode) []string {
	var env, secrets []string
	for _, name := range slices.Sorted(maps.Keys(s.Env)) {
		env = append(env, name+"="+s.Env[name])
		if isSecretName(name) && len(s.Env[name]) >= minSecretLen {
			secrets = append(secrets, name)
		}
	}
	database := s.Database
	if database == "" {
		database = "postgres"
	}
	named := ""
	if targetRe.MatchString(s.Command) || targetRe.MatchString(strings.Join(env, "\n")) {
		named = "1"
	}
	return append(env,
		"PGB_TARGET_NAMED="+named,
		"PGB_SECRET_NAMES="+strings.Join(secrets, " "),
		"PGB_USER="+s.User,
		"PGB_DATABASE="+database,
		"PGB_SETTLE="+string(mode),
		"PGB_SETTLE_STALL="+strconv.Itoa(settleStallSeconds),
		"PGCTLTIMEOUT="+strconv.Itoa(settleWaitSeconds),
	)
}

// SeedRestore restores a backup into the seed volume, replays its archived
// WAL, and settles the result. It returns the commit time of the last
// replayed transaction (RFC 3339, UTC), or "" when none was replayed after
// the backup.
func SeedRestore(ctx context.Context, d runtime.Driver, s SeedRestoreSpec) (recoveredTo string, err error) {
	if err := s.Validate(); err != nil {
		return "", err
	}
	mode, err := ParseSettleMode(string(s.Settle))
	if err != nil {
		return "", err
	}
	if err := prepareSeedVolume(ctx, d, s.SeedSpec); err != nil {
		return "", err
	}
	slog.Info("seed: restoring a backup", "image", s.Image, "command", s.Command, "settle", mode)
	start := time.Now()
	out, err := d.RunHelper(ctx, runtime.HelperSpec{
		Image:   s.Image,
		User:    s.helperUser(),
		Cmd:     []string{"sh", "-c", restoreScript, "pgoverlay-seed-restore", "/seed/data", s.Command, fetchWALScript},
		Env:     s.helperEnv(mode),
		Mounts:  []runtime.Mount{{Kind: s.MountKind, Volume: s.Volume, Target: "/seed"}},
		Network: s.Network,
	})
	if err != nil {
		// the script reports both versions before it compares them
		if c := parseSeededCluster(err.Error()); c.dataMajor != "" && c.serverMajor != "" && c.dataMajor != c.serverMajor {
			return "", fmt.Errorf("%w: the backup is of PostgreSQL %s but the image %s runs PostgreSQL %s",
				ErrVersionMismatch, c.dataMajor, s.Image, c.serverMajor)
		}
		hint := ""
		if len(s.Env) == 0 {
			hint = " (no restore environment was given; pass --restore-env-file if the repository needs credentials)"
		}
		return "", seedError{redactedError{
			msg:   s.redact(fmt.Sprintf("restore the backup%s: %v", hint, err)),
			cause: err,
		}}
	}
	reported, target := false, ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "pgoverlay-restored-to="); ok {
			recoveredTo, reported = v, true
		}
		if v, ok := strings.CutPrefix(line, "pgoverlay-recovery-target="); ok {
			target = v
		}
	}
	if !reported {
		slog.Warn("seed: the backup is restored and settled, but the helper's report could not be read, so the time it was recovered to is not known", "output", s.redact(out))
	}
	parseSettleReport(out).log("source", "backup", "recovery_target", target, "restored_to", recoveredTo, "took", time.Since(start).Round(time.Millisecond))
	return recoveredTo, nil
}
