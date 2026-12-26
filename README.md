<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/logo-dark.svg">
    <img src="docs/images/logo-light.svg" alt="Dress Rehearsal" width="360">
  </picture>
</h1>

**Try the update before it goes live.**

`rehearse` tests a Docker Compose update on a copy of your stack and its data, before the live stack is touched. It runs your current version on the copy, then the new one on the same data, and reports one of three results: safe, failed or can't tell.

It is a single command-line program for anyone running Docker Compose on one Linux server, at home or in the cloud. It isn't an updater or a dashboard, and works beside the ones you have.

```
$ rehearse uptime-kuma
uptime-kuma (1 service)
  uptime-kuma   louislam/uptime-kuma:1 -> louislam/uptime-kuma:2   sha256:70233f4acb51 -> sha256:d4cc60d8f4f2

  ✓ the images are ready (15s)
  ✓ the copy is cut off from the network (1s)
  ✓ copied data, 1.1 MB
  ✓ the current version works on the copy (1m16s)
  ✓ the update started on the copy (1m13s)
  ✓ cleaned up (1s)

SAFE: the update to uptime-kuma worked on a copy of your data.
  Data copied: 1.1 MB, from 02:20:52 to 02:20:52
  Not tested:
    - anything that needs the internet or a feature the checks don't use
  Your live stack was not changed.
```

> **Early development.** It has been tried on throwaway installs of real apps, but not yet over time on servers people depend on. Keep backups.

**Contents:** [Why](#why) · [Quick start](#quick-start) · [How it works](#how-it-works) · [How it decides](#how-it-decides) · [Limits](#limits) · [Commands](#commands-and-exit-codes) · [Configuration](#configuration) · [Applying](#applying-an-update) · [Automation](#automation) · [Safety and privacy](#safety-and-privacy) · [Troubleshooting](#troubleshooting) · [Development](#development) · [License](#license)

## Why

A typical updater replaces the live container, and puts the old image back if the new one won't start. That undoes the code, but not the data. If the new version ran half of its database migrations first, the old version may no longer be able to read the result, and you are restoring a backup.

The usual ways to find out earlier each miss something:

| Approach | What it misses |
|---|---|
| Reading the release notes | Whether the migration works on *your* data |
| Starting the new image with an empty database | The migration itself, because there is nothing to migrate |
| Restoring a `pg_dump` beside the live stack | Problems with the data folder. A dump loads into a newer major version of Postgres, but the live folder doesn't |
| Starting a second copy of the stack by hand | The copy holds real credentials, so it can send real emails, call real webhooks or run real jobs |

`rehearse` copies the actual data, runs the actual migration on it, and does that where it can't reach anything real.

## Quick start

You need:

- Linux with Docker Engine and its Compose and buildx plugins. Docker Desktop doesn't work.
- Permission to use Docker. `docker ps` has to work as your user.
- [Go](https://go.dev/dl/) 1.26 or newer to build it. There are no ready-made downloads yet.
- Disk space for a copy of the stack's data and the new images, with a tenth of the disk or 5 GB still free after that, whichever is more.

**1. Build and install it.**

```
git clone https://github.com/stacksandscripts/dressrehearsal
cd dressrehearsal
CGO_ENABLED=0 go build ./cmd/rehearse
sudo install rehearse /usr/local/bin/
```

`CGO_ENABLED=0` is required. The program copies itself into an empty image to run its helpers, so it can't depend on system libraries.

**2. Prepare the update, but don't start it.** Change the version in the Compose file of a running stack. Don't run `docker compose up` or `docker compose pull`. With a moving tag such as `latest`, there is nothing to change.

**3. Rehearse it**, with the stack's name from `docker compose ls` or the path to its Compose file:

```
rehearse <stack>
```

Expect two to three minutes, plus the time to download images, copy the data and migrate it. The live stack keeps running. Ctrl+C stops the rehearsal and removes the copy.

**4. Act on the result.** After a safe one, `rehearse` offers to apply the update. Make a backup before you accept, because there is no automatic way back.

## How it works

```mermaid
flowchart TD
    A[Find what the update changes] --> B[Download new images by digest]
    B --> C[Build an isolated network and test it]
    C --> D[Copy the data]
    D --> E{Does the current version work on the copy?}
    E -- no --> T[CAN'T TELL]
    E -- yes --> F[Update the copy, on the same data]
    F --> G{Does the new version work?}
    G -- no --> X[FAILED]
    G -- not proven --> T
    G -- yes --> S[SAFE]
    S -.->|only if you choose| L[Apply to the live stack]
```

Any problem along the way, such as a copy that can't be made, also ends in "can't tell".

### 1. Finding the update

"Before" is the exact images that the live containers run now. "After" is what the Compose file on disk says, at the version the registry serves now. This covers a version you just edited, a moving tag, and any other edit to the file, because applying the update would apply those too.

New images are pulled **by digest**, not by tag. A normal `docker compose pull` moves the local tag, and then an unrelated `docker compose up` could start the untested version. Here, your tags stay where they are until you apply the update.

Services with a `build:` section keep their current image. The report lists their rebuild as not tested.

### 2. Isolating the copy

The copy runs with your real configuration and credentials, so it must not reach anything real. Each network of the stack is replaced by one that is `internal` and also uses Docker's `isolated` gateway mode. `internal` alone isn't enough: containers on such a network can still reach programs on the host through its gateway.

Before any app starts, a test container on each of those networks tries to reach the internet, the host and a container outside the network, and to look up a public name. If one of these works, or the test can't run, `rehearse` stops.

The copy's configuration is changed too. It has no published ports, no labels that a reverse proxy might act on, no mounted sockets, no fixed IP addresses and no remote logging. It gets the lowest CPU priority, and is stopped first if memory runs out. Once Compose has created the containers, and before they start, `rehearse` asks Docker what they can really reach and stops if anything differs from the plan.

### 3. Copying the data

Live volumes and folders are mounted **read-only** in a helper container without a network, so the operating system prevents writes to them. The app keeps running meanwhile.

| Data | How it is copied |
|---|---|
| Postgres | `pg_basebackup`, from the live server's own image. It copies the server's files consistently while the app writes. |
| SQLite | SQLite's online backup API, followed by an integrity check of the copy. Databases are found by their contents, not their file name. |
| Other files | An ordinary copy with owners and permissions kept. Afterwards, every file is compared with how it was at the start. If one changed, the result is "can't tell". |

The files of a running database are never copied directly, because the result could be damaged. That is why it refuses MySQL, MariaDB, MongoDB and Redis data, which it can't copy properly yet.

`pg_dump` isn't used because it can give a wrong "safe". Postgres 18 loads a dump from Postgres 17, but it refuses to start on the data folder of 17, which is what your live stack would do:

```
listmonk (2 services)
  app   listmonk/listmonk:v4.1.0                   unchanged
  db    postgres:17-alpine -> postgres:18-alpine   sha256:84962f84a57f -> sha256:8b91ad9fee48

  ✓ the images are ready (6s)
  ✓ the copy is cut off from the network (1s)
  ✓ copied data, 50.0 MB (1s)
  ✓ the current version works on the copy (1m18s)
  ✗ the update works on the copy (1m46s)
  ✓ cleaned up (2s)

FAILED: this update would probably break listmonk.
  app stopped with error code 1
  db stopped with error code 1
```

### 4. Running both versions

The **current** version runs first. An app that needs the internet to start would fail on any copy, and that says nothing about the update. So if the current version doesn't pass, the result is "can't tell", not "failed".

Then the copy is updated in place, on the same copied data, so the migrations that would run on the live stack run here.

### 5. Cleaning up

Everything it creates carries a label with the ID of the run. Clean-up removes only what has that label, and the images that the run downloaded. This happens after a normal run, an error or Ctrl+C. If `rehearse` itself is killed, a small background process cleans up. After a power failure, the next run does it, or `rehearse --cleanup`.

## How it decides

For each version, all of this has to hold **for 60 seconds in a row**:

- Every service runs without a restart, or finishes without an error if it is a one-time job.
- Health checks pass. An unhealthy service gets up to 3 minutes to recover, because some apps report as unhealthy while they migrate.
- The [web checks](#configuration) that you added pass.

The update also has to pass these:

- **Start pages still work.** `rehearse` opens `/` on every TCP port that a service declares. A page that worked before and now gives a server error or no answer means "failed". This catches a broken app behind a health check that only shows a process is running.
- **The copy has settled.** Some apps report as healthy while they still migrate. If a container works much harder than it did before the update, `rehearse` keeps waiting until that stops, or until time runs out.
- **No table was emptied.** If a Postgres or SQLite table had rows and is now empty or gone, the result is "can't tell", so that you can check whether that was intended.
- **Something proves that each updated service works.** That is a health check, a web check, a one-time job that finished, or Postgres tables that can be read. "It started" isn't enough.

| Result | Exit code | Meaning | What to do |
|---|---|---|---|
| **SAFE** | 0 | The update worked on a copy of your data, by the checks above | Read "Not tested", back up, apply |
| **FAILED** | 1 | The current version worked on the copy, and the update didn't | Don't update yet. The reason and the copy's logs are in the report |
| **CAN'T TELL** | 2 | It couldn't prove either | Don't treat it as safe. The report says what was missing |

A wrong "safe" is the worst mistake this tool can make, so anything uncertain becomes "can't tell".

## Limits

| Support | What |
|---|---|
| **Works** | One Linux server, Postgres, SQLite and ordinary files |
| **Works without its data** | Redis and other services whose data you can lose, if you list them under [`start_empty`](docs/configuration.md#start_empty) |
| **Can't tell** | Data in MySQL, MariaDB or MongoDB, or in a managed database such as Amazon RDS. Services that are privileged, add capabilities, use the host's network or mount the Docker socket |
| **Not supported** | Docker Desktop, Swarm, Kubernetes, several servers |

What a "safe" result doesn't promise:

- **Anything that needs the internet**, such as sending mail, signing in through another provider or checking a licence. The copy has no access.
- **Features that no check touches.** Add a web check for the page you care about most.
- **A quiet migration.** An app that reports as healthy while it still migrates can be missed if the migration uses little processor time, for example because it waits on a slow disk.
- **What happens after the copy was made.** The live data keeps changing, so don't leave a long gap between rehearsing and applying.

## Commands and exit codes

| Command | What it does |
|---|---|
| `rehearse <stack>` | Rehearses. In a terminal, it offers to apply a safe update. In a script, it only rehearses. |
| `rehearse <stack> --apply` | Rehearses, then applies the update if the result is safe. **In a script, nothing is asked.** |
| `rehearse <stack> --json` | Prints the report as JSON, and progress on standard error. Applies nothing unless `--apply` is there too. |
| `rehearse --cleanup` | Removes what an interrupted run left behind. |

Besides 0, 1 and 2 above, **exit code 3** means that the rehearsal was safe, but the update wasn't applied or the live stack has a problem since. Code 0 also covers "nothing to update", a safe update that you chose not to apply, and a successful `--cleanup`. Errors in the tool itself give 2.

## Configuration

Most stacks need none. If one does, put a file called `rehearse.yml` beside its Compose file. The most common reason is an app without a health check:

```yaml
checks:
  app:
    http: http://app:8080/login   # service name and the port inside the container
    status: 200                   # the default
    contains: "Sign in"           # optional text that the page has to contain
```

Pick a page that needs the database. One that only shows that the process is running can pass while the app is broken.

Some apps don't migrate their data when they start, but need a command for it. Name that command, and it runs on the copy before the updated app starts:

```yaml
migrate:
  service: app
  command: [npm, run, migrate]
```

> **Applying the update then runs this command on your live data too.** If it fails there, the rest of the update isn't applied, but the data may be partly migrated.

| Setting | What it does | In the report as "not tested" |
|---|---|---|
| `checks` | Web requests that have to work before and after the update | No |
| `migrate` | A command that migrates the data | No |
| `timeout` | Time for each version to start and pass, and for the migration. `10m` by default | No |
| `start_empty` | Services whose stored data doesn't matter, such as a cache | Yes |
| `read_only` | Folders on the server that are too big to copy. The copy reads the live files and can't write to them | Yes |
| `ignore_changes` | Files that may change while they are copied, such as logs. Never list a database here | Yes |
| `without_devices` | Services to run without their GPU, USB stick or other hardware | Yes |

A misspelled setting or an unknown service is an error, not ignored. The [`rehearse.yml` reference](docs/configuration.md) has an example and the exact rules for each.

## Applying an update

**Back up first.** `rehearse` doesn't make a backup and can't undo an update.

In a terminal, you answer `y` and then type the stack's name. Then `rehearse`:

1. Checks that the live containers and the Compose configuration are still the ones it rehearsed. If not, it applies nothing.
2. Points your local tags at the rehearsed images, so you get exactly those even if a newer one has come out.
3. Runs the `migrate` command on the live data, if you set one.
4. Runs `docker compose up` for the rehearsed services. Ctrl+C can't interrupt this step or the migration, because stopping halfway could leave the stack down.
5. Checks the live stack the same way as the copy, except that being busy is normal there.

You can also say no and update however you normally do. You may then get a newer image than the one you rehearsed.

## Automation

A script can rely on the exit code: only 0 means go ahead. Because `--apply` asks nothing in a script, make the backup first and stop if it fails:

```sh
#!/bin/sh
set -e
/usr/local/bin/back-up-my-stack   # your own backup script
rehearse my-stack --apply
```

To let another updater do the update:

```sh
rehearse my-stack && freshdock recreate <container>
```

Run it before [freshdock](https://docs.freshdock.dev/), not from its pre-update hook. The hook runs inside the old app container, which has no access to `rehearse` or Docker.

For anything more detailed, use the JSON report:

```sh
rehearse my-stack --json | jq '{result, reasons, not_tested}'
```

Within one `version` of the format, fields are only added. [All the fields](docs/usage.md#json) are listed in the usage guide.

## Safety and privacy

- **Live data** is only ever mounted read-only during a rehearsal, and no live container is changed, stopped or restarted.
- **The load on the server** is real. The copy runs beside the live stack, so there has to be enough memory for both. Postgres also writes its pending changes to disk when the copy starts, and a SQLite app in rollback-journal mode may briefly wait to write.
- **Your Compose configuration**, with its passwords, stays in memory and is passed to Docker through a pipe. It is never written to disk.
- **The copy's logs** are saved only if the result isn't safe, in `~/.local/state/dressrehearsal`. Only your user can read them, and the last 10 runs are kept. Known secrets are blanked out, but an app can log one that `rehearse` doesn't recognise, so read them before you share them.
- **There is no telemetry.** It contacts the registries of your images. The isolation test also tries to reach the internet from inside the copy's network, which has to fail.
- **Access to Docker** is as powerful as root on the server. `rehearse` needs it, as any Docker tool does.

## Troubleshooting

| Message | What to do |
|---|---|
| `started, but it has no health check` | Add a web check for that service |
| `the current version didn't work on the copy either` | Read the lines below it. Often the app needs the internet or a service outside the stack |
| `holds a Redis database` | List the service under `start_empty`, if the app can do without that data |
| `changed while being copied` | Try again at a quieter moment, or list files such as logs under `ignore_changes` |
| `was still working hard when time ran out` | Set a longer `timeout` |
| `gives a server error after it` | The app may need a `migrate` command |

[When the result isn't "safe"](docs/troubleshooting.md) covers the other messages.

## Development

`rehearse` is written in Go and runs the `docker` command for everything, so contexts, registry logins and Compose behave as they do for you.

| Path | What it holds |
|---|---|
| `cmd/rehearse` | The command, the report and the exit codes |
| `internal/stack` | Reads the live stack, finds the update, and refuses what can't be rehearsed |
| `internal/sandbox` | The isolated networks, the helper containers and clean-up |
| `internal/copier` | Copies files and SQLite databases, inside a helper container |
| `internal/rehearsal` | Runs both versions, decides the result and applies the update |
| `internal/docker` | Runs the `docker` command |

```
go test ./...
# These use the Docker on this machine:
CGO_ENABLED=0 go test -tags integration -timeout 20m -p 1 ./cmd/... ./internal/sandbox/
```

Run the second one on a development machine, not on a server you depend on. It tests one package at a time because each compares the state of the whole Docker host before and after.

Pull requests go to the `develop` branch. Read [the design](docs/design.md) first if you want to change how something is copied, isolated or decided. If you find a wrong "safe", please [open an issue](https://github.com/stacksandscripts/dressrehearsal/issues) with the report and the versions before and after.

## More documentation

- [Using `rehearse`](docs/usage.md): every step in detail, with a full report and the JSON format
- [`rehearse.yml` reference](docs/configuration.md): the rules for each setting
- [When the result isn't "safe"](docs/troubleshooting.md): what each message means
- [Design](docs/design.md): the decisions behind it, and what was tested

## License

[MIT](LICENSE)
