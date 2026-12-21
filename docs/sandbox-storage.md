# Sandbox Block Storage

Block Storage CSI 0.2.0 adds a managed guest mode for StatefulSet replicas. It requires
the compatible Kubernetes controller, agent, worker image, Compute exporter and Block
Storage attachment service. A source build alone does not enable it on a cluster.
Compute retains its existing virtio path, online growth and snapshot support.

## Controller

The managed `ezgh-gp1` class uses delayed binding. The supported claim is one dynamically
provisioned ext4 `ReadWriteOnce` filesystem for the ordinal. The external provisioner
must supply `--extra-create-metadata`. The controller reads the live claim and verifies
the PVC UID, generated PV name, class, access mode and actual empty-volume creation.
It records eligible ordinary creates too, so a later placement can prove their origin.

The control-plane agent serves `POST /v1/sandbox-csi` at `EZGH_SANDBOX_CSI_SOCKET`
(normally `/run/ezgh/sandbox-csi.sock`). Both peers verify the local administrator.
The socket is root-owned, mode 0600. The agent's authenticated member connection
determines the cluster. CSI sends no bearer token, general service credential or cluster
selector to this broker. Existing public API calls still use the cluster Bot.

With `EZGH_SANDBOX_CSI_ENABLED_FILE=/run/ezgh/sandbox-csi.enabled`, new publication
and proof registration require a root-owned marker without group or other write access.
A missing marker leaves ordinary provisioning available. A registration begun under the
marker must complete even if the marker is removed. A configured socket without a marker
setting enables registration directly. Without a socket, Sandbox publication and
unpublish cannot succeed. The agent must continue serving cleanup after admission closes.

| Broker operation | Required evidence |
| --- | --- |
| `lookup`, `provision` | Permanent cluster, PVC UID and volume binding. Retry the original volume even after the provider's create replay window expires. |
| `publish` | The live protected Node, CSINode, bound Pod and StatefulSet, claim, PV, VolumeAttachment and Block Storage volume match the regional attempt. Return a positive generation only when the assigned host export is ready. |
| `unpublish` | The exact Sandbox and volume pair has a durable release or fence receipt. A missing object or timeout cannot prove closure. |
| `reclaim`, `reclaimed` | Fence publication before the authorized CSI delete. Confirm only an accepted Block Storage DeleteVolume operation with matching target, volume and owner. Ordinary disks have no regional retention state to change. |
| `replay` | After a missing disk response, check for an existing reclaim intent before retrying a DELETE with its original key. Never initiate deletion from this lookup. |

A pending reclaim without a positive provider replay stays fenced for recovery. A
retained ordinal cannot silently acquire a replacement disk. Only an explicit CSI
DeleteVolume request starts reclaim. Worker retirement never starts it.

## Guest

The trusted supervisor starts `ezgh-csi-node blockstore-sandbox` with
`EZGH_SANDBOX_ID=sbx_<suffix>` from verified boot facts. Start the node-driver-registrar
beside it using `/var/lib/kubelet/plugins/blockstore.csi.ezghcloud.com/csi.sock` and
the kubelet registration directory. Kubelet and CSI share a mount namespace. The
driver reports one slot, no topology keys and offline expansion. The managed
`CSIDriver` uses `fsGroupPolicy: File` so kubelet applies the Pod’s group ownership.

The guest needs devtmpfs, procfs, sysfs, tmpfs at `/run`, a valid clock, Linux NBD
(`CONFIG_BLK_DEV_NBD`, `/dev/nbd0`), vsock, ext4, util-linux and e2fsprogs. Keep
`mount`, `umount`, `blockdev`, `blkid`, `wipefs`, `mkfs.ext4`, `e2fsck`, `dumpe2fs`
and `resize2fs` in the supervisor's PATH. The Pod must have no access to raw devices,
AF_VSOCK, the CSI socket, or the root-only journal at `/run/ezgh-csi-sandbox`.

The guest dials only host CID 2, port 10789. The host consumes one line,
`EZGH-NBD/1 <sandboxId> <volume> <generation>\n`, and verifies it against the bound
grant before relaying the fixed unnamed export. The guest negotiates
[NBD fixed newstyle](https://github.com/NetworkBlockDevice/nbd/blob/master/doc/proto.md)
with exact capacity, write access and FLUSH. A private Unix socketpair connects the
vsock relay to the [Linux NBD driver](https://github.com/torvalds/linux/blob/v6.18/drivers/block/nbd.c).
The kernel backend identifier and the boot journal pin the same generation. No storage
key, exporter path, cloud credential or Kubernetes client enters the guest plugin.

Staging checks the mapped size and independent disk signatures. A new, empty volume
needs positive first-use authorization for this generation. The guest spends this
permission before probing and never retries formatting after an ambiguous failure.
Existing ext4 volumes are checked and grown offline before mount. If a staging
request expires during a filesystem change, the driver keeps the export and lock
until the tools finish. A retry can then mount the verified filesystem. NodeExpandVolume
verifies the completed size. A larger request while attached is rejected. Unstage
requires all Pod binds gone, syncs the filesystem, unmounts, flushes the device, and
disconnects only the recorded backend. Local disconnect never substitutes for a
regional release receipt.

## Local checks

The standard Go tests cover request binding, publication races, lost replies, cleanup,
generation pinning, mount retries and invalid probes. On Linux, install `qemu-utils`,
`e2fsprogs` (including `debugfs`) and `util-linux` to run the additional interoperability
tests. These use private temporary sparse files and a Unix socket. They require no cloud
access, root privileges, kernel mappings or existing disks.

```sh
go test -v -run 'TestQEMUHandshakeAndFlush|TestSandboxExt4OfflineExpansion' ./internal/cloud/csi/blockstore/...
```
