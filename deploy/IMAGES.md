# Published images

The `Publish images` workflow publishes both images to GHCR on pushes to
`main`. Its first rollout uses the `testing` tag; each build also gets a
commit-specific tag. The workflow verifies each immutable digest with
`docker buildx imagetools inspect` and writes the digest-pinned references to
the run summary.

To get the references to deploy after a successful main-branch run, copy the
two `image@sha256:...` values from that run's summary:

| Image | Purpose |
|---|---|
| `ghcr.io/tuna-os/hive-lite` | Daemon |
| `ghcr.io/tuna-os/hive-lite-runner` | Sandbox runner |

Use the runner reference in `[sandbox].image` in both `hive.toml` configs and
the daemon reference in the Kubernetes Deployment template. Keep the
`testing` tags for rollout validation; do not deploy mutable tags. Until a
successful publish produces real digests, the in-repository configs retain
their working `localhost/hive-lite-runner:poc` reference. After publishing,
replace it with the runner's digest-pinned reference from that run's summary.
The Kubernetes Deployment template is maintained in the separate dotfiles
repository and must be updated there.
Ensure the GHCR packages are public or configure registry credentials for both
the rootless Podman host and the Kubernetes namespace before pulling them.

To inspect an already published tag and read its digest:

```sh
docker buildx imagetools inspect ghcr.io/tuna-os/hive-lite:testing
docker buildx imagetools inspect ghcr.io/tuna-os/hive-lite-runner:testing
```
