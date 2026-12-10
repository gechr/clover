# Docker

The Docker provider tracks image tags from a container registry.

```dockerfile
# clover: provider=docker repository=redis constraint=minor
FROM redis:7.2.0
```

## Keys

| Key                                                                       | Description                                                                                              |
| ------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------- |
| `provider`                                                                | `docker`                                                                                                 |
| `repository`                                                              | The image repository (e.g. `redis`, `library/redis`, `team/app`). May carry an inline host (see below).  |
| `registry`                                                                | The registry host. Defaults to Docker Hub, so set it for other registries (e.g. `registry.example.com`). |
| `platform`                                                                | An `os/arch` (e.g. `linux/amd64`) to pin that platform's digest instead of the multi-arch index digest   |
| [`constraint`](constraints.md)                                            | How far the tag may move (`major`/`minor`/`patch`, or a semver range)                                    |
| [`include`](filtering.md)                                                 | Keep only matching tags (e.g. an `-alpine` variant)                                                      |
| [`exclude`](filtering.md)                                                 | Drop matching tags                                                                                       |
| [`prerelease`](prereleases.md)                                            | Allow or exclude prerelease tags                                                                         |
| [`cooldown`](cooldown.md)                                                 | Require a minimum age before a tag is eligible                                                           |
| [`track`](tracking.md)                                                    | Track a floating tag (e.g. `latest`, `nonroot`) instead of selecting a version                           |
| [`verify-identity`](verification.md#attestation-identity-verify-identity) | Signer certificate SAN glob or `/regex/` required for a digest pin's Sigstore attestation                |
| [`verify-issuer`](verification.md#attestation-identity-verify-identity)   | OIDC issuer URL for `verify-identity`; defaults to GitHub Actions                                        |

```dockerfile
# clover: provider=docker repository=team/app registry=registry.example.com constraint=minor
FROM registry.example.com/team/app:1.4.0
```

## The registry host

The host can live in `registry` or inline at the front of `repository`, whichever reads more naturally. A `repository` whose first segment looks like a host (it contains a `.` or `:`, or is `localhost`) is split automatically, so a `docker pull`-shaped reference needs no separate `registry`:

```dockerfile
# clover: provider=docker repository=ghcr.io/owner/app constraint=minor
FROM ghcr.io/owner/app:1.4.0
```

An explicit `registry` always wins, so a repository path that genuinely starts with a dotted segment can still be addressed by setting `registry`.

## Tag dates and cooldown

Docker Hub and public `quay.io` tags are listed through each site's web API, which dates every tag with the time it was assigned to its current image, so [`cooldown`](cooldown.md) applies to them. Re-pushing, moving or restoring a tag resets its date. Other registries are listed through the OCI registry API, which carries no dates, so a marker with a cooldown on one of them is skipped with a warning.

The Quay API is read anonymously, so a private `quay.io` repository falls back to the registry API with your `docker login` credentials. Its tags still resolve, but undated.

## Pinning a platform's digest

By default a digest pin resolves the multi-arch *index* digest, so the pin works on every architecture that pulls it. Set `platform` to pin one platform's manifest digest instead, the one `docker pull --platform <os/arch>` would resolve.

```dockerfile
# clover: provider=docker repository=redis platform=linux/amd64 constraint=minor
FROM redis:7.2.0@sha256:0000000000000000000000000000000000000000000000000000000000000000
```

Leave `platform` unset for the index digest. It is opt-in and never inferred from the host running Clover.

If the digest must carry a Sigstore attestation, prefer the default index digest. Publishers usually attest the index rather than every platform manifest, so `platform` combined with [`verify-identity`](verification.md#attestation-identity-verify-identity) normally fails closed unless the publisher attests both.

## Tracking a floating tag

A tag like `latest` or `nonroot` does not change name, but the digest it points at drifts. Use [`track`](tracking.md) to keep the digest pin fresh while leaving the tag text alone, and [`value=sha256`](checksums.md) to render the digest. [Auto-detection](auto.md) infers `track` on its own for a digest-pinned image whose tag is a floating name, so a bare [`@clover`](auto.md#the-clover-shorthand) covers this case too.

<!-- clover-lint-skip -->

```dockerfile
# clover: provider=docker track=*
FROM redis:latest@sha256:0000000000000000000000000000000000000000000000000000000000000000
```
