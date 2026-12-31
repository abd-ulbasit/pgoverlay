package pgctl

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// walArchive is a directory of WAL files and the temporary directory
// fetchWALScript keeps its state in, set up as before_start does it.
type walArchive struct {
	dir, state, data string
	stall            int // seconds until restore_command counts as hanging
}

func newWALArchive(t *testing.T, command string, segmentsPerLog int, files ...string) walArchive {
	t.Helper()
	// long, so that a busy machine is not taken for a hang
	a := walArchive{dir: t.TempDir(), state: t.TempDir(), data: t.TempDir(), stall: 60}
	if err := os.MkdirAll(filepath.Join(a.data, "pg_wal", ".pgoverlay"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		a.put(t, f)
	}
	for name, body := range map[string]string{
		"fetch-wal":        fetchWALScript,
		"restore_command":  strings.ReplaceAll(command, "ARCHIVE", a.dir) + "\n",
		"segments_per_log": fmt.Sprintln(segmentsPerLog),
	} {
		if err := os.WriteFile(filepath.Join(a.state, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	addTimeoutStub(t, a.state)
	// the retries for a gap wait a few seconds each
	if err := os.WriteFile(filepath.Join(a.state, "sleep"), []byte("#!/bin/sh\necho x >> \"${0%/*}/slept\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return a
}

func (a walArchive) put(t *testing.T, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(a.dir, name), []byte("wal "+name), 0o600); err != nil {
		t.Fatal(err)
	}
}

// run calls the script the way Postgres does, from the data directory.
func (a walArchive) run(t *testing.T, args ...string) (exit int, out string) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{filepath.Join(a.state, "fetch-wal")}, args...)...)
	cmd.Dir = a.data
	cmd.Env = append(os.Environ(), "PGDATA="+a.data, fmt.Sprintf("PGB_SETTLE_STALL=%d", a.stall), "PATH="+a.state+string(os.PathListSeparator)+os.Getenv("PATH"))
	// some timeouts kill only the shell; what it started keeps the pipe open
	cmd.WaitDelay = time.Second
	b, err := cmd.CombinedOutput()
	if err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), string(b)
}

// deliver runs the script for a segment that is in the archive. Without a
// delivery the script passes every later failure on as it is.
func (a walArchive) deliver(t *testing.T, file, path string) {
	t.Helper()
	if exit, out := a.run(t, file, path, seg(1)); exit != 0 {
		t.Fatalf("%s was not delivered: exit %d: %s", file, exit, out)
	}
}

func (a walArchive) has(name string) bool {
	_, err := os.Stat(filepath.Join(a.state, name))
	return err == nil
}

const cpCommand = `cp "ARCHIVE/%f" "%p"`

func seg(n int) string { return fmt.Sprintf("00000001%016X", n) }

func TestFetchWALDelivers(t *testing.T) {
	t.Parallel()
	// %% is a percent sign, %r the restart file, %p stays relative
	a := newWALArchive(t, `test 5%% = 5% && test %r = R && cp "ARCHIVE/%f" "%p"`, 256, seg(1))
	if exit, out := a.run(t, seg(1), "RECOVERYXLOG", "R"); exit != 0 || out != "" {
		t.Fatalf("exit %d: %s", exit, out)
	}
	if b, err := os.ReadFile(filepath.Join(a.data, "RECOVERYXLOG")); err != nil || string(b) != "wal "+seg(1) {
		t.Fatalf("delivered %q, %v", b, err)
	}
	if b, _ := os.ReadFile(filepath.Join(a.state, "good")); string(b) != seg(1)+"\n" {
		t.Fatalf("good = %q", b)
	}
}

// Before anything was delivered there is nothing to compare a failure with:
// the caller (before_start) reports it.
func TestFetchWALFirstFailurePassesThrough(t *testing.T) {
	t.Parallel()
	a := newWALArchive(t, "exit 7", 256)
	if exit, out := a.run(t, seg(1), "x", seg(1)); exit != 7 || out != "" {
		t.Fatalf("exit %d, output %q; want the command's own 7", exit, out)
	}
}

func TestFetchWALEndOfArchive(t *testing.T) {
	t.Parallel()
	a := newWALArchive(t, cpCommand, 256, seg(1), seg(2))
	a.deliver(t, seg(2), "x")
	exit, out := a.run(t, seg(3), "x", seg(1))
	if exit != 1 || strings.Contains(out, "gap") || strings.Contains(out, "stopped") {
		t.Fatalf("exit %d: %s", exit, out)
	}
	if !a.has("ended") {
		t.Fatal("the end of the archive is not recorded")
	}
	if left, _ := os.ReadDir(filepath.Join(a.data, "pg_wal", ".pgoverlay")); len(left) > 0 {
		t.Fatalf("a probe was left behind: %v", left)
	}
}

// %p is relative to the data directory, and a command may well rely on that.
func TestFetchWALCommandWithDataDirectory(t *testing.T) {
	t.Parallel()
	a := newWALArchive(t, `cp "ARCHIVE/%f" "$PGDATA/%p"`, 256, seg(1), seg(3))
	a.deliver(t, seg(1), "x")
	if exit, out := a.run(t, seg(2), "x", seg(1)); exit != 200 || !strings.Contains(out, "gap") {
		t.Errorf("gap: exit %d: %s", exit, out)
	}
	a.deliver(t, seg(3), "x")
	if exit, out := a.run(t, seg(4), "x", seg(1)); exit != 1 {
		t.Errorf("end of the archive: exit %d: %s", exit, out)
	}
}

// A segment that never reached the archive may be in pg_wal (saved from a
// dead primary, or part of the backup). Postgres looks there next.
func TestFetchWALSegmentInDataDirectory(t *testing.T) {
	t.Parallel()
	a := newWALArchive(t, cpCommand, 256, seg(2), seg(4))
	a.deliver(t, seg(2), "x")
	if err := os.WriteFile(filepath.Join(a.data, "pg_wal", seg(3)), []byte("wal"), 0o600); err != nil {
		t.Fatal(err)
	}
	if exit, out := a.run(t, seg(3), "x", seg(1)); exit != 1 || out != "" && strings.Contains(out, "gap") {
		t.Errorf("exit %d: %s", exit, out)
	}
	if a.has("ended") {
		t.Error("recorded as the end of the archive")
	}
}

func TestFetchWALGap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		perLog         int
		missing, there string
		wantGap        bool
	}{
		{"one segment", 256, seg(3), seg(4), true},
		{"two segments", 256, seg(3), seg(5), true},
		{"three segments", 256, seg(3), seg(6), true},
		{"thirty-two segments", 256, seg(3), seg(35), true},
		{"across a log number", 256, "0000000100000000000000FF", "000000010000000100000000", true},
		{"1 GB segments", 4, "000000010000000A00000003", "000000010000000B00000000", true},
		{"1 MB segments", 4096, "000000010000000000000FFF", "000000010000000100000000", true},
		{"another timeline is no gap", 256, seg(3), "000000020000000000000004", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newWALArchive(t, cpCommand, tc.perLog, seg(2), tc.there)
			a.deliver(t, seg(2), "x")
			exit, out := a.run(t, tc.missing, "x", seg(1))
			want := "pgoverlay: the archive has a gap: " + tc.missing + " is missing, but " + tc.there + " is there\n"
			if gap := exit == 200 && strings.HasSuffix(out, want); gap != tc.wantGap {
				t.Fatalf("exit %d: %s", exit, out)
			}
			if a.has("ended") == tc.wantGap {
				t.Fatalf("ended recorded = %v", a.has("ended"))
			}
		})
	}
}

// A long gap is found unless what follows it is shorter than an eighth of it.
func TestFetchWALLongGap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ missing, tail int }{{33, 5}, {40, 6}, {65, 9}, {257, 33}, {3000, 375}} {
		t.Run(fmt.Sprintf("%d then %d", tc.missing, tc.tail), func(t *testing.T) {
			t.Parallel()
			// the archive is a rule here, not files: segments 2 and
			// first … first+tail-1 exist
			first := 3 + tc.missing
			a := newWALArchive(t, fmt.Sprintf(
				`f=%%f; n=$(( 0x${f#????????????????} + 256 * 0x$(expr $f : '........\(........\)') )); if [ $n = 2 ] || { [ $n -ge %d ] && [ $n -lt %d ]; }; then echo wal > "%%p"; else exit 1; fi`,
				first, first+tc.tail), 256)
			a.deliver(t, seg(2), "x")
			if exit, out := a.run(t, seg(3), "x", seg(1)); exit != 200 || !strings.Contains(out, "the archive has a gap: "+seg(3)+" is missing") {
				t.Fatalf("exit %d: %s", exit, out)
			}
		})
	}
}

// Postgres looks for timelines one number at a time and stops at the first
// that is missing. A later one means that it would restore the wrong one.
func TestFetchWALTimelineGap(t *testing.T) {
	t.Parallel()
	const own, next, after = "00000002.history", "00000003.history", "00000004.history"
	for _, tc := range []struct {
		name, timeline, file string
		archive              []string
		wantGap              bool
	}{
		{"a timeline is missing", "00000002", next, []string{after}, true},
		{"several are missing", "00000002", next, []string{"0000000A.history"}, true},
		{"no newer timeline", "00000002", next, []string{own}, false},
		// Postgres also asks for the backup's own, and does without it
		{"the backup's own", "00000002", own, []string{next, after}, false},
		{"the user chose a timeline", "", next, []string{after}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newWALArchive(t, cpCommand, 256, append(tc.archive, seg(1))...)
			if tc.timeline != "" {
				if err := os.WriteFile(filepath.Join(a.state, "timeline"), []byte(tc.timeline+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			a.deliver(t, seg(1), "x")
			exit, out := a.run(t, tc.file, "x", seg(1))
			if gap := exit == 200 && strings.Contains(out, "the archive has a gap: "+tc.file+" is missing, but "+tc.archive[len(tc.archive)-1]+" is there"); gap != tc.wantGap {
				t.Fatalf("exit %d: %s", exit, out)
			}
			if !tc.wantGap && exit != 1 {
				t.Fatalf("exit %d: %s", exit, out)
			}
		})
	}
}

// With parallel archiving a segment can arrive after the one that follows it.
func TestFetchWALGapThatCloses(t *testing.T) {
	t.Parallel()
	a := newWALArchive(t, cpCommand, 256, seg(2), seg(4))
	a.deliver(t, seg(2), "x")
	late := filepath.Join(a.dir, seg(3))
	script := "#!/bin/sh\necho late > " + late + "\n"
	if err := os.WriteFile(filepath.Join(a.state, "sleep"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if exit, out := a.run(t, seg(3), "x", seg(1)); exit != 0 {
		t.Fatalf("exit %d: %s", exit, out)
	}
	if b, _ := os.ReadFile(filepath.Join(a.state, "good")); string(b) != seg(3)+"\n" {
		t.Fatalf("good = %q", b)
	}
}

func TestFetchWALOutage(t *testing.T) {
	t.Parallel()
	a := newWALArchive(t, `test ! -e ARCHIVE/down || { echo "no route to host" >&2; exit 9; }; `+cpCommand, 256, seg(1), seg(2))
	a.deliver(t, seg(1), "x")
	a.put(t, "down")
	for _, file := range []string{seg(2), "00000002.history"} {
		exit, out := a.run(t, file, "x", seg(1))
		if exit != 200 || !strings.Contains(out, "no route to host") ||
			!strings.Contains(out, "the archive stopped answering: restore_command failed for "+file+", and now fails for "+seg(1)+" too") {
			t.Errorf("%s: exit %d: %s", file, exit, out)
		}
	}
	if a.has("ended") {
		t.Error("an outage was recorded as the end of the archive")
	}
}

// One failed request is not an outage and not the end of the archive.
func TestFetchWALPassingFailure(t *testing.T) {
	t.Parallel()
	a := newWALArchive(t, `if [ -e ARCHIVE/flaky ]; then rm ARCHIVE/flaky; exit 9; fi; `+cpCommand, 256, seg(1), seg(2))
	a.deliver(t, seg(1), "x")
	a.put(t, "flaky")
	if exit, out := a.run(t, seg(2), "x", seg(1)); exit != 0 {
		t.Fatalf("exit %d: %s", exit, out)
	}
}

func TestFetchWALPassesOtherStatusesOn(t *testing.T) {
	t.Parallel()
	a := newWALArchive(t, `case %f in *2) exit 127 ;; *3) exit 1 ;; *) cp "ARCHIVE/%f" "%p" ;; esac`, 256, seg(1))
	a.deliver(t, seg(1), "x")
	// "command not found" is fatal to Postgres as it is
	if exit, _ := a.run(t, seg(2), "x", seg(1)); exit != 127 {
		t.Errorf("exit %d, want 127", exit)
	}
	// a history file that is not there is normal, and says nothing about WAL
	if exit, _ := a.run(t, "00000003.history", "x", seg(1)); exit != 1 || a.has("ended") {
		t.Errorf("history: exit %d, ended %v", exit, a.has("ended"))
	}
}

func TestFetchWALAfter(t *testing.T) {
	t.Parallel()
	a := newWALArchive(t, cpCommand, 256, seg(1), seg(3))
	if exit, out := a.run(t, "--after", seg(1)); exit != 0 || out != seg(3)+"\n" {
		t.Errorf("after 1: exit %d, %q", exit, out)
	}
	if exit, out := a.run(t, "--after", seg(3)); exit == 0 || out != "" {
		t.Errorf("after 3: exit %d, %q", exit, out)
	}
}

// WAL-G keeps what it fetches ahead next to the file it was asked for, and
// answers from there first. That must not pass for an archive that answers.
func TestFetchWALOutageBehindACache(t *testing.T) {
	t.Parallel()
	const command = `cache=$(dirname "%p")/cache; if [ -e "$cache/%f" ]; then cp "$cache/%f" "%p"; exit; fi
test ! -e ARCHIVE/down || exit 9
cp "ARCHIVE/%f" "%p" && mkdir -p "$cache" && cp "ARCHIVE/%f" "$cache/"`
	a := newWALArchive(t, command, 256, seg(1), seg(2))
	a.deliver(t, seg(1), "pg_wal/RECOVERYXLOG")
	a.put(t, "down")
	if exit, out := a.run(t, seg(2), "pg_wal/RECOVERYXLOG", seg(1)); exit != 200 || !strings.Contains(out, "stopped answering") {
		t.Fatalf("exit %d: %s", exit, out)
	}
}

// A command that hangs is no end of the archive either, and no reason to
// wait for ever: not for the first segment, and not for one that is only
// asked for to find out why another is missing.
func TestFetchWALHangs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, hangs, how string
		args             []string
	}{
		{"the first segment", seg(1), `perl -e "sleep 60"`, []string{seg(1), "x", seg(1)}},
		{"a history file", "00000002.history", `perl -e "sleep 60"`, []string{"00000002.history", "x", seg(1)}},
		{"a later segment", seg(4), `perl -e "sleep 60"`, []string{seg(3), "x", seg(1)}},
		{"after the replay", seg(3), `perl -e "sleep 60"`, []string{"--after", seg(2)}},
		{"deaf to SIGTERM", seg(3), `trap "" TERM; perl -e "sleep 60"`, []string{seg(3), "x", seg(1)}},
		{"at the second try", seg(3), `if [ -e tried ]; then perl -e "sleep 60"; fi; : > tried`, []string{seg(3), "x", seg(1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newWALArchive(t, `case %f in `+tc.hangs+`) `+tc.how+` ;; esac; `+cpCommand, 256, seg(1), seg(2))
			if tc.args[0] != seg(1) {
				a.deliver(t, seg(2), "x")
			}
			a.stall = 5
			start := time.Now()
			exit, out := a.run(t, tc.args...)
			if took := time.Since(start); took > 40*time.Second {
				t.Errorf("took %s: the command ran to its end", took)
			}
			if want := "restore_command did not finish within 5 seconds for " + tc.hangs; exit != 200 || !strings.Contains(out, want) {
				t.Errorf("exit %d, want 200 and %q:\n%s", exit, want, out)
			}
		})
	}
}

// A look-up that the kernel killed says nothing about the archive. Taking it
// for "not there" could hide a gap.
func TestFetchWALKilledLookUp(t *testing.T) {
	t.Parallel()
	a := newWALArchive(t, `case %f in `+seg(4)+`) kill -9 $$ ;; esac; `+cpCommand, 256, seg(1), seg(2), seg(4))
	a.deliver(t, seg(2), "x")
	if exit, out := a.run(t, seg(3), "x", seg(1)); exit != 200 || !strings.Contains(out, "was killed or could not run (exit 137) for "+seg(4)) {
		t.Errorf("exit %d:\n%s", exit, out)
	}
}

// The settle takes a log that does not grow for a replay that stands still,
// and with a slow tool the search for a later segment takes minutes.
func TestFetchWALSearchShowsProgress(t *testing.T) {
	t.Parallel()
	a := newWALArchive(t, cpCommand, 256, seg(1))
	a.deliver(t, seg(1), "x")
	if _, out := a.run(t, seg(2), "x", seg(1)); strings.Count(out, ".") < 90 {
		t.Errorf("fewer than 90 signs of life in about 100 fetches:\n%s", out)
	}
	if _, out := a.run(t, "--after", seg(1)); out != "" {
		t.Errorf("a check after the replay is noisy: %q", out)
	}
}
