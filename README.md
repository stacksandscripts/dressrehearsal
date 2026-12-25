# Dress Rehearsal

Try the update before it goes live.

`rehearse <stack>` will test a Docker Compose update on a copy of the stack and its data before the live stack is touched. It is for anyone running Docker Compose on a single Linux server, at home or in the cloud.

**Early development.** So far it finds the update, says whether the stack can be rehearsed, and proves that a copy would be cut off from the network. It does not run the rehearsal yet. [The design](docs/design.md) explains where it is going.

## Try it

You need Go, and Docker Engine on Linux with its Compose and buildx plugins.

```
CGO_ENABLED=0 go build ./cmd/rehearse
./rehearse <stack>
```

`<stack>` is a name from `docker compose ls`, or a path to the Compose file of a running stack. Your live stack is never changed. If there is an update, the tool creates a few temporary containers and networks and removes them again. If a run is cut short by a power failure, `./rehearse --cleanup` removes what it left.

| Exit code | Meaning |
|---|---|
| 0 | Nothing to update, or `--cleanup` succeeded |
| 2 | Can't tell. Until rehearsals work, this includes every stack that has an update. |

## Tests

```
go test ./...
# These use the Docker on this machine:
CGO_ENABLED=0 go test -tags integration -p 1 ./cmd/... ./internal/sandbox/
```
