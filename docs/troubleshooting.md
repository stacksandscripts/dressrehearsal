# When the result isn't "safe"

- [Failed](#failed)
- [Can't tell](#cant-tell), by message
- [The update was safe, but applying it wasn't smooth](#exit-code-3)
- [Something was left behind](#something-was-left-behind)

In every case except exit code 3, your live stack was not changed.

## Failed

The current version worked on the copy and the update didn't, so the update would probably break your stack.

1. Read the reason in the report, then the logs in the folder it names. There is one file for each container.
2. Look for the cause in the app's release notes. Common ones are a step you have to do by hand, a new required setting, or a version you can't skip.
3. Fix the Compose file or your data, and rehearse again. Until then, keep the old version in the Compose file, so that an unrelated `docker compose up` doesn't apply the update.

| Reason | What it often means |
|---|---|
| `db stopped with error code 1`, after changing the major version of Postgres | Postgres can't open the files of another major version. You need to dump the database and restore it into the new version, or use `pg_upgrade`. |
| `start page worked before the update, but gives a server error after it` | The app may need a separate migration command. Name it under [`migrate`](configuration.md#migrate). |
| `fails its health check` | The app started but doesn't work, or it needs the internet to become healthy. The copy has no internet access, but if that were the only cause, the current version would normally have failed too. |
| `fails its web check` | The page in your `rehearse.yml` changed or broke. If the new version only words the page differently, update the check. |

## Can't tell

Something stopped the rehearsal from proving anything. Find the message here.

### About checks

| Message | What to do |
|---|---|
| `started, but it has no health check` | Add a web check for that service under [`checks`](configuration.md#checks). |
| `the current version didn't work on the copy either` | The lines below it say what was wrong. Often the app needs the internet or a service outside the stack, such as a managed database, which a copy can't reach. If it is a web check, test its address: it needs the service name and the port inside the container. |
| `was still working hard when time ran out` | It may still be migrating your data. Give it a longer [`timeout`](configuration.md#timeout). |
| `time ran out before everything had worked for 1m0s` | Give it a longer [`timeout`](configuration.md#timeout), or read the logs to see why it keeps restarting. |
| `ran out of memory` | The server may not have room for the live stack and a copy at the same time, or the service's own limit is too low. |
| `the update emptied or removed the table …` | This can be a normal part of a migration. Check the release notes. If it is expected, back up and update by hand. |

### About the data

| Message | What to do |
|---|---|
| `holds a Redis database`, or MySQL, MariaDB or MongoDB | `rehearse` can only copy Postgres and SQLite databases. If the app can do without the data, as with a cache, list the service under [`start_empty`](configuration.md#start_empty). Otherwise, this stack can't be rehearsed yet. |
| `changed while being copied` | Try again at a quieter moment. For files that don't matter, such as logs, use [`ignore_changes`](configuration.md#ignore_changes). |
| `the app writes to it too often` | The SQLite database never paused long enough. Try again at a quieter moment. |
| `is a SQLite database mounted as a single file` | Mount its folder instead of the file. SQLite keeps recent changes in files beside the database, and those can't be seen this way. |
| `Postgres couldn't make a copy` | The user in `POSTGRES_USER` needs replication rights, which the official image gives it. Check `POSTGRES_PASSWORD` too, if you changed the password later. |
| `not enough disk space` | `rehearse` leaves a tenth of the disk or 5 GB free, whichever is more. Free some space, or use [`read_only`](configuration.md#read_only) for a big folder. |

### About the stack

| Message | What to do |
|---|---|
| `no running stack called …` | Start the stack, and check its name with `docker compose ls`. |
| `parts of … were started from different Compose files` | Run `docker compose up -d` the way you normally do, so that all of it uses the same files. |
| `has a container but is no longer in the Compose file` | Remove the leftover container. |
| `no other updates, but services built on this machine can't be checked for one` | A service with a `build:` section keeps its current image in a rehearsal, so there was nothing to test. |
| `runs as privileged`, `adds Linux capabilities`, `mounts /var/run/docker.sock`, `shares its network with the host`, and similar | A copy with these rights could reach the live system, so `rehearse` won't run one. There is no setting to allow it. |
| `uses hardware` | List the service under [`without_devices`](configuration.md#without_devices). |
| `its containers changed during the rehearsal`, `its Compose configuration changed` | Something changed the live stack in the meantime. Nothing was applied. Rehearse again. |

### About Docker

| Message | What to do |
|---|---|
| `couldn't reach Docker` | Check that Docker is running, and that you can run `docker ps` as this user. |
| `only Docker Engine on Linux is supported` | Docker Desktop doesn't work. |
| `Docker is on another machine` | Run `rehearse` on the server itself. |
| `needs a current Docker buildx plugin` | Install the package `docker-buildx-plugin`. |
| `not isolated`, `Docker is probably too old to isolate networks` | Update Docker Engine. `rehearse` won't start a copy that could reach real services. |
| `couldn't look up …` | The registry didn't answer. Check the image name, and `docker login` for a private image. Docker Hub also limits how often you can ask. |
| `rebuild it with CGO_ENABLED=0` | Build it with the command in [Install](usage.md#install). |

## Exit code 3

The rehearsal was safe, but applying the update went wrong.

- **`NOT APPLIED`:** the live stack wasn't changed. The report says why.
- **`APPLIED, BUT … HAS A PROBLEM`:** the live stack runs the update, or part of it. Look at `docker compose -p <stack> logs`. A copy can't show problems that involve the internet, other stacks or your reverse proxy.
- **The migration failed on the live stack:** the rest of the update wasn't applied, and the data may be partly migrated. The report names the container that holds the logs. Remove that container when you are done.

There is no automatic way back. If the update changed the data, going back means restoring your backup and putting the old version in the Compose file.

## Something was left behind

`rehearse` cleans up after itself, including after Ctrl+C or a crash. After a power failure, run:

```
rehearse --cleanup
```

It leaves a run alone if that may still be going, and says so.

## Reporting a problem

A wrong "safe" is the most serious bug this tool can have, so please [open an issue](https://github.com/stacksandscripts/dressrehearsal/issues) if you see one. Include the report, the versions before and after, and what `docker version` prints. Read the logs before you share them: known secrets are blanked out, but an app can log one that `rehearse` doesn't recognise.
