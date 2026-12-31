package pgctl

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/abd-ulbasit/pgoverlay/internal/runtime"
)

func validRestore() SeedRestoreSpec {
	return SeedRestoreSpec{
		SeedSpec: SeedSpec{Image: "pg17-pgbackrest", Volume: "v", User: "app", Network: "net", Owner: "70:70"},
		Command:  `pgbackrest restore --stanza=prod --repo1-s3-key-secret="$REPO_SECRET"`,
		Env:      map[string]string{"REPO_SECRET": "hunter2hunter2", "REPO_REGION": "us-east-1"},
	}
}

func TestSeedRestoreSpecValidate(t *testing.T) {
	if err := validRestore().Validate(); err != nil {
		t.Fatalf("valid spec refused: %v", err)
	}
	for _, tc := range []struct {
		name   string
		change func(*SeedRestoreSpec)
		want   string
	}{
		{"settle off", func(s *SeedRestoreSpec) { s.Settle = SettleOff }, "every branch would have to replay the archive itself"},
		{"settle nonsense", func(s *SeedRestoreSpec) { s.Settle = "maybe" }, "maybe"},
		{"no command", func(s *SeedRestoreSpec) { s.Command = " \n" }, "the restore command is empty"},
		{"no user", func(s *SeedRestoreSpec) { s.User = "" }, "the user branches connect as is empty"},
		{"bad owner", func(s *SeedRestoreSpec) { s.Owner = "postgres" }, "owner"},
		{"bad name", func(s *SeedRestoreSpec) { s.Env["A-B"] = "x" }, `"A-B" in the restore environment is not a variable name`},
		{"PGDATA", func(s *SeedRestoreSpec) { s.Env["PGDATA"] = "/x" }, "sets PGDATA, which pgoverlay sets itself"},
		{"reserved prefix", func(s *SeedRestoreSpec) { s.Env["PGB_USER"] = "x" }, "sets PGB_USER"},
		{"NUL", func(s *SeedRestoreSpec) { s.Env["A"] = "x\x00y" }, "the value of A in the restore environment contains a NUL byte"},
		{"the value in the command", func(s *SeedRestoreSpec) { s.Command = "restore hunter2hunter2" },
			"the restore command contains the value of REPO_SECRET"},
		{"a secret option", func(s *SeedRestoreSpec) { s.Command = "pgbackrest --repo1-s3-key-secret=abc restore" },
			"the restore command spells out repo1-s3-key-secret"},
		{"a secret variable", func(s *SeedRestoreSpec) { s.Command = `AWS_SECRET_ACCESS_KEY="abc" wal-g backup-fetch $PGDATA LATEST` },
			"the restore command spells out AWS_SECRET_ACCESS_KEY"},
		{"a key", func(s *SeedRestoreSpec) { s.Command = "WALG_LIBSODIUM_KEY=abc wal-g backup-fetch $PGDATA LATEST" },
			"the restore command spells out WALG_LIBSODIUM_KEY"},
		{"an option and a space", func(s *SeedRestoreSpec) { s.Command = "pgbackrest --repo1-s3-key-secret abc restore" },
			"the restore command spells out repo1-s3-key-secret"},
		{"a value with a slash", func(s *SeedRestoreSpec) { s.Command = "pgbackrest --repo1-s3-key-secret=/a+b/c= restore" },
			"the restore command spells out repo1-s3-key-secret"},
		{"a value like a path", func(s *SeedRestoreSpec) {
			s.Command = "AWS_SECRET_ACCESS_KEY=/Kx9v/Zq wal-g backup-fetch $PGDATA LATEST"
		},
			"the restore command spells out AWS_SECRET_ACCESS_KEY"},
		{"a value that starts like a choice", func(s *SeedRestoreSpec) { s.Command = "tool --password 'on&Xk9 z' restore" },
			"the restore command spells out password"},
		{"no space", func(s *SeedRestoreSpec) { s.Command = "export TOOL_TOKEN=abc;tool restore" },
			"the restore command spells out TOOL_TOKEN"},
		{"after harmless ones", func(s *SeedRestoreSpec) {
			s.Command = "pgbackrest --repo1-gcs-key=/k.json --repo2-azure-key=abc restore"
		}, "the restore command spells out repo2-azure-key"},
		{"a line of a config file", func(s *SeedRestoreSpec) { s.Command = `printf "repo1-s3-key-secret = abc\n" > /tmp/p.conf` },
			"the restore command spells out repo1-s3-key-secret"},
		{"JSON", func(s *SeedRestoreSpec) { s.Command = `echo '{"AWS_SECRET_ACCESS_KEY": "abc"}' > /tmp/walg.json` },
			"the restore command spells out AWS_SECRET_ACCESS_KEY"},
		{"JSON in double quotes", func(s *SeedRestoreSpec) { s.Command = `echo "{\"AWS_SECRET_ACCESS_KEY\": \"abc\"}" > /tmp/walg.json` },
			"the restore command spells out AWS_SECRET_ACCESS_KEY"},
		{"a URL", func(s *SeedRestoreSpec) { s.Command = `curl https://backup:abc@backups/base.tar | tar x -C "$PGDATA"` },
			"the restore command spells out the password in a URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := validRestore()
			tc.change(&s)
			err := s.Validate()
			if !errors.Is(err, ErrInvalidSpec) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrInvalidSpec with %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Errorf("the message shows the secret: %v", err)
			}
			d := &recordingDriver{}
			if _, err := SeedRestore(t.Context(), d, s); err == nil || len(d.helpers) > 0 {
				t.Errorf("SeedRestore: err %v after %d helpers", err, len(d.helpers))
			}
		})
	}
}

// What people really write must pass: files that hold a secret, variables,
// options that only look alike, WAL-G's libpq settings.
func TestSeedRestoreSpecValidateAccepts(t *testing.T) {
	for _, command := range []string{
		`pgbackrest --stanza=prod --type=time --target="2026-12-31 12:00:00+00" restore`,
		`printf %s "$GCS_KEY" > /tmp/key.json; GOOGLE_APPLICATION_CREDENTIALS_FILE=/tmp/key.json wal-g backup-fetch "$PGDATA" LATEST`,
		`export AWS_SECRET_ACCESS_KEY="$KEY"; PGPASSFILE=/tmp/pass wal-g backup-fetch "$PGDATA" LATEST`,
		`echo "restore_command = 'wal-g wal-fetch %f %p'" >> "$PGDATA/postgresql.auto.conf"`,
		`pgbackrest --repo1-s3-key-type=web-id restore`,
		`GOOGLE_APPLICATION_CREDENTIALS=/tmp/key.json wal-g backup-fetch "$PGDATA" LATEST`,
		"AWS_SESSION_TOKEN=`cat /tmp/token` wal-g backup-fetch \"$PGDATA\" LATEST",
		`if [ "$USE_TOKEN" = yes ] || [ "${API_KEY}" = "" ]; then echo; fi`,
		`barman-cloud-restore --cloud-provider aws-s3 s3://bucket main latest "$PGDATA"`,
		`tool --no-password restore; tool --password "$PW" restore; tool --token $(cat /tmp/token) restore`,
		`printf '{"AWS_SECRET_ACCESS_KEY": "%s"}' "$KEY" > /tmp/walg.json`,
		`curl "https://backup:$PW@backups/base.tar" | tar x -C "$PGDATA"`,
		`pgbackrest --repo1-type=gcs --repo1-gcs-key=/etc/pgbackrest/gcs-key.json restore`,
		`echo "repo1-gcs-key=/tmp/gcs.json" > /tmp/pgbackrest.conf; pgbackrest --config=/tmp/pgbackrest.conf restore`,
		`export TOOL_KEY=/etc/tool.key;tool --token --verbose; [ "$A_KEY" == x ] || tool`,
		`barman-cloud-restore --azure-credential managed-identity az://c main latest "$PGDATA"`,
		`scp -o PasswordAuthentication=no -r backup@host:/base/. "$PGDATA"`,
	} {
		s := validRestore()
		s.Command = command
		s.Env["PGHOST"], s.Env["PGUSER"] = "/var/run/postgresql", "postgres"
		if err := s.Validate(); err != nil {
			t.Errorf("%s: %v", command, err)
		}
	}
}

func TestSeedRestoreHelpers(t *testing.T) {
	d := &recordingDriver{respond: func(i int, h runtime.HelperSpec) (string, error) {
		return "pgoverlay-data-version=17\npgoverlay-server-version=postgres (PostgreSQL) 17.2\npgoverlay-restored-to=2026-12-31T12:41:59.694792Z\npgoverlay-settle-vacuum=ok\n", nil
	}}
	at, err := SeedRestore(t.Context(), d, validRestore())
	if err != nil || at != "2026-12-31T12:41:59.694792Z" {
		t.Fatalf("SeedRestore = %q, %v", at, err)
	}
	if len(d.helpers) != 2 {
		t.Fatalf("%d helpers, want the volume's chown and the restore", len(d.helpers))
	}
	prepare, restore := d.helpers[0], d.helpers[1]
	if !strings.Contains(strings.Join(prepare.Cmd, " "), "chown 70:70 /seed") {
		t.Errorf("prepare = %v", prepare.Cmd)
	}
	// the credentials are in the restore helper and nowhere else, and in its
	// environment only
	if slices.ContainsFunc(prepare.Env, func(e string) bool { return strings.Contains(e, "hunter2") }) {
		t.Error("the volume helper got the restore environment")
	}
	if !slices.Contains(restore.Env, "REPO_SECRET=hunter2hunter2") || strings.Contains(strings.Join(restore.Cmd, " "), "hunter2") {
		t.Errorf("env = %v", restore.Env)
	}
	for _, want := range []string{"PGB_SECRET_NAMES=REPO_SECRET", "PGB_USER=app", "PGB_DATABASE=postgres", "PGB_SETTLE=freeze",
		"PGCTLTIMEOUT=86400", "PGB_SETTLE_STALL=600"} {
		if !slices.Contains(restore.Env, want) {
			t.Errorf("env lacks %s: %v", want, restore.Env)
		}
	}
	if restore.Image != "pg17-pgbackrest" || restore.User != "70:70" || restore.Network != "net" || restore.Mounts[0].Volume != "v" {
		t.Errorf("restore helper = %+v", restore)
	}
	if len(restore.Cmd) != 7 || restore.Cmd[4] != "/seed/data" || restore.Cmd[5] != validRestore().Command {
		t.Errorf("restore arguments = %q", restore.Cmd[3:])
	}
}

// A success whose report is missing is logged with what came instead, which
// can be the restore tool's own chatter.
func TestSeedRestoreLogHidesTheEnvironment(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	d := &recordingDriver{respond: func(i int, h runtime.HelperSpec) (string, error) {
		return "using key hunter2hunter2\n", nil
	}}
	if _, err := SeedRestore(t.Context(), d, validRestore()); err != nil {
		t.Fatal(err)
	}
	if logs := buf.String(); strings.Contains(logs, "hunter2") || !strings.Contains(logs, "using key [REPO_SECRET]") {
		t.Errorf("log:\n%s", logs)
	}
}

func TestSeedRestoreVersionMismatch(t *testing.T) {
	d := &recordingDriver{failFrom: 1, helperErr: errors.New("helper exited 1: \npgoverlay-data-version=16\npgoverlay-server-version=postgres (PostgreSQL) 17.2\nthe backup is …")}
	_, err := SeedRestore(t.Context(), d, validRestore())
	if !errors.Is(err, ErrVersionMismatch) || !strings.Contains(err.Error(), "the backup is of PostgreSQL 16 but the image pg17-pgbackrest runs PostgreSQL 17") {
		t.Fatalf("err = %v", err)
	}
}

// A tool may print its options when it fails. No value of the restore
// environment may reach the error's text, whichever way it is read.
func TestSeedRestoreErrorsHideTheEnvironment(t *testing.T) {
	s := validRestore()
	s.Env["LONGER"] = "hunter2hunter2-and-more"
	s.Env["PEM_KEY"] = "-----BEGIN-----\nMIIabcdefg\n-----END-----"
	s.Env["FLAG"] = "y"
	cause := errors.Join(context.Canceled,
		errors.New("helper exited 1: secret=hunter2hunter2 longer=hunter2hunter2-and-more pem=MIIabcdefg region=us-east-1 very y"))
	d := &recordingDriver{helperErr: cause, failFrom: 1}
	_, err := SeedRestore(t.Context(), d, s)
	if !errors.Is(err, ErrSeedFailed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want ErrSeedFailed and the cause", err)
	}
	if want := "restore the backup: context canceled\nhelper exited 1: secret=[REPO_SECRET] longer=[LONGER] pem=[PEM_KEY] region=[REPO_REGION] very y"; err.Error() != want {
		t.Errorf("error = %q\nwant    %q", err, want)
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		if strings.Contains(e.Error(), "hunter2") {
			t.Errorf("unwrapping shows the secret: %v", e)
		}
	}
	s.Env = nil
	if _, err := SeedRestore(t.Context(), &recordingDriver{helperErr: errors.New("x"), failFrom: 1}, s); err == nil || !strings.Contains(err.Error(), "no restore environment was given") {
		t.Errorf("without an environment: %v", err)
	}
}

func TestIsSecretName(t *testing.T) {
	for name, want := range map[string]bool{
		"PGBACKREST_REPO1_S3_KEY_SECRET": true, "PGBACKREST_REPO1_AZURE_KEY": true, "PGBACKREST_REPO1_GCS_KEY": true,
		"PGBACKREST_REPO1_S3_SSE_CUSTOMER_KEY": true, "PGBACKREST_REPO1_CIPHER_PASS": true, "repo1-s3-token": true,
		"WALG_LIBSODIUM_KEY": true, "WALG_PGP_KEY": true, "WALG_PGP_KEY_PASSPHRASE": true, "AWS_SECRET_ACCESS_KEY": true,
		"AZURE_STORAGE_CONNECTION_STRING": true, "AZURE_STORAGE_SAS_TOKEN": true, "PGPASSWORD": true,
		// where one is kept, or what kind it is
		"WALG_PGP_KEY_PATH": false, "PGPASSFILE": false, "AWS_WEB_IDENTITY_TOKEN_FILE": false, "PGBACKREST_REPO1_S3_KEY_TYPE": false,
		"PGBACKREST_REPO1_S3_BUCKET": false, "AWS_REGION": false, "WALG_S3_PREFIX": false, "PGBACKREST_STANZA": false,
	} {
		if got := isSecretName(name); got != want {
			t.Errorf("isSecretName(%s) = %v, want %v", name, got, want)
		}
	}
}
