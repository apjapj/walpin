# Releasing

A release is a version tag on GitHub. The workflow [`.github/workflows/release.yml`](../.github/workflows/release.yml) then publishes:

- a GitHub **pre-release** with `walpin_X.Y.Z_linux_{amd64,arm64}.tar.gz` (the binary, `LICENSE`, `NOTICE`, `README.md`) and `SHA256SUMS`, and, when GitHub has a macOS runner free, `walpin_X.Y.Z_darwin_arm64.tar.gz` with its own `.sha256` file;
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
| `binaries` | builds with cgo (the SQL parser is C) on a native runner for each of linux/amd64 and linux/arm64. Linux builds run on the oldest runner image so that the binary needs the oldest C library (the build tested here needs glibc 2.34 or newer). A native build is run once with `-version` |
| `release` | writes `SHA256SUMS`, the notes ([`dev/release/notes.sh`](../dev/release/notes.sh)) and creates the pre-release; only this job may write to the repository |
| `binary-macos` | after the release exists: builds darwin/arm64 and adds the archive and a `.sha256` file to it. For 0.45.0 GitHub gave the macOS job no runner, twice, and that cancelled the whole release; since then the release does not wait for it. If this job fails, run it again from the run's page to add the binary. This job has not run in this form yet |
| `image`, `image-manifest` | builds [`deploy/walpin/Dockerfile`](../deploy/walpin/Dockerfile) once per platform on a native runner, pushes by digest, then joins the two into one tag, `X.Y.Z` |

## After the release (by the maintainer)
- The first push of an image creates a **private** package. Make it public in the repository's package settings if you want anyone to pull it. walpin does not do that.
- Check from outside: download an archive, `sha256sum -c SHA256SUMS`, run `walpin -version`; `docker run --rm ghcr.io/apjapj/walpin:X.Y.Z -version`.
- Check who built it: `gh attestation verify walpin_X.Y.Z_linux_amd64.tar.gz -R apjapj/walpin` and
  `gh attestation verify oci://ghcr.io/apjapj/walpin:X.Y.Z -R apjapj/walpin`.

## Signed build provenance
The `release`, `binary-macos` and `image-manifest` jobs attest what they publish with
[`actions/attest-build-provenance`](https://github.com/actions/attest-build-provenance): a statement, signed through
Sigstore with the workflow run's own short-lived identity (no key is kept anywhere), that says which repository,
commit and workflow run built each archive, `SHA256SUMS` and the image. The archives are attested before the release
is created, so none is published without it. `gh attestation verify` checks a file or the image against it; a file
built elsewhere, or changed afterwards, fails.

## Undoing a release
Delete the GitHub release and the tag (`git push github :refs/tags/vX.Y.Z`), and delete the image version in the package settings. A tag that was already pulled by someone is not recalled: publish a new version instead.

## Not done
- The workflow first ran for 0.44.0.
- The attestation steps were added after 0.45.0 and **have not run**: the next tag is their first run. Releases up to 0.45.0 have checksums only, which prove the download was not damaged, not who built it.
- There is no SBOM, and no separate cosign signature beside the attestations.
- The action versions are pinned by major version, not by commit.
- Windows is not built. Neither is darwin/amd64 (Intel Macs): the proxy library, pg-proxy v0.2.0, uses `syscall.TCP_KEEPCNT`, which Go's `syscall` package does not define for that platform; the first run of the workflow failed on it. Use the container image there.
