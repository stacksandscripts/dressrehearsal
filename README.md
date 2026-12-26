<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/logo-dark.svg">
    <img src="docs/images/logo-light.svg" alt="Dress Rehearsal" width="360">
  </picture>
</h1>

**Try the update before it goes live.**

`rehearse` tests a Docker Compose update on a copy of your stack and its data, before the live stack is touched. Then it tells you whether the update is safe, failed, or it can't tell.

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

## Why

Most updaters change the live app first, and go back to the old version if the new one won't start. That doesn't help if the new version has already changed your database: the old one may no longer be able to read it. `rehearse` lets that happen on a copy instead.

It is for anyone running Docker Compose on a single Linux server, at home or in the cloud.

> **Early development.** It has been tried on throwaway installs of real apps, but not yet over time on servers people depend on. Keep backups.

## How it works

1. It finds what the update would change, and downloads the new images without touching your tags.
2. It builds a network that is cut off from the internet, your server and your other containers, and proves that it is. The copy can't send real emails or webhooks.
3. It copies the data. Your live data is mounted read-only, and databases are copied with their own backup tools while the app keeps running.
4. It starts the **current** version on the copy, to make sure that the copy is a fair test.
5. It starts the **update** on the same copy, so that real migrations run on your real data, and checks that everything works.
6. It removes the copy and reports. Your live stack only changes if you then choose to apply the update.

## Quick start

You need Docker Engine on Linux with its Compose and buildx plugins, and [Go](https://go.dev/dl/) 1.26 or newer to build it.

```
git clone https://github.com/stacksandscripts/dressrehearsal
cd dressrehearsal
CGO_ENABLED=0 go build ./cmd/rehearse
sudo install rehearse /usr/local/bin/
```

Then change the version in your stack's Compose file as usual, but don't run `docker compose up`. Rehearse it instead, with the stack's name from `docker compose ls`:

```
rehearse <stack>
```

After a safe result, it asks whether to apply the update. Make a backup before you say yes, because there is no automatic way back.

## What the result means

| Result | Exit code | Meaning |
|---|---|---|
| **SAFE** | 0 | The update worked on a copy of your data |
| **FAILED** | 1 | The current version worked on the copy, and the update didn't |
| **CAN'T TELL** | 2 | It couldn't prove either, and says why |

It prefers "can't tell" to a wrong "safe". The most common reason is an app without a health check. A few lines in [`rehearse.yml`](docs/configuration.md#checks) fix that.

"Safe" is not a promise that every feature works. The report lists what wasn't tested, which always includes anything that needs the internet. One known gap: an app that reports as healthy while it is still migrating can be missed if the migration uses little processor time, for example because it is waiting on a slow disk.

## What it can rehearse

| | |
|---|---|
| **Works** | One Linux server, Postgres, SQLite and ordinary files |
| **Works without its data** | A Redis cache or another service whose data you can lose, if you [say so](docs/configuration.md#start_empty) |
| **Can't tell** | Data in MySQL, MariaDB, MongoDB or a managed cloud database. Services that are privileged, use the host's network or can control Docker |
| **Not supported** | Docker Desktop, Swarm, Kubernetes, more than one server |

## Documentation

- [Using `rehearse`](docs/usage.md): commands, the report, applying an update, scripts and JSON
- [`rehearse.yml` reference](docs/configuration.md): web checks, migration commands, and data that can't be copied
- [When the result isn't "safe"](docs/troubleshooting.md): what each message means and what to do
- [Design](docs/design.md): how it works inside, and why

## Development

```
go test ./...
# These use the Docker on this machine:
CGO_ENABLED=0 go test -tags integration -timeout 20m -p 1 ./cmd/... ./internal/sandbox/
```

Pull requests go to the `develop` branch.
