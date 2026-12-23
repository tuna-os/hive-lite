# hive-lite

An AI software factory in one Go binary. Code decides, agents work.

```mermaid
flowchart LR
    triage([triage]) --> worker([worker]) --> CI --> reviewer([reviewer]) --> merge
    CI -->|red| worker
    reviewer -->|request changes| worker
    worker -.->|stuck| decider([decider])
    decider -->|rules| worker
    decider -->|escalates| you
```

## Run

```sh
go build -o hive-lite .
./hive-lite init
./hive-lite run
./hive-lite status
```

`init` writes `hive.toml`. `./hive-lite` lists every command.

## Your queue

Items labelled `needs_human` wait for you:

- Comment to answer. The decider acts on it.
- Remove the label to try again.
- Agents posting from your account add `<!-- hive-lite:agent-note -->`.

## Input files

A ruling can give the worker files from CI runs and releases of managed repositories (`input_files`).
The worker gets their paths, read-only and outside the checkout. It gets no token.

- An artifact is unpacked. A release asset stays as it is, also when it is an archive.
- It needs `sandbox.engine` `podman` or `kube`. `local` cannot keep the files read-only, so hive-lite refuses the ruling.
- The limit for each ruling is 512 MiB and 5000 files, counted unpacked. The artifact downloads have their own limit of 576 MiB compressed.
- Empty directories in an artifact are left out.
- `claude` agents can open the PNG files as images. For other agents it depends on their file tool.

## Find it

| Topic | File |
|---|---|
| Control loop | `governor.go`, `item_step.go` |
| Agents | `triage.go`, `worker.go`, `reviewer.go`, `decider.go` |
| Rulings and escalation | `rulings.go`, `escalation.go` |
| Merge gate | `merge_gate.go`, `quorum.go` |
| Input files | `inputs.go` |
| GitHub | `forge.go`, `checks.go`, `github.go` |
| Sandbox and proxy | `sandbox.go`, `proxy.go` |
| Settings | `config.go` |
| Deployment | `deploy/` |
| Outside agents | [CONNECT-AN-AGENT.md](CONNECT-AN-AGENT.md) |

## Test

```sh
go test -race -timeout 25m ./...
```
