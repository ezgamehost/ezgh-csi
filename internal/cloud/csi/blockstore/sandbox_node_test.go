package blockstore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"k8s.io/mount-utils"

	"github.com/ezgamehost/ezgh-csi/internal/cloud/csi/blockstore/nbd"
)

type guestDisk struct {
	active nbd.Export
	log    []string
}

func (d *guestDisk) Connect(_ context.Context, e nbd.Export) error {
	d.log = append(d.log, "connect")
	if d.active != (nbd.Export{}) && d.active != e {
		return os.ErrPermission
	}
	d.active = e
	return nil
}

func (d *guestDisk) Ready(e nbd.Export) bool { return e.Valid() && d.active == e }

func (d *guestDisk) Disconnect(_ context.Context, e nbd.Export) error {
	if d.active == (nbd.Export{}) {
		return nil
	}
	if d.active != e {
		return os.ErrPermission
	}
	d.log = append(d.log, "disconnect")
	d.active = nbd.Export{}
	return nil
}

type guestFixture struct {
	node      *SandboxNode
	disk      *guestDisk
	mounter   *mount.FakeMounter
	stage     *csi.NodeStageVolumeRequest
	publish   *csi.NodePublishVolumeRequest
	unpublish *csi.NodeUnpublishVolumeRequest
	unstage   *csi.NodeUnstageVolumeRequest
}

func guest(t *testing.T) guestFixture {
	t.Helper()
	root := realPath(t, t.TempDir())
	state := realPath(t, t.TempDir())
	dev := "/dev/nbd0"
	disk := &guestDisk{}
	mounter := mount.NewFakeMounter(nil)
	fs := sandboxFS{dev: dev, state: state, run: func(_ context.Context, tool string, args ...string) ([]byte, error) {
		if len(args) == 0 || args[len(args)-1] != dev {
			t.Fatalf("unexpected device: %v %v", tool, args)
		}
		disk.log = append(disk.log, tool+" "+args[0])
		switch tool {
		case "blockdev":
			if args[0] == "--flushbufs" {
				return nil, nil
			}
			return []byte("1073741824\n"), nil
		case "blkid":
			return []byte("TYPE=ext4\nUSAGE=filesystem\n"), nil
		case "wipefs":
			return []byte("ext4\n"), nil
		case "dumpe2fs":
			return []byte("Block count: 262144\nBlock size: 4096\n"), nil
		case "e2fsck":
			return nil, nil
		default:
			t.Fatalf("unexpected tool %q", tool)
		}
		return nil, os.ErrInvalid
	}}
	node := &SandboxNode{id: testSandbox, root: root, fs: fs, device: disk, mounter: mounter,
		syncMount: func(string) error { disk.log = append(disk.log, "sync"); return nil }}
	ctx := map[string]string{"sandboxId": testSandbox, "volume": testVolume, "generation": "17", "capacityBytes": "1073741824", "format": "false", "podUid": podUID, "pvName": pvName}
	stage := filepath.Join(root, "plugins/kubernetes.io/csi", Driver, fmt.Sprintf("%x", sha256.Sum256([]byte(testVolume))), "globalmount")
	target := filepath.Join(root, "pods", podUID, "volumes/kubernetes.io~csi", pvName, "mount")
	return guestFixture{node: node, disk: disk, mounter: mounter,
		stage:     &csi.NodeStageVolumeRequest{VolumeId: testVolume, StagingTargetPath: stage, VolumeCapability: mountCap("ext4")[0], PublishContext: maps.Clone(ctx)},
		publish:   &csi.NodePublishVolumeRequest{VolumeId: testVolume, StagingTargetPath: stage, TargetPath: target, VolumeCapability: mountCap("ext4")[0], PublishContext: maps.Clone(ctx)},
		unpublish: &csi.NodeUnpublishVolumeRequest{VolumeId: testVolume, TargetPath: target},
		unstage:   &csi.NodeUnstageVolumeRequest{VolumeId: testVolume, StagingTargetPath: stage},
	}
}

func TestSandboxOfflineGrowthOutlivesStageDeadline(t *testing.T) {
	g := guest(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run := g.node.fs.run
	resized := false
	g.node.fs.run = func(op context.Context, tool string, args ...string) ([]byte, error) {
		switch tool {
		case "dumpe2fs":
			if !resized {
				return []byte("Block count: 131072\nBlock size: 4096\n"), nil
			}
		case "e2fsck":
			if !resized {
				if args[0] != "-pf" {
					t.Fatal("missing offline preflight")
				}
				cancel()
				return nil, op.Err()
			}
		case "resize2fs":
			if op.Err() != nil || resized {
				t.Fatal("offline resize cancelled or repeated")
			}
			resized = true
			return nil, nil
		}
		return run(op, tool, args...)
	}
	if _, err := g.node.NodeStageVolume(ctx, g.stage); err == nil || !resized || g.disk.Ready(g.disk.active) {
		t.Fatal("expected completed resize and cancelled mount", err)
	}
	if _, err := g.node.NodeStageVolume(t.Context(), g.stage); err != nil {
		t.Fatalf("retry after timed-out stage: %v", err)
	}
}

func TestSandboxGuestLifecycle(t *testing.T) {
	ctx := t.Context()
	g := guest(t)
	n := g.node
	info, err := n.NodeGetInfo(ctx, nil)
	if err != nil || info.GetNodeId() != testSandbox || info.GetMaxVolumesPerNode() != 1 {
		t.Fatalf("identity: %v %v", info, err)
	}
	if _, err := n.NodePublishVolume(ctx, g.publish); err == nil {
		t.Fatal("published before staging")
	}
	for range 2 {
		if _, err := n.NodeStageVolume(ctx, g.stage); err != nil {
			t.Fatal(err)
		}
		if _, err := n.NodePublishVolume(ctx, g.publish); err != nil {
			t.Fatal(err)
		}
	}
	if len(g.mounter.GetLog()) != 2 {
		t.Fatalf("duplicate mounts: %v", g.mounter.GetLog())
	}
	if len(g.disk.log) == 0 || g.disk.log[0] != "connect" || g.disk.active.Generation != 17 || g.disk.active.Size != gib {
		t.Fatalf("mapping %v %v", g.disk.active, g.disk.log)
	}
	if got, err := n.NodeGetVolumeStats(ctx, &csi.NodeGetVolumeStatsRequest{VolumeId: testVolume, VolumePath: g.publish.TargetPath}); err != nil || len(got.GetUsage()) != 2 {
		t.Fatalf("stats %v %v", got, err)
	}
	expand := &csi.NodeExpandVolumeRequest{VolumeId: testVolume, VolumePath: g.publish.TargetPath, StagingTargetPath: g.stage.StagingTargetPath, CapacityRange: &csi.CapacityRange{RequiredBytes: gib}}
	if got, err := n.NodeExpandVolume(ctx, expand); err != nil || got.GetCapacityBytes() != gib {
		t.Fatalf("offline expand %v %v", got, err)
	}
	expand.CapacityRange.RequiredBytes = 2 * gib
	if _, err := n.NodeExpandVolume(ctx, expand); code(err) != codes.FailedPrecondition {
		t.Fatalf("online resize: %v", err)
	}
	if _, err := n.NodeUnstageVolume(ctx, g.unstage); code(err) != codes.FailedPrecondition {
		t.Fatalf("unstaged live bind: %v", err)
	}
	g.unpublish.VolumeId = "vol_aaaaaaaaaaaa"
	if _, err := n.NodeUnpublishVolume(ctx, g.unpublish); err == nil {
		t.Fatal("wrong volume unmounted")
	}
	g.unpublish.VolumeId = testVolume
	for range 2 {
		if _, err := n.NodeUnpublishVolume(ctx, g.unpublish); err != nil {
			t.Fatal(err)
		}
		if _, err := n.NodeUnstageVolume(ctx, g.unstage); err != nil {
			t.Fatal(err)
		}
	}
	log := g.disk.log
	if len(log) < 3 || !slices.Equal(log[len(log)-3:], []string{"sync", "blockdev --flushbufs", "disconnect"}) || len(g.mounter.GetLog()) != 4 {
		t.Fatalf("unsafe teardown %v %v", log, g.mounter.GetLog())
	}
}

func TestSandboxGuestRejectsUntrustedContext(t *testing.T) {
	for _, change := range []func(*csi.NodeStageVolumeRequest){
		func(r *csi.NodeStageVolumeRequest) { r.VolumeId = "vol_aaaaaaaaaaaa" },
		func(r *csi.NodeStageVolumeRequest) { r.VolumeCapability = blockCap() },
		func(r *csi.NodeStageVolumeRequest) { r.VolumeCapability = mountCap("xfs")[0] },
		func(r *csi.NodeStageVolumeRequest) { r.VolumeCapability.GetMount().MountFlags = []string{"bind"} },
		func(r *csi.NodeStageVolumeRequest) { r.StagingTargetPath = "/" },
		func(r *csi.NodeStageVolumeRequest) { r.PublishContext["sandboxId"] = "sbx_aaaaaaaaaaaa" },
		func(r *csi.NodeStageVolumeRequest) { r.PublishContext["generation"] = "0" },
		func(r *csi.NodeStageVolumeRequest) { r.PublishContext["generation"] = "017" },
		func(r *csi.NodeStageVolumeRequest) { r.PublishContext["capacityBytes"] = "512" },
		func(r *csi.NodeStageVolumeRequest) { r.PublishContext["format"] = "yes" },
		func(r *csi.NodeStageVolumeRequest) { r.PublishContext["pvName"] = "../../pod" },
		func(r *csi.NodeStageVolumeRequest) { r.PublishContext["podUid"] = "../../pod" },
		func(r *csi.NodeStageVolumeRequest) { r.PublishContext["host"] = "remote" },
	} {
		g := guest(t)
		change(g.stage)
		if _, err := g.node.NodeStageVolume(t.Context(), g.stage); err == nil || len(g.disk.log) != 0 {
			t.Fatalf("accepted invalid stage %v %v", err, g.disk.log)
		}
	}
}

func TestSandboxGuestPinsIdentityAcrossRestartAndUnstage(t *testing.T) {
	ctx := t.Context()
	g := guest(t)
	if _, err := g.node.NodeStageVolume(ctx, g.stage); err != nil {
		t.Fatal(err)
	}
	g.publish.PublishContext["generation"] = "18"
	if _, err := g.node.NodePublishVolume(ctx, g.publish); err == nil {
		t.Fatal("substituted generation")
	}
	g.publish.PublishContext["generation"] = "17"
	g.publish.TargetPath = filepath.Join(g.node.root, "wrong-pod")
	if _, err := g.node.NodePublishVolume(ctx, g.publish); err == nil {
		t.Fatal("substituted bind target")
	}
	if _, err := g.node.NodeUnstageVolume(ctx, g.unstage); err != nil {
		t.Fatal(err)
	}
	other := guest(t)
	other.node.fs.state = g.node.fs.state
	other.stage.PublishContext["generation"] = "18"
	if _, err := other.node.NodeStageVolume(ctx, other.stage); err == nil || len(other.disk.log) != 0 {
		t.Fatal("substituted generation after restart")
	}
}

func TestSandboxPublicationRequiresTheRecordedDevice(t *testing.T) {
	ctx := t.Context()
	g := guest(t)
	n := g.node
	if _, err := n.NodeStageVolume(ctx, g.stage); err != nil {
		t.Fatal(err)
	}
	g.publish.Readonly = true
	if _, err := n.NodePublishVolume(ctx, g.publish); err != nil {
		t.Fatal(err)
	}
	g.publish.Readonly = false
	if _, err := n.NodePublishVolume(ctx, g.publish); code(err) != codes.AlreadyExists {
		t.Fatalf("silently changed read-only bind: %v", err)
	}
	g.disk.active = nbd.Export{} // the relay must still be live on retries
	if _, err := n.NodeStageVolume(ctx, g.stage); err == nil {
		t.Fatal("adopted a dead mapping")
	}
	if _, err := n.NodeGetVolumeStats(ctx, &csi.NodeGetVolumeStatsRequest{
		VolumeId: testVolume, VolumePath: g.publish.TargetPath,
	}); code(err) != codes.NotFound {
		t.Fatalf("stats from a dead relay: %v", err)
	}
	g.mounter.MountPoints[1].Device = "/dev/foreign"
	if _, err := n.NodeUnpublishVolume(ctx, g.unpublish); err == nil || len(g.mounter.GetLog()) != 2 {
		t.Fatalf("unmounted a foreign disk: %v", err)
	}
}

func TestSandboxUnstageKeepsMappingUntilFlushSucceeds(t *testing.T) {
	ctx := t.Context()
	g := guest(t)
	n := g.node
	if _, err := n.NodeStageVolume(ctx, g.stage); err != nil {
		t.Fatal(err)
	}
	sync := n.syncMount
	n.syncMount = func(string) error { return os.ErrInvalid }
	if _, err := n.NodeUnstageVolume(ctx, g.unstage); err == nil || len(g.mounter.GetLog()) != 1 {
		t.Fatalf("unmounted after failed sync: %v", err)
	}
	n.syncMount = sync
	run := n.fs.run
	n.fs.run = func(context.Context, string, ...string) ([]byte, error) { return nil, os.ErrInvalid }
	if _, err := n.NodeUnstageVolume(ctx, g.unstage); err == nil || !g.disk.active.Valid() || len(g.mounter.GetLog()) != 2 {
		t.Fatalf("disconnected after failed block flush: %v", err)
	}
	n.fs.run = run
	if _, err := n.NodeUnstageVolume(ctx, g.unstage); err != nil || g.disk.active.Valid() {
		t.Fatalf("retry did not finish teardown: %v", err)
	}
}

func TestSandboxGuestRejectsUnsafeMountTargets(t *testing.T) {
	for _, test := range []string{"symlink", "foreign mount", "other consumer", "corrupt record"} {
		t.Run(test, func(t *testing.T) {
			g := guest(t)
			target := g.stage.StagingTargetPath
			switch test {
			case "symlink":
				if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(t.TempDir(), target); err != nil {
					t.Fatal(err)
				}
			case "foreign mount":
				g.mounter.MountPoints = []mount.MountPoint{{Device: "/dev/foreign", Path: target, Type: "ext4"}}
			case "other consumer":
				g.mounter.MountPoints = []mount.MountPoint{{Device: g.node.fs.dev, Path: "/other", Type: "ext4"}}
			case "corrupt record":
				if err := os.WriteFile(filepath.Join(g.node.fs.state, "publication"), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := g.node.NodeStageVolume(t.Context(), g.stage); err == nil || len(g.disk.log) != 0 {
				t.Fatalf("touched unsafe mapping: %v %v", err, g.disk.log)
			}
		})
	}
}

func TestSandboxDoesNotChangeComputeCapabilities(t *testing.T) {
	ctx := t.Context()
	for _, pair := range []struct {
		id   Identity
		want csi.PluginCapability_VolumeExpansion_Type
	}{{Identity{}, csi.PluginCapability_VolumeExpansion_ONLINE}, {Identity{Offline: true}, csi.PluginCapability_VolumeExpansion_OFFLINE}} {
		caps, err := pair.id.GetPluginCapabilities(ctx, nil)
		if err != nil || len(caps.GetCapabilities()) != 2 || caps.Capabilities[1].GetVolumeExpansion().GetType() != pair.want {
			t.Fatalf("unexpected expansion capability %v %v", caps, err)
		}
	}
	caps, err := (&SandboxNode{}).NodeGetCapabilities(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range caps.GetCapabilities() {
		if c.GetRpc().GetType() == csi.NodeServiceCapability_RPC_VOLUME_MOUNT_GROUP {
			t.Fatal("kubelet must retain fsGroup handling")
		}
	}
	if _, err := NewSandboxNode(ctx, "ins_0123456789ab"); err == nil {
		t.Fatal("Compute ID registered as a Sandbox")
	}
}
