# Releasing

A release is a version tag on GitHub. The workflow [`.github/workflows/release.yml`](../.github/workflows/release.yml) then publishes:

- a GitHub **pre-release** with `walpin_X.Y.Z_linux_{amd64,arm64}.tar.gz` and `walpin_X.Y.Z_darwin_arm64.tar.gz` (the binary, `LICENSE`, `NOTICE`, `README.md`) and `SHA256SUMS`;
- a container image `ghcr.io/apjapj/walpin:X.Y.Z` for `linux/amd64` and `linux/arm64`.

There is **no `latest` tag** of the image and no moving tag: a version is the only way to name it. The release notes start with "Early software. Not yet for production use."
The release is marked a pre-release for the same reason.

## Before tagging
1. `VERSION`, `CHANGELOG.md` (a `## X.Y.Z - date` section) and the README's version line all say the new version (the project rule: every change bumps all three).
2. `dev/vulncheck.sh` reports nothing (it runs `govulncheck` in the development container; a finding in the standard library is fixed by raising the `toolchain` line in `go.mod` and the two Dockerfiles). The workflow does not run it.
3. `dev/test-all.sh` passes. The workflow runs it again and stops if it fails.
4. The change is on GitHub, through the maintainer's public-history procedure (not documented in this repository): a clean history with the public identity, no automated-author trailers, a secret scan, and
   `git diff main public-main` empty. **The tag must be made on the commit as it is on GitHub**: the hashes on the private forge differ.

## Tagging (by the maintainer)
```bash
git checkout public-main && git pull github main      # the commit that is on GitHub
git tag -a vX.Y.Z -m "walpin X.Y.Z"
git push github vX.Y.Z                                 # this starts the workflow
```
The workflow refuses a tag that is not `v` plus the `VERSION` file, or that has no changelog section ([`dev/release/check-version.sh`](../dev/release/check-version.sh)).

## What the workflow does
| Job | What |
|---|---|
| `check` | the tag matches `VERSION` and `CHANGELOG.md`; `dev/test-all.sh` |
| `binaries` | builds with cgo (the SQL parser is C) on a native runner for each of linux/amd64, linux/arm64, darwin/arm64. Linux builds run on the oldest runner image so that the binary needs the oldest C library (the build tested here needs glibc 2.34 or newer). A native build is run once with `-version` |
| `release` | writes `SHA256SUMS`, the notes ([`dev/release/notes.sh`](../dev/release/notes.sh)) and creates the pre-release; only this job may write to the repository |
| `image`, `image-manifest` | builds [`deploy/walpin/Dockerfile`](../deploy/walpin/Dockerfile) once per platform on a native runner, pushes by digest, then joins the two into one tag, `X.Y.Z` |

## After the release (by the maintainer)
- The first push of an image creates a **private** package. Make it public in the repository's package settings if you want anyone to pull it. walpin does not do that.
- Check from outside: download an archive, `sha256sum -c SHA256SUMS`, run `walpin -version`; `docker run --rm ghcr.io/apjapj/walpin:X.Y.Z -version`.

## Undoing a release
Delete the GitHub release and the tag (`git push github :refs/tags/vX.Y.Z`), and delete the image version in the package settings. A tag that was already pulled by someone is not recalled: publish a new version instead.

## Not done
- The workflow has **not run**: the first tag is its first run. The steps that can run in a container (check-version, notes, the Linux/amd64 build, packaging, checksums) were run locally, and the image was built for linux/amd64 from the Dockerfile and run (`-version`, user `walpin` uid 10001, `init` of a SQLite store in `/var/lib/walpin`, 165 MB); the macOS and arm64 builds, the registry login, push by digest, manifest merge and the linux/arm64 image were not.
- Binaries and the image are **not signed**, and there is no build provenance attestation. Checksums only prove the download was not damaged, not who built it. Signing (for example cosign keyless, or GitHub's artifact attestations) is an open choice.
- The action versions are pinned by major version, not by commit.
- Windows is not built. Neither is darwin/amd64 (Intel Macs): the proxy library, pg-proxy v0.2.0, uses `syscall.TCP_KEEPCNT`, which Go's `syscall` package does not define for that platform; the first run of the workflow failed on it. Use the container image there.
