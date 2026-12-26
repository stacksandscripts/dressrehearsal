# `rehearse.yml` reference

Most stacks don't need this file. Add one when `rehearse` asks for it, or when you want a stricter check.

Put it beside the stack's Compose file, named exactly `rehearse.yml`. If the stack uses several Compose files, it goes beside the first one. Every setting is optional. A misspelled setting or an unknown service gives "can't tell" instead of being ignored.

| Setting | Use it when |
|---|---|
| [`checks`](#checks) | A service has no health check, or you want to test a particular page |
| [`migrate`](#migrate) | The app needs a separate command to migrate its data |
| [`timeout`](#timeout) | Starting or migrating takes more than 10 minutes |
| [`start_empty`](#start_empty) | A service only holds data you can lose, such as a Redis cache |
| [`read_only`](#read_only) | A folder is too big to copy |
| [`ignore_changes`](#ignore_changes) | Files such as logs change while they are being copied |
| [`without_devices`](#without_devices) | A service uses hardware, such as a GPU or USB stick |

The last four make the rehearsal less complete, so the report repeats them under "Not tested". A result can still be "safe" with them.

## `checks`

A web request that has to work both before and after the update. You can add one for each service.

```yaml
checks:
  app:
    http: http://app:8080/login
    status: 200
    contains: "Sign in"
```

- `http` is the address as another container in the stack would use it: the **service name** and the port **inside the container**, not the published port. `localhost` won't work. `https` works too, with any certificate.
- `status` is the expected status code. The default is 200. Redirects aren't followed, so either check the final page or expect the redirect's own status, such as 302.
- `contains` is text that has to be in the page as the server sends it. Text that JavaScript adds later isn't there.

A good check opens a page that needs the database. One that only shows the process is running can pass while the app is broken.

An updated service needs one of these for a "safe" result: a health check in the image or the Compose file, a web check here, finishing without an error if it is a one-time job, or being a Postgres server whose tables can be read after the update.

## `migrate`

Many apps migrate their data when they start, and need nothing here. Use this for an app whose update instructions tell you to run a command, such as `docker compose run app npm run migrate`.

```yaml
migrate:
  service: app
  command: [npm, run, migrate]
```

- `service` is the service whose image and settings the command uses. It can be an optional one, behind a Compose profile.
- `command` is the command as a list. Leave it out to use the service's own.

It works like `docker compose run <service> <command>`:

1. The updated versions of what the service lists under `depends_on` start. If the command needs the database, the database has to be listed there.
2. The command runs. If it fails, so does the update.
3. The rest of the update starts.

> **Applying the update also runs this command on your live data**, while the old version of the app is still running. If it fails there, the rest of the update isn't applied, but the data may be partly migrated. Have a backup.

## `timeout`

```yaml
timeout: 30m
```

How long each version gets to start and pass its checks. The migration command gets the same time of its own. The default is `10m`. Write a number with a unit, such as `90s`, `30m` or `1h`.

If the updated copy is still working hard after it starts, it may be migrating your data, so `rehearse` waits for that to settle within this time. A longer timeout doesn't slow down an update that finishes sooner.

## `start_empty`

```yaml
start_empty: [cache]
```

Services whose stored data doesn't matter. Their volumes, and the folders they write to, start empty in the copy. Read-only mounts and single files, such as a configuration file, are still copied.

This is the way to rehearse a stack with Redis or another database that `rehearse` can't copy, **if the app can do without that data**. Some apps keep queues, sessions or settings in Redis. The update isn't tested against any of that.

Storage that an unlisted service also uses can't start empty.

## `read_only`

```yaml
read_only:
  - /srv/photos
```

Folders on the server that the copy reads directly instead of getting its own copy. The copy can't write to them, so an app that has to write there may fail in the rehearsal.

Use the full path on the server, not the path in the container. It has to be a folder that the Compose file mounts, or one above it. A folder that holds a socket or device is refused. Named volumes can't be listed here.

## `ignore_changes`

```yaml
ignore_changes:
  - app:/data/logs
```

`rehearse` stops with "can't tell" if a file changes while it is being copied, because a half-changed copy proves nothing. List files or folders here if that doesn't matter for them, such as logs. The format is `service:/path`, with the path inside the container.

**Don't list the files of a database.** The copy could be damaged, and the result would mean nothing. SQLite databases never need this, because they are copied with SQLite's own backup method.

## `without_devices`

```yaml
without_devices: [transcoder]
```

Services to run without their hardware, because the live stack may be using it. Whatever needs the hardware isn't tested.

## A full example

```yaml
start_empty: [cache]
read_only:
  - /srv/photos
ignore_changes:
  - app:/data/logs
without_devices: [transcoder]
checks:
  app:
    http: http://app:8080/login
    contains: "Sign in"
migrate:
  service: app
  command: [npm, run, migrate]
timeout: 30m
```
