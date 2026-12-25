# Dress Rehearsal

Try the update before it goes live.

`rehearse <stack>` will test a Docker Compose update on a copy of the stack and its data before the live stack is touched. It is for anyone running Docker Compose on a single Linux server, at home or in the cloud.

**Early development.** So far it finds the update and says whether the stack can be rehearsed. It does not run the rehearsal yet. [The design](docs/design.md) explains where it is going.

## Try it

You need Go, and Docker Engine on Linux with its Compose and buildx plugins.

```
go build ./cmd/rehearse
./rehearse <stack>
```

`<stack>` is a name from `docker compose ls`, or a path to the Compose file of a running stack. Nothing is downloaded or changed.

| Exit code | Meaning |
|---|---|
| 0 | Nothing to update |
| 2 | Can't tell. Until rehearsals work, this includes every stack that has an update. |

## Tests

```
go test ./...
go test -tags integration ./cmd/...   # uses the Docker on this machine
```
