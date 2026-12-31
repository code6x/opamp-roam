# Releases

[release-please](https://github.com/googleapis/release-please) keeps one release pull request open. It holds the next
version and the notes, made from the titles of the merged pull requests. **To release, merge it.** Only the owner does
this.

The workflow `release.yml` then makes the tag and a draft release, builds the program for Linux (amd64 and arm64), signs
the files with an attestation, checks them, and publishes the release. Published releases are immutable.

| Title of the pull request | Next version before 1.0 |
|---|---|
| `feat: ...` or `feat!: ...` | 0.X+1.0 |
| `fix: ...`, `perf: ...`, `security: ...`, `docs: ...`, `revert: ...` | 0.X.Y+1 |
| `chore`, `ci`, `test`, `refactor`, `build`, `style` | no release |

When a job fails, the release stays a draft and nobody sees it. For a network problem use **Re-run failed jobs**. Else fix
it in a pull request and release the next version.

## Check a download

```sh
gh attestation verify opamp-roam_VERSION_linux_amd64.tar.gz --repo code6x/opamp-roam \
  --cert-identity https://github.com/code6x/opamp-roam/.github/workflows/release.yml@refs/heads/main \
  --deny-self-hosted-runners
```

## Setup, once

The organization's release App (Contents and Pull requests: read and write) is installed on this repository. Its Client ID
is the variable `RELEASE_APP_CLIENT_ID`. A key of its own for this repository is the secret `RELEASE_APP_PRIVATE_KEY` of
the environment `release`, which only `main` can use. The variable `RELEASE_APP_KEY_FINGERPRINT` says which key that is.
Until then the release job is skipped.
