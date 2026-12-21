# Published images

The `Publish images` workflow publishes both images to GHCR on pushes to
`main`. Its first rollout uses the `testing` tag; each build also gets a
commit-specific tag. The workflow verifies each immutable digest with
`docker buildx imagetools inspect` and writes the digest-pinned references to
the run summary.

## Current digests

| Image | Reference | Built from |
|---|---|---|
| Daemon | `ghcr.io/tuna-os/hive-lite@sha256:ab661908691747f1d2fbcf48b28e0a409c20d68aba2a490f8972faf1506f4dd8` | `45344545208c` |
| Runner | `ghcr.io/tuna-os/hive-lite-runner@sha256:8b0122d3353ba6bba292666a96cda36b9ee66131b27a74433e1cb4c6b209361b` | `d983e07752d8` |

## Updating the digests

To get the references to deploy after a successful main-branch run, copy the
two `image@sha256:...` values from that run's summary:

| Image | Purpose |
|---|---|
| `ghcr.io/tuna-os/hive-lite` | Daemon |
| `ghcr.io/tuna-os/hive-lite-runner` | Sandbox runner |

Use the runner reference in `[sandbox].image` in both `hive.toml` configs and
the daemon reference in the Kubernetes Deployment template. Keep the
`testing` tags for rollout validation; do not deploy mutable tags. When
you move to a new digest, update the table above, both configs and the
Runner image row in `HANDOFF.md` together.
The Kubernetes Deployment template is maintained in the separate dotfiles
repository and must be updated there.
Ensure the GHCR packages are public or configure registry credentials for both
the rootless Podman host and the Kubernetes namespace before pulling them.

To inspect an already published tag and read its digest:

```sh
docker buildx imagetools inspect ghcr.io/tuna-os/hive-lite:testing
docker buildx imagetools inspect ghcr.io/tuna-os/hive-lite-runner:testing
```
