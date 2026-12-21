# Container images and releases

Release images are published to `ghcr.io/xerxist/omni-infra-provider-vsphere` for `linux/amd64` and `linux/arm64`.
Each [GitHub release](https://github.com/xerxist/omni-infra-provider-vsphere/releases) lists the image digest; deploy `image@sha256:<digest>` rather than a mutable tag.
Verify the signed build provenance with:

```shell
gh attestation verify oci://ghcr.io/xerxist/omni-infra-provider-vsphere@sha256:<digest> --repo xerxist/omni-infra-provider-vsphere
```

[`.github/workflows/release.yml`](../.github/workflows/release.yml) runs `go vet`, `go test` and `govulncheck` in the pinned builder image on every push and pull request.
Pull requests and `main` pushes then build both platforms and smoke-test the image without publishing.
Pushing a tag `vMAJOR.MINOR.PATCH[-prerelease]` that points to a commit on `main` publishes the image, attests it and creates the GitHub release:

```shell
git tag -a v1.0.0 -m v1.0.0
git push origin v1.0.0
```

[Renovate](https://docs.renovatebot.com/) ([`renovate.json`](../renovate.json)) opens weekly PRs for Go modules, pinned actions, `govulncheck` and the builder/runtime image digests, after a 3-day minimum release age.

## Local builds

Build the binary with the version from `git describe`:

```shell
make build
```

Build a local single-platform image without pushing:

```shell
make image IMAGE=omni-infra-provider-vsphere:dev
```

`make generate` regenerates the protobuf sources in `api/specs/`; it needs `protoc` installed.
The generated files are checked in, so normal builds don't need it.
