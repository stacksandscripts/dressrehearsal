# Using `rehearse`

- [Install](#install)
- [Prepare the update](#prepare-the-update)
- [Rehearse it](#rehearse-it)
- [Read the report](#read-the-report)
- [Apply the update](#apply-the-update)
- [Use it in a script](#use-it-in-a-script)
- [Logs and privacy](#logs-and-privacy)
- [Remove it](#remove-it)

## Install

You need:

- Docker Engine on Linux, with its Compose and buildx plugins. Docker Desktop doesn't work.
- Permission to use Docker: `docker ps` has to work as the user who runs `rehearse`.
- [Go](https://go.dev/dl/) 1.26 or newer, to build it. There are no ready-made downloads yet.
- Free disk space for a copy of the stack's data and the new images. `rehearse` stops before it leaves less than a tenth of the disk, or 5 GB, free.

```
git clone https://github.com/stacksandscripts/dressrehearsal
cd dressrehearsal
CGO_ENABLED=0 go build ./cmd/rehearse
sudo install rehearse /usr/local/bin/
```

`CGO_ENABLED=0` matters: without it, the program can't run inside its own test containers and stops with an error.

## Prepare the update

Change the version in your Compose file, but **don't run `docker compose up` or `docker compose pull`**:

```yaml
image: louislam/uptime-kuma:2   # was :1
```

If you use a tag that moves, such as `latest`, there is nothing to edit. `rehearse` asks the registry whether it has a newer image.

The update is the difference between what is running now and what the Compose file says. Other edits to the file count too, because applying the update would also apply them.

## Rehearse it

```
rehearse <stack>
```

`<stack>` is a name from `docker compose ls`, or a path to the Compose file of a running stack. The stack has to be running.

Expect it to take at least two to three minutes, plus the time to download images and copy the data. Both versions have to work for a full minute without a restart, and a big migration takes longer. The live stack keeps running throughout.

Press Ctrl+C at any time to stop. The copy is removed.

| Command | What it does |
|---|---|
| `rehearse <stack>` | Rehearses. In a terminal, it offers to apply a safe update. |
| `rehearse <stack> --apply` | Rehearses, then applies the update if the result is safe. |
| `rehearse <stack> --json` | Prints the report as JSON. |
| `rehearse --cleanup` | Removes what an interrupted run left behind. |

## Read the report

This is a real report. It is for listmonk, a newsletter app, after changing its database from Postgres 17 to 18:

```
$ rehearse listmonk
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
  Data copied: 50.0 MB, from 02:20:43 to 02:20:44
  Not tested:
    - anything that needs the internet or a feature the checks don't use
  Logs from the copy: /home/me/.local/state/dressrehearsal/71241561589a
    Known secrets are hidden, but read them before you share them.
  Your live stack was not changed.
```

`app` failed only because `db` did, and the log of `db` says why. Postgres 18 can't use the data of Postgres 17 as it is.

- **The list at the top** shows what the update would change for each service.
- **The steps** show how far the rehearsal got. The current version runs first. If that doesn't work on the copy, the copy isn't a fair test and the result is "can't tell".
- **Not tested** lists what the result doesn't cover. Read it, even when the result is "safe".

| Result | Meaning | What to do |
|---|---|---|
| **SAFE** | The update worked on a copy of your data, and something showed that each updated service works | Back up, then apply it |
| **FAILED** | The current version worked on the copy, and the update didn't | Don't update yet. See [Failed](troubleshooting.md#failed) |
| **CAN'T TELL** | The rehearsal couldn't prove either | Don't treat it as safe. See [Can't tell](troubleshooting.md#cant-tell) |

"Nothing to update" means that the running stack already matches the Compose file and the registry.

## Apply the update

**Make a backup first.** `rehearse` doesn't make one, and there is no automatic way back.

In a terminal, a safe result ends with a question. Answer `y`, then type the stack's name:

```
Apply this update to the live stack now? [y/N] y

This changes the live stack, not the copy: uptime-kuma.
There is no automatic way back, so make sure you have a backup.
Type the stack's name (uptime-kuma) to apply the update: uptime-kuma

Applying it to the live stack. This can't be interrupted.
  ✓ the update is on the live stack (5s)
  ✓ the live stack works (1m9s)

APPLIED: uptime-kuma runs the update, and it works.
```

It applies exactly the images that were rehearsed, even if a newer one has come out since, and then checks the live stack. If the stack or its Compose configuration changed during the rehearsal, it applies nothing.

If `rehearse.yml` has a [`migrate`](configuration.md#migrate) command, applying the update also runs that on your live data.

If you update some other way instead, such as with `docker compose up -d` or an updater, you may get a newer image than the one you rehearsed.

## Use it in a script

`rehearse` works with any scheduler or updater that can look at an exit code. Only 0 means go ahead.

| Exit code | Meaning |
|---|---|
| 0 | Safe, nothing to update, or `--cleanup` succeeded. In a terminal, this includes a safe update that you chose not to apply |
| 1 | Failed |
| 2 | Can't tell, including any error in the tool itself |
| 3 | Safe, but the update wasn't applied, or the live stack has a problem since |

**Without `--apply`, a script only rehearses.** With `--apply`, or with `--json --apply` anywhere, **a safe update is applied without asking**. So make the backup before that, and stop if the backup fails:

```sh
#!/bin/sh
set -e
/usr/local/bin/back-up-my-stack   # your own backup script
rehearse my-stack --apply
```

With `set -e`, the script ends with the exit code of `rehearse`, so your scheduler sees anything other than 0 as a failure.

To rehearse first and let another tool do the update, such as [freshdock](https://docs.freshdock.dev/):

```
rehearse my-stack && freshdock recreate <container>
```

Don't call it from freshdock's own pre-update hook. That runs inside the old app container, which has no access to `rehearse` or Docker.

### JSON

`--json` prints one report on standard output, and progress on standard error.

```json
{
  "version": 1,
  "stack": "listmonk",
  "result": "safe",
  "exit_code": 0,
  "reasons": [],
  "not_tested": [
    "anything that needs the internet or a feature the checks don't use"
  ],
  "services": [
    {
      "name": "app",
      "old_image": "listmonk/listmonk:v4.1.0",
      "new_image": "listmonk/listmonk:v6.2.0",
      "old_version": "sha256:e14920d4e340ddaf5fc12ac6fe7e1a66277544427a58ad874171a17c3cfd83bd",
      "new_version": "sha256:f535d59e14991337a9f2d570273685378ae86b0d7698c3e00da444e3bc205286",
      "image_changed": true,
      "settings_changed": true,
      "added": false,
      "built_locally": false
    },
    {
      "name": "db",
      "old_image": "postgres:17-alpine",
      "new_image": "postgres:17-alpine",
      "old_version": "sha256:84962f84a57fd2e6333de040999ad81cb6497e10bbf428579955fec06c5db325",
      "new_version": "sha256:84962f84a57fd2e6333de040999ad81cb6497e10bbf428579955fec06c5db325",
      "image_changed": false,
      "settings_changed": false,
      "added": false,
      "built_locally": false
    }
  ],
  "notes": [],
  "copied": [
    {
      "source": "volume listmonk_db",
      "started_at": "2026-12-26T02:26:38Z",
      "finished_at": "2026-12-26T02:26:38Z"
    }
  ],
  "copied_bytes": 83751640,
  "started_at": "2026-12-26T02:26:32Z",
  "finished_at": "2026-12-26T02:30:18Z",
  "applied": true,
  "apply_problems": []
}
```

| Field | Meaning |
|---|---|
| `version` | Version of this format. Within a version, fields are only added. |
| `result` | `safe`, `failed`, `cant_tell` or `nothing_to_update` |
| `exit_code` | The same as the program's exit code |
| `reasons` | Why the result isn't `safe` |
| `not_tested` | What the result doesn't cover |
| `services` | What the update changes. Services with a `build:` section have `built_locally` set, and their rebuild isn't checked. |
| `migration` | The service whose migration command runs, if there is one |
| `notes` | Other remarks, such as variables that the Compose file uses but that aren't set |
| `copied`, `copied_bytes` | What was copied and when, and its size |
| `logs` | The folder with the copy's logs, if they were saved |
| `applied` | Whether the live stack was updated. Check `apply_problems` too, because it can be `true` when something went wrong. |
| `apply_problems` | What went wrong while applying the update |

If the command line itself is wrong, there is no JSON, and the exit code is 2.

## Logs and privacy

If the result isn't "safe", the logs of the copy are saved in `~/.local/state/dressrehearsal`, or in `$XDG_STATE_HOME/dressrehearsal` if that is set. Only your user can read them. The 10 most recent runs are kept.

Known secrets, such as passwords in your Compose file, are blanked out. An app can still log a secret or personal data that `rehearse` doesn't recognise, so read the logs before you share them.

`rehearse` has no telemetry. It contacts only the registries of your images. While it tests that the copy is cut off, it also tries to reach the internet from inside the copy's network, which has to fail.

## Remove it

```
rehearse --cleanup
sudo rm /usr/local/bin/rehearse
rm -r ~/.local/state/dressrehearsal
```

Delete any `rehearse.yml` you added. Nothing else is installed.
