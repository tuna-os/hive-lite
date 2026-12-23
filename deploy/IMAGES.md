# Published images

The `Publish images` workflow publishes both images to GHCR on pushes to
`main`. Its first rollout uses the `testing` tag; each build also gets a
commit-specific tag. The workflow verifies each immutable digest with
`docker buildx imagetools inspect` and writes the digest-pinned references to
the run summary.

## Current digests

| Image | Reference | Built from |
|---|---|---|
| Daemon | `ghcr.io/tuna-os/hive-lite@sha256:7e0051a81424891858d2f43c3ce42af839e4d3bba258bb328b50503e9928a496` | `98becf0b2a1d` |
| Runner | `ghcr.io/tuna-os/hive-lite-runner@sha256:2d027d07a85b9172dd152924355ed2c3626656c4e4a4615ebcad2776d96502c8` | `98becf0b2a1d` |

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
you move to a new digest, update the table above, both configs, the
Runner image row in `HANDOFF.md` and the Deployment image below together.
Ensure the GHCR packages are public or configure registry credentials for both
the rootless Podman host and the Kubernetes namespace before pulling them.

To inspect an already published tag and read its digest:

```sh
docker buildx imagetools inspect ghcr.io/tuna-os/hive-lite:testing
docker buildx imagetools inspect ghcr.io/tuna-os/hive-lite-runner:testing
```

## Kubernetes Deployment template

The Deployment template is not in this repository. It is maintained in the
separate dotfiles repository, hanthor/dotfiles, under `home-k3s/hive-lite`, and
must be updated there.

Pinning the template is a separate operator step in hanthor/dotfiles, which
hive-lite's agents cannot edit. It is tracked in its own follow-up issue, not in
tuna-os/hive-lite#180. This repository cannot confirm whether the template is
pinned yet; check it there.

According to `HANDOFF.md`, the reef deploy timer builds the reef image itself
and rolls the Deployment to it, so the template pin does not select the running
image after a timer rollout. Edit the template only. Do not re-apply it just for
this pin, because that could replace the image the timer rolled out.

Set the image of the `hive-lite` container in the `hive-lite-reef` Deployment
to the daemon digest:

```yaml
image: ghcr.io/tuna-os/hive-lite@sha256:7e0051a81424891858d2f43c3ce42af839e4d3bba258bb328b50503e9928a496
```

Do not add or change `replicas` in that edit (see `HANDOFF.md`).
