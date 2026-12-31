# Seed from a backup

`pgb source add NAME --via restore` builds a source from a physical backup
instead of a running server. pgoverlay runs your backup tool once, lets
Postgres replay the archived WAL to the time you ask for or to the newest
point, [settles](reference.md#seed-settle) the result, and branches from it
like from any other source. Production is never contacted: only the backup
repository is read.

Use it when nothing may connect to production, when you want the data as it was
at a certain time, or to try your backups for real. It works with any tool that
can restore a data directory from a shell command. pgBackRest and WAL-G are
tested on Docker, WAL-G on Kubernetes too.

## Example: pgBackRest

You need three things.

**An image** with the backup tool and the source's extensions. The restore and
every branch run on it. [`examples/restore/pgbackrest`](https://github.com/abd-ulbasit/pgoverlay/tree/main/examples/restore/pgbackrest)
is the stock Postgres image plus pgBackRest. In a clone of this repository:

```bash
docker build -t pg17-pgbackrest examples/restore/pgbackrest
```

**A file with the repository's settings and credentials**, one `NAME=value` per
line, no quotes. Keep it out of version control and `chmod 600` it:

```
PGBACKREST_STANZA=main
PGBACKREST_REPO1_TYPE=s3
PGBACKREST_REPO1_PATH=/backups
PGBACKREST_REPO1_S3_BUCKET=acme-postgres
PGBACKREST_REPO1_S3_ENDPOINT=s3.eu-central-1.amazonaws.com
PGBACKREST_REPO1_S3_REGION=eu-central-1
PGBACKREST_REPO1_S3_KEY=…
PGBACKREST_REPO1_S3_KEY_SECRET=…
```

**The restore command.** It runs as the image's `postgres` user with `$PGDATA`
set to an empty directory. For the newest point:

```bash
pgb source add prod --via restore --image pg17-pgbackrest \
  --restore-env-file repo.env \
  --restore-command 'pgbackrest restore --pg1-path="$PGDATA"'
# source "prod" seeded and ready (recovered up to 2026-12-31T12:41:59.694792Z)

pgb branch create feature-x --from prod
```

For a point in time, say so in the command. pgBackRest wants a space between
the date and the time, and a time zone:

```bash
pgb source add prod-noon --via restore --image pg17-pgbackrest \
  --restore-env-file repo.env \
  --restore-command 'pgbackrest restore --pg1-path="$PGDATA" --type=time --target="2026-12-31 12:00:00+00"'
```

Other flags you may need:

- `--pg-version` still defaults to `17`. Set it to the backup's major version;
  the restore fails if the image runs another one.
- `--network` names a Docker network, if the repository is reachable only on
  one.
- `--user` and `--database`, if your application does not connect as `postgres`
  to the database `postgres`. Both must exist in the backup.

A branch takes that user's password from the backup. If you do not know it, set
another one in the branch, which changes nothing anywhere else:

```bash
docker exec -u postgres pgoverlay-br-feature-x psql -U postgres -c "ALTER ROLE shop PASSWORD 'local-only'"
```

## Example: WAL-G

WAL-G restores the files and leaves the recovery settings to you, so the
command writes them. [`examples/restore/wal-g`](https://github.com/abd-ulbasit/pgoverlay/tree/main/examples/restore/wal-g)
has the image. With several lines and quotes, the command is easier to keep in
a file, here `restore.sh`:

```sh
wal-g backup-fetch "$PGDATA" LATEST
touch "$PGDATA/recovery.signal"
cat >> "$PGDATA/postgresql.auto.conf" <<'EOF'
restore_command = 'wal-g wal-fetch %f %p'
EOF
```

```bash
pgb source add prod --via restore --image pg17-wal-g \
  --restore-env-file walg.env --restore-command "$(cat restore.sh)"
```

For a point in time, add this line below `restore_command`, and name a backup
that ended before that time instead of `LATEST` if there is a newer one:

```
recovery_target_time = '2026-12-31 12:00:00+00'
```

`walg.env` holds what `wal-g` needs: `WALG_S3_PREFIX`, `AWS_REGION`,
`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and so on. A file copied from the
server works, except that `PGDATA` must be removed.

## What the command must do

- Leave a complete data directory in `$PGDATA`, of the image's major version.
- To replay an archive, also leave `recovery.signal` and a `restore_command`
  there, as you would to start the server by hand. Without `recovery.signal`
  only the WAL inside the backup is replayed.
- Fail when something went wrong. It runs under `sh -e`, so with several lines
  the first one that fails ends it.
- Refer to secrets as variables. The command is stored in the registry and
  anyone who can see the source can read it. The usual ways to spell out a
  secret (`NAME=value`, `--name value`, a password in a URL) are refused, but
  no check finds them all.

Files it writes to `/tmp`, such as a key file, are still there during the replay
and gone afterwards.

## Refresh

```bash
pgb source refresh prod --restore-env-file repo.env
```

runs the same command on the same image and network into a new generation.
Without a target it moves on to the newest point; a fixed target gives the same
data again. If `recovered up to` shows the same time as before, nothing newer
was archived. Existing branches keep what they have. The environment is not
stored, so pass the file every time. (A repository that needs no environment:
`--no-password`.) To restore to another time, add another source.

A server refuses a second refresh of a source while one runs. Without a server,
do not let two refreshes of one source overlap, in cron for example: the second
one fails, but the first then runs without the claim that keeps a clean-up away
from its volume.

## The archive is only read

A restored data directory says "I am production": its settings archive WAL into
production's repository, and may delete old WAL from it. pgoverlay makes sure
that neither the restore nor a branch does.

- `archive_mode` is off while the backup is replayed, off in the files of the
  seed, and off on the command line of every branch, which `ALTER SYSTEM` in a
  branch cannot change.
- `archive_cleanup_command` and `recovery_end_command` are blank while the
  backup is replayed. A standby's configuration uses them to delete WAL it no
  longer needs, and Postgres runs them during a replay even with
  `archive_mode` off.
- These settings, `archive_command` and the other recovery settings are removed
  from the seed's `postgresql.conf` and `postgresql.auto.conf`.
- The repository's credentials exist only in the helper container that restores.
  Branches never get them.

The integration tests check this with credentials that may write and delete:
the repository is the same, file by file, after restores, refreshes and busy
branches, and the same files served by plain Postgres do change it.

Give pgoverlay read-only credentials anyway. The restore needs nothing more, and
nothing stops a person who has better ones from using them inside a branch.

## When the archive is incomplete

Postgres treats almost any failure of `restore_command` as the end of the
archive. If the network drops, or one segment was lost, it stops replaying,
starts normally and says nothing, and you get older data than you asked for.
pgoverlay therefore checks every failed fetch: is the archive still answering,
and does it hold later WAL, or a later timeline? The seed then fails with one
of these:

- `the archive stopped answering: restore_command failed for …`
- `the archive has a gap: … is missing, but … is there`

After a success, `recovered up to` is the commit time of the last transaction
replayed (`restored_to` in the API). "Newest" means the last segment that was
archived, so a quiet server's last few transactions may still be missing; see
`archive_timeout` in the Postgres manual.

pgoverlay cannot list the archive, only ask for files. It asks for each of the
next 32 segments and then in growing steps, which finds a gap of any length up
to 65536 segments unless less than an eighth of that length follows it. In that
case, and when the newest WAL is what got lost, only the commit time tells.

A server that was once restored to a point in time still has that target in its
configuration, and so has its backup: a restore to the newest point would stop
at the old target. Such a leftover is refused too:

- `the restored configuration sets recovery_target_time to …, which the restore
  command does not ask for`

## Limits

- **Tablespaces are refused**, in the backup or created in the WAL after it. A
  seed is one directory. The same goes for a
  `pg_wal` or a configuration file behind a symbolic link.
- **`--seed-settle=off` is refused.** Every branch would have to replay the
  archive itself, with the repository's credentials.
- There is no schedule; run `pgb source refresh` from cron.
- The whole backup is copied into the source's volume once. Branches share it.
- Extensions that add their own WAL records need their library while Postgres
  replays, and the seed helper loads none. A backup that contains such records
  fails with "resource manager with ID … not registered".

## When it fails

| Message | Meaning |
|---|---|
| `the restore command failed (exit N)` | The lines above it are the tool's own. Wrong credentials and an unreachable repository end here. |
| `the restore command succeeded but left no PostgreSQL data directory in $PGDATA` | The command restored somewhere else, or failed without saying so. |
| `the archive did not deliver …, the first WAL segment the backup needs` | The backup was read but its WAL was not: the archive has expired it, or `restore_command` has other settings than the restore. |
| `the archive stopped answering` | The repository could not be reached any more during the replay. Run it again. |
| `the archive has a gap: … is missing` | A WAL segment or a timeline's `.history` file was lost. Put it back, restore from a later backup, or choose a target before the gap. |
| `the restored configuration sets recovery_target_… to …` | A target left over from an earlier restore of the source. The message shows the line that resets it. |
| `recovery ended before configured recovery target was reached` | The archive ends before the target. On a server with no writes, there may be no transaction after it: choose an earlier time. |
| `restore_command did not finish within 600 seconds`, `recovery made no progress for 600 seconds` | `restore_command` hangs. (The restore command itself has no limit: a large backup takes hours.) |
| `directory "…" does not exist`, with the hint to create it for the tablespace | A tablespace was created after the backup; see Limits. |
| `source … is being refreshed already` | An earlier refresh is still running. |
| `branches connect as role … to database …, which the restored backup refuses` | Set `--user` and `--database` to ones the backup has. |
| `unable to create path` (pgBackRest) | Usually a tablespace; see Limits. |

On Kubernetes the restore runs in a helper pod. If you set
`networkPolicy.sourceEgress`, that pod reaches only what it lists: add the
repository's address there and its port (443 for S3) to
`networkPolicy.sourcePorts`.

## Other tools

[Database Lab Engine](https://github.com/postgres-ai/database-lab-engine) seeded
clones from WAL-G and pgBackRest backups long before this, and can keep a copy
in sync with the archive, which pgoverlay does not.
