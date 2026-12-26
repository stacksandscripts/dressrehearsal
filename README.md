# Dress Rehearsal

Try the update before it goes live.

`rehearse <stack>` tests a Docker Compose update on a copy of the stack and its data before the live stack is touched. It is for anyone running Docker Compose on a single Linux server, at home or in the cloud.

**Early development.** It copies the stack's files, SQLite databases and Postgres databases into a place that is cut off from the network, runs the current version there, then the update, and says whether that worked. If it did, it can apply the update. It has only been used on test stacks so far, so keep backups. [The design](docs/design.md) explains where it is going.

## Try it

You need Go, and Docker Engine on Linux with its Compose and buildx plugins.

```
CGO_ENABLED=0 go build ./cmd/rehearse
./rehearse <stack>
```

`<stack>` is a name from `docker compose ls`, or a path to the Compose file of a running stack. Your live stack is only changed if you say so: after a "safe" result in a terminal, it asks whether to apply the update, and you confirm by typing the stack's name. `--apply` skips the first question. In a script, it applies a safe update without asking. It applies exactly the images that were rehearsed, then checks the live stack. There is no automatic way back.

If there is an update, the tool copies the stack's data into temporary volumes, then removes them again. It stops first if that would leave the disk less than a tenth, or 5 GB, free. If a run is cut short by a power failure, `./rehearse --cleanup` removes what it left.

| Exit code | Meaning |
|---|---|
| 0 | Safe, nothing to update, or `--cleanup` succeeded |
| 1 | Failed: the current version worked on the copy, and the update didn't |
| 2 | Can't tell, and why |
| 3 | Safe, but the update wasn't applied, or the live stack has a problem since |

If the result isn't "safe", the copy's logs are saved in `~/.local/state/dressrehearsal`. Known secrets are blanked out, but read them before you share them. `--json` prints the report as JSON.

If a service's start page works before the update, it has to work after it too. That can show a problem that a health check misses, but an updated service still needs a health check for a "safe" result. If it has none, add a web check in `rehearse.yml`, beside the Compose file:

```yaml
checks:
  app:
    http: http://app:8080/login
    contains: "Sign in"
```

Some apps don't migrate their data when they start, but need a command for it, such as `docker compose run app npm run migrate`. Name it, and it runs on the copy before the updated app starts. **Applying the update then also runs it on the live data.**

```yaml
migrate:
  service: app
  command: [npm, run, migrate]
```

If the updated copy is still working hard after it starts, it may be migrating your data, so the tool waits up to 10 minutes for that to settle. `timeout: 30m` in the same file gives a big migration longer.

[The design](docs/design.md#rehearseyml) lists what else can go in that file.

## Tests

```
go test ./...
# These use the Docker on this machine:
CGO_ENABLED=0 go test -tags integration -timeout 20m -p 1 ./cmd/... ./internal/sandbox/
```
