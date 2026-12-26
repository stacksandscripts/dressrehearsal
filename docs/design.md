# Dress Rehearsal: version one design

Status: **approved on 2026-12-25.** Changes to it go through a pull request.

## Decisions

| # | Question | Decision |
|---|---|---|
| 1 | Language? | Go, shipped as a single binary. Compose and the Docker client are written in Go. |
| 2 | Version-one scope? | One Linux host, Postgres and SQLite, command line only. Not Docker Desktop, which adds a virtual machine between the tool and the data. |
| 3 | Can a result be "safe" when the user has told the tool to skip something, such as a Redis cache? | Yes, but the report lists every skipped item next to the result. Without this, any stack with Redis could only ever get "can't tell". |
| 4 | How does freshdock fit in? | Run `rehearse` before freshdock, not from its hook. See [Working with updaters](#working-with-updaters): the hook idea in the original brief does not work as described. |

## Why this exists

Updaters change the live app, then restore the old container if the new one won't start. If the new version already changed the database, the old version may no longer be able to read it. Dress Rehearsal runs the update on a copy first, so that failure happens somewhere harmless.

It is for anyone running Docker Compose on a single Linux server, at home or in the cloud. A rented cloud server works the same as a machine at home.

An app that keeps its data in a managed database, such as Amazon RDS, gets "can't tell" in version one, because the isolated copy cannot reach it. Restoring a snapshot into a temporary database could be a later addition, but it needs cloud credentials and costs money on each run.

**Goals:** catch updates that would break the stack, without touching the live one, and explain the result plainly.

**Not in version one:** dashboard, multiple hosts, Kubernetes, Swarm, databases other than Postgres and SQLite, managed databases, scheduling, backups, rollback.

**It has failed as a project if** it says "safe" about an update that then breaks for a reason it could have seen.

## What the user sees

```
$ rehearse nextcloud

nextcloud (3 services)
  app    nextcloud:31    sha256:1f0c… -> sha256:9ab2…
  db     postgres:16     unchanged
  cache  redis:7         unchanged, starts empty (rehearse.yml)

  ✓ the images are ready (41s)
  ✓ the copy is cut off from the network (9s)
  ✓ copied data, 4.2 GB (1m12s)
  ✓ the current version works on the copy (1m38s)
  ✗ the update works on the copy (3m24s)
  ✓ cleaned up (3s)

FAILED: this update would probably break nextcloud.
  app fails its health check
  Data copied: 4.2 GB, from 14:02:10 to 14:03:22
  Not tested:
    - the data of cache, which started empty
    - anything that needs the internet or a feature the checks don't use
  Logs from the copy: /home/me/.local/state/dressrehearsal/7f3a09c1d2e4
    Known secrets are hidden, but read them before you share them.
  Your live stack was not changed.
```

`<stack>` is a Compose project name as shown by `docker compose ls`, or a path to a Compose file whose project is running.

| Command | What it does |
|---|---|
| `rehearse <stack>` | Rehearses. In a terminal, a "safe" result offers to apply, defaulting to no, and a yes is confirmed by typing the stack's name. |
| `rehearse <stack> --apply` | Rehearses, then applies only if the result is "safe". In a terminal, the stack's name still has to be typed. In a script, or with `--json`, nothing is asked. |
| `rehearse <stack> --json` | Prints the report as JSON, and progress on standard error. |
| `rehearse --cleanup` | Removes anything left by an interrupted run. |

| Exit code | Meaning |
|---|---|
| 0 | Safe (and applied, if asked) |
| 1 | Failed |
| 2 | Can't tell, including any error in the tool itself |
| 3 | Rehearsal was safe, but the update wasn't applied, or the live stack has a problem since |

`--cleanup` is a flag so that a stack can have any name.

The JSON report has a `version`, a `result` (`safe`, `failed`, `cant_tell` or `nothing_to_update`), the `exit_code`, whether it was `applied`, and lists of `reasons`, `apply_problems`, `not_tested`, `services`, `notes` and `copied`. Within a version, fields are only added.

## What counts as "the update"

- **Before:** the exact images the live containers are running now.
- **After:** the images named in the Compose file on disk, at whatever version the registry serves now.

This covers both a moving tag such as `latest` and a version number the user just edited. If nothing differs, the tool says so and exits 0 without copying anything.

Other edits to the Compose file count too, because applying the update would also apply them. Compose stores a fingerprint of each service's settings on its container, and the tool compares that with the file (tested).

Checking for a new version asks the registry for its digest through Docker's buildx plugin, using the user's existing registry logins. Nothing is downloaded at this point.

New images are downloaded **by digest**, the exact fingerprint of an image. A normal `docker compose pull` would move the live stack's local tag, so an unrelated `docker compose up` could then apply the untested update. Downloading by digest leaves the tag alone (tested).

Services built from a local `build:` section keep their current image in the rehearsal, and the report says their rebuild was not tested. If nothing else changed, the result is "can't tell", not "nothing to update".

## The flow

1. **Look.** Read the running containers and the Compose file. Stop here with "can't tell" if the stack contains something [version one can't rehearse](#when-it-refuses).
2. **Check room.** Stop unless the disk has at least 10% or 5 GB free, whichever is larger, because filling the disk would hurt the live stack. This is checked again once the images are here and the copy size is known.
3. **Download** the new images by digest.
4. **Build an isolated network** and prove that it is isolated. This takes seconds, so it comes before the slow part.
5. **Copy the data** into new volumes.
6. **Start the copy on the current version** and run the checks. If they fail here, the copy is not a fair test, so the result is "can't tell", not "failed".
7. **Update the copy** to the new images, on the same copied data, so real migrations run.
8. **Run the checks again** and decide.
9. **Clean up**, then report.
10. **Apply**, only if chosen.

Step 6 roughly doubles the start-up time. It is worth it: without it, an app that never works offline looks like a broken update, and a check that proves nothing goes unnoticed.

## Copying data

The live volumes are mounted **read-only** in a short-lived helper container that has no network. The operating system then enforces "never write to live data".

### Postgres

Use `pg_basebackup`, Postgres's own tool for copying a running server's files. It gives a consistent copy, even while the app is writing.

It runs in a temporary container made from the live database's own image, which shares the live container's network so it can connect. Nothing runs inside the live container, where it could be left behind if the tool were killed. The login comes from the live container's `POSTGRES_USER` and `POSTGRES_PASSWORD`, and the password is passed through a pipe so that it doesn't appear in the list of running commands.

A running server leaves a note in its data folder with its path and port. The tool uses that to find the right container, then checks that the copy has the same database ID as the live files. A data folder without that note, such as one left over from an upgrade, isn't in use and is copied as ordinary files.

**Why not `pg_dump`?** It would create a false "safe". A dump loads happily into a newer major version, but the live data directory does not. Tested with a Postgres 16 database updated to 17:

| Copy method | Result on Postgres 17 |
|---|---|
| `pg_dump`, restored | Works, all rows present. **Wrong answer.** |
| `pg_basebackup` | `database files are incompatible with server`. **What the live stack would do.** |

- It needs a database user with replication rights. The official image's default user has them. If the copy fails, the result is "can't tell"; the tool never falls back to `pg_dump`.
- It is not completely invisible: Postgres writes its pending changes to disk (a checkpoint) and does some extra reading. It does not change user data.
- Extra tablespaces are not supported in version one.

### SQLite

Find SQLite files by their header, not their name. Copy each with SQLite's online backup API, then run `PRAGMA integrity_check` on the copy.

- With a program writing constantly in WAL mode, this worked from a read-only mount (tested).
- A WAL-mode database that nothing has open cannot be opened from a read-only mount (tested). For that case, open it as `immutable`, and accept the copy only if no `-wal` or `-shm` file appeared and the file did not change meanwhile.
- In the older rollback-journal mode, reading can briefly block the live app's writes. Copy in small batches with pauses, and give up with "can't tell" after a fixed number of restarts.
- A database mounted as a single file, without its folder, is refused. SQLite keeps recent writes in companion files beside it, which would be out of sight.

### Everything else

Other files are copied normally, keeping owners and permissions. Once everything in a volume or folder is copied, every file is compared with how it was at the start. If any has changed or gone, the result is "can't tell" unless the user listed that path as skippable. Checking them all at the end also catches databases the tool does not recognise that spread over many files.

Folders that services share stay shared in the copy, including a folder mounted from inside another one. Sockets, pipes and devices are left out.

Databases are copied first and the other files moments later, so an upload made in between may appear among the files and not in the database. The report says when each copy was taken.

Known files from unsupported databases (MySQL, MariaDB, MongoDB, Redis and similar) mean "can't tell" unless declared in `rehearse.yml`.

### `rehearse.yml`

An optional file beside the Compose file. Most stacks should not need it.

```yaml
start_empty: [cache]            # services whose stored data doesn't matter
read_only:                      # too big to copy: the copy reads the live files
  - /srv/photos                 # and cannot write to them
ignore_changes: [app:/data/logs]
without_devices: [app]          # rehearse without its hardware
checks:
  app:
    http: http://app:8080/login
    status: 200
    contains: "Sign in"
migrate:                        # only if the app doesn't migrate its data when it starts
  service: app                  # may be an optional one, behind a profile
  command: [npm, run, migrate]  # leave out to use the service's own
timeout: 10m
```

Every entry here except `checks`, `migrate` and `timeout` is repeated in the report as something that was not fully tested. A misspelled setting or an unknown service is an error, not ignored.

- `start_empty` covers a service's volumes and the folders it writes to. Its read-only mounts and single files, such as a configuration file, are still copied. Storage that an unlisted service also uses can't start empty.
- `read_only` folders are refused if they hold a socket or device.
- `timeout` applies to each version separately, and to the migration. The default is 10 minutes.
- `migrate` works like `docker compose run <service> <command>`. It runs once in every rehearsal of an update, on the copy: first the updated versions of what the service lists under `depends_on` start, then the command runs, then the rest of the update starts. If the command fails, so does the update. Applying the update does the same on the live stack, where the old app keeps running during the migration, as it would by hand. If the command fails there, the rest of the update isn't applied, and its container is kept for its logs.

## Isolating the copy

The copy holds real credentials, so it must not be able to reach anything real.

Each network in the stack becomes a new Docker network that is both `internal` and in `isolated` gateway mode. **`internal` alone is not enough.** Tested on Docker 29.10:

| From the copy, reaching… | `internal` only | `internal` + `isolated` |
|---|---|---|
| The internet | blocked | blocked |
| A live container's address | blocked | blocked |
| A program on the host, through the network's gateway | **reached** | blocked |

Before any app starts, a probe tries all three routes, plus looking up a public name. If any gets through, or the probe can't run, the run stops with "can't tell". The live containers are not contacted: a temporary container on an ordinary network stands in for them.

The probe must also reach another container on its own network. Otherwise a broken network would look like an isolated one. Separately, the tool checks that this machine has no address on the network, because a firewall could hide that from the probe.

The probe is the `rehearse` program itself, copied into a temporary image, so there is no second image to download or trust. This needs a build without system libraries (`CGO_ENABLED=0`).

The network is not the only way out, so the copy's configuration is also changed:

| Setting | In the copy | Why |
|---|---|---|
| Labels | Removed | Traefik and similar tools watch labels and could send live visitors to the copy |
| Published ports | Removed | They would clash with the live stack |
| Mounted sockets | Not mounted | A socket is a direct line to a live service, whatever the network rules say |
| Bind mounts | Point to a copy, or to live files read-only if declared | No route to writing live data |
| `container_name` | Removed, kept as a network alias | Names must be unique |
| Fixed IP addresses | Removed | Avoids clashes |
| External networks and volumes | Replaced with isolated copies | They belong to other stacks |
| Restart policy | `on-failure`, limited tries, or none if the service has none | A copy must not come back after a reboot |
| CPU and memory | Lowest priority, and stopped first if memory runs out | The live stack comes first |
| Logging | Kept in Docker, limited in size | A remote log service must not hear from the copy |
| Storage that the images ask for | New volumes that clean-up can find | Docker would create unlabelled ones |

Compose creates the copy's containers without starting them. The tool then asks Docker what they can reach (networks, mounts, ports, rights, devices, logging), and stops if anything is not as planned. This catches mistakes in the changes above.

### When it refuses

The result is "can't tell", with the reason, for: `privileged`, added capabilities, host networking, sharing the host's or an outside container's namespaces, a mounted Docker socket (or a folder that contains it), Docker's own data folder, `/dev`, `/proc` or `/sys`, weakened security options, and Swarm-only features. The same goes for services that still have a container but are gone from the Compose file. Any of these could let the copy reach the live system, or can't be copied faithfully. Devices are refused too unless listed under `without_devices`, since a USB stick or GPU may be in use by the live stack.

Compose settings the tool does not recognise are also refused, rather than ignored.

## Deciding the result

**Checks:** every service that was running is still running, without restarts, for 60 seconds; health checks pass; `http` checks from `rehearse.yml` pass. HTTP checks run from a helper on the isolated network. They don't follow redirects, which usually lead to the public address, and they accept any certificate.

**Start pages:** a health check often shows no more than that a process is running. So the tool also opens `/` on every TCP port that a container opens, according to the Compose file or the image, up to 20 for each service. A page that worked with the current version (any web answer below status 500) has to work after the update too. Redirects are followed by their path only, on the same service. Pages that didn't work before don't count, and a working start page alone isn't enough for "safe". This was added after a trial with a real app: its update needed database migrations that a separate command runs, the health check still passed, and every page gave a server error.

**Still working:** an app can pass its health check and show a page while it migrates its data. So after the 60 seconds, the tool compares how hard each container works with the same moment before the update. If one uses at least a fifth of a processor and three times what it did before, the tool keeps waiting until that settles. If it hasn't when time runs out, the result is "can't tell". This was added after a trial with Uptime Kuma 1 to 2: with a long history, it shows a "migration in progress" page for many minutes and reports as healthy. A migration that mostly waits, for example on a slow disk, can still be missed. The live stack isn't checked this way after applying, because being busy is normal there.

A health check may fail for up to 3 minutes before it counts, because some apps report as unhealthy while they migrate. A service that is meant to finish, such as a migration job, passes when it exits without an error.

The first round uses the current images with the Compose file as it is now, because Docker has no complete record of the old file. Storage is mounted as in the live containers.

| Result | When |
|---|---|
| **Safe** | The current version passed on the copy, the new version passed too, and every updated service was covered by a health check, an `http` check, a finished job, or reading its Postgres tables |
| **Failed** | The current version passed, and the new version did not |
| **Can't tell** | Everything else |

In particular, these are "can't tell":

- An updated service has none of these. "It started" does not show that it works. The report suggests an `http` check to add.
- The app was still starting, or still working much harder than before the update, when time ran out.
- A Postgres or SQLite table that had rows is missing or empty after the update. This may be a normal migration, so the user should look. The copy is stopped before SQLite files are read.
- A service ran out of memory in the copy, or stopped by itself without an error.
- Any copy, isolation or clean-up step failed.

"Safe" means "this update worked on a copy of your data, with these checks". It cannot promise that every feature works, or that parts needing the internet do. The report says so in one line.

## Applying

Applying starts after the copy is gone, so the two never run at the same time. The downloaded images are kept until then.

Before touching the live stack, confirm that its containers and resolved Compose configuration are the same as when the rehearsal started. If not, stop. The contents of mounted files aren't compared. A service that was rebuilt on this machine since it was started also stops it, because that build wasn't rehearsed.

Then point the local tags at the **rehearsed** digests and run `docker compose up -d --pull never` for the services that were rehearsed, so optional ones stay off. Compose picks up the re-pointed tag and replaces the container (tested), so the user gets exactly what was rehearsed even if a newer image has come out since.

This step ignores Ctrl+C, because stopping half-way could leave the stack down.

Afterwards, run the same checks on the live stack, confirm that it runs the rehearsed images, and report. The web checks run from a temporary container beside the service. There is no automatic rollback in version one, because restoring an old image over a migrated database is the problem this tool exists to avoid. The confirmation reminds the user to have a backup.

## Cleaning up

Everything created carries a label with the run's ID. Clean-up deletes only by that label, never by name.

| How the run ends | What cleans up |
|---|---|
| Normally, on an error, or on Ctrl+C | The tool itself |
| The tool is killed or crashes | A small background process that notices the tool has gone |
| Power loss or reboot | The next run, or `rehearse --cleanup`. The copy does not restart, but its data stays on disk until then. |

A second label records which process owns the run, so clean-up never removes a rehearsal that is still going, even one started by another user. If it can't be sure, it leaves the run alone and says so. Downloaded images can't carry a label, so a small labelled volume notes each one before its download starts. They are removed unless they were already present or the update was applied.

## Secrets

- The resolved Compose configuration contains passwords. It stays in memory and is passed to Compose through standard input, never written to disk.
- Reports never include environment values or log lines.
- Logs from the copy are saved only when the result isn't "safe", readable only by the user, with known secret values blanked out. An app can still log a secret the tool doesn't know about, so the report warns before anyone shares them. The last 5,000 lines of each container are kept, for the 10 most recent runs.
- Known secrets are: settings and command arguments with a name such as `PASSWORD`, `TOKEN` or `KEY`; passwords inside addresses; long random-looking values; the contents of Compose secrets; and the like in Compose configs. Their URL, JSON and Base64 forms count too. Values under 3 characters are left, because blanking those out would ruin the log.
- The same cleaning runs over the report as a safety net, for values of 8 characters or more. A shorter one could be an ordinary word, such as a service's name.

## Working with updaters

The brief assumed freshdock's pre-update hook could call `rehearse`, with exit code 75 deferring the update. [freshdock's documentation](https://docs.freshdock.dev/print.html) says otherwise:

- The hook runs **inside the old app container**, which has neither `rehearse` nor access to Docker. Granting that access would be a security risk.
- Exit code 75 is Watchtower's convention. freshdock skips the update on any non-zero exit.

What works in version one is running `rehearse` first and updating only on exit 0:

```
rehearse nextcloud && freshdock recreate <container>
```

There is a small gap: freshdock may fetch a newer image than the one rehearsed. `rehearse nextcloud --apply` has no such gap. A hook that runs on the host would be a good later proposal to freshdock.

## Approaches considered

**Product shape** (the standalone tool was chosen earlier):

- **Standalone command-line tool.** Small, and works beside any updater.
- **A feature inside freshdock.** Less code, but its maintainers decide what gets in.
- **A full updater with a dashboard.** Much longer to build, in a crowded field.

**How to make the copy:**

- **Copy through each database's own tools (proposed).** Works on any disk and never pauses the live stack. Each database needs its own support.
- **Filesystem snapshots (ZFS, Btrfs, LVM).** Instant and covers every database, but many servers don't have them. A good later addition.
- **Stop the stack, copy, restart.** Simplest and works with everything, but causes downtime and breaks the rule against changing the live stack.

## Building and testing it

Tests run against real Docker and real Compose stacks. The most important ones try to make the tool say "safe" when it shouldn't:

- a Postgres major version jump, and a migration that breaks the app
- an app that starts but serves errors, and one with no health check
- a copy that tries to reach the internet, the host and a live container
- databases under constant writes during the copy
- killing the tool at every step, then checking that nothing is left behind
- fingerprinting live data, containers, tags and networks before and after a rehearsal

Build order, one pull request each:

1. Read a stack, find the update, and refuse what can't be rehearsed.
2. Isolated network, probe and clean-up.
3. File and SQLite copying.
4. Postgres copying.
5. The two-stage run, checks, `rehearse.yml` and result.
6. Report, JSON and secret handling.
7. Apply.

Left to the builder: package layout, the Go libraries used, exact wording, and tuning the default timings.

There is no fixed minimum Docker version. Where `isolated` gateway mode doesn't work, the checks above stop the run and suggest updating Docker.

## Before public release

- Recheck GitHub for competing tools.
- Ask people who run Compose servers, for example on r/selfhosted, whether they would use it.
- Check domains, Docker Hub, Homebrew and trademarks for the name.
- Include the notices of the libraries used. The project itself uses the MIT license.
- Run it on real updates for one to two weeks.
