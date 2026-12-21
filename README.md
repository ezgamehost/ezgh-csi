# ezgh-csi

[Container Storage Interface](https://kubernetes-csi.github.io/docs/) drivers for
[EZGH Kubernetes](https://docs.ezghcloud.com), backed by EZGH Block Storage and EZGH Files.

EZGH Kubernetes installs and upgrades these drivers as the `blockstore-csi` and `files-csi`
add-ons. This repository holds their source code. Managed clusters install a pinned release.

## Drivers

| Driver | Backed by | Capabilities |
| --- | --- | --- |
| `blockstore.csi.ezghcloud.com` | EZGH Block Storage | Dynamic provisioning, attach and detach, online expansion on Compute, snapshots and restore (`ReadWriteOnce`) |
| `files.csi.ezghcloud.com` | EZGH Files | Shared file systems over NFS 4.1 with optional TLS, an access point per dynamically provisioned volume, or static volumes on an existing file system (`ReadWriteMany`) |

The drivers check cluster ownership before reclaim. The Sandbox Block Storage path also
requires a durable record of the CSI create and a grant for the specific worker attempt.
Its release and platform prerequisites are in [Sandbox storage](docs/sandbox-storage.md).

## Components

| Binary | Runs on | Purpose |
| --- | --- | --- |
| `ezgh-csi-node blockstore` or `files` | Compute workers, as a DaemonSet | Formats, mounts, unmounts and grows volumes as supported by the driver |
| `ezgh-csi-node blockstore-sandbox` | Eligible managed Sandbox guests, started by the worker supervisor | Stages one ext4 RWO disk, grows it offline, and bind-mounts it for kubelet |
| `ezgh-csi-controller` | The cluster's control plane | Handles the standard CSI sidecars’ requests for provisioning, attachment, expansion, snapshots and deletion |

The controller acts as the cluster's Bot with short-lived credentials from the control plane's
local agent. It reads its configuration from `/etc/ezgh/cloud.json` and
`/etc/ezgh/kubeconfig/ezgh-cloud.conf`; set `EZGH_CLOUD_CONFIG`, `EZGH_CLOUD_KUBECONFIG` and
`EZGH_CREDENTIALS_URL` to override them for local development. Logs are structured JSON.

## Container image and binaries

| Artifact | Location |
| --- | --- |
| Node plugin image (linux/amd64) | `q5zljyjh52il.registry.ezghcloud.com/kubernetes/ezgh-csi-node:<version>` |
| Binaries (linux/amd64, linux/arm64) with `SHA256SUMS` | [GitHub Releases](https://github.com/ezgamehost/ezgh-csi/releases) |

## Building from source

Requires Go 1.27.1 or later.

```sh
CGO_ENABLED=0 GOOS=linux go build ./cmd/...
docker build .
```

## Testing

| Check | Command |
| --- | --- |
| Unit tests | `go test -race $(go list ./... \| grep -v /internal/kit/)` |
| Lint | `gofmt -l .`, `go vet` and `staticcheck` |
| Logging | `scripts/check-logging.sh` |

Continuous integration runs these and builds the image on every pull request and push to `main`.
On Linux, the test suite also exercises a real private QEMU NBD export and offline ext4 expansion
when the [required tools](docs/sandbox-storage.md#local-checks) are available.

## Releases

Releases follow semantic versioning. Pushing a `vX.Y.Z` tag on `main` publishes the container image
and then the binaries. Published versions are immutable; fixes ship as new versions.

## Vendored code

`internal/kit`, `internal/ezghclient` and parts of `internal/cloud` are vendored from shared EZGH
libraries and refreshed with `scripts/sync-kit.sh` and `scripts/sync-copies.sh`. Changes to them
are made upstream.

## Security

Please report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).

## License

Licensed under the [Apache License 2.0](LICENSE).
