package blockstore

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"

	"github.com/ezgamehost/ezgh-csi/internal/cloud/csi/blockstore/nbd"
)

type sandboxDevice interface {
	Connect(context.Context, nbd.Export) error
	Ready(nbd.Export) bool
	Disconnect(context.Context, nbd.Export) error
}

// SandboxNode serves kubelet inside one managed guest. The boot supervisor
// supplies the verified Sandbox ID. There is no Kubernetes or cloud client.
type SandboxNode struct {
	csi.UnimplementedNodeServer
	mu        sync.Mutex // a single NBD slot and its complete mount lifecycle
	id, root  string
	fs        sandboxFS
	device    sandboxDevice
	mounter   mount.Interface
	syncMount func(string) error
	lock      *os.File
}

// Close releases the per-guest process lock after the CSI server drains.
// Active storage is detached by NodeUnstageVolume or the fenced stop path.
func (n *SandboxNode) Close() error {
	return n.lock.Close()
}

func (n *SandboxNode) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	if !sandboxID(n.id) {
		return nil, wrongGrant
	}
	return &csi.NodeGetInfoResponse{NodeId: n.id, MaxVolumesPerNode: 1}, nil
}

func (n *SandboxNode) NodeGetCapabilities(ctx context.Context, req *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	// No VOLUME_MOUNT_GROUP capability. Kubelet applies fsGroup according
	// to the managed CSIDriver's fsGroupPolicy: File.
	return (&Node{}).NodeGetCapabilities(ctx, req)
}

func guestCapability(vc *csi.VolumeCapability) bool {
	return sandboxCapability(vc) && vc.GetMount().GetVolumeMountGroup() == ""
}

func (n *SandboxNode) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	if !n.mu.TryLock() {
		return nil, status.Error(codes.Aborted, "a Sandbox volume operation is still in progress")
	}
	defer n.mu.Unlock()
	g, err := n.grant(req.GetVolumeId(), req.GetPublishContext())
	if err != nil {
		return nil, err
	}
	stage, target := n.stagePath(g.Export.Volume), g.targetPath(n.root)
	if req.GetStagingTargetPath() != stage || !guestCapability(req.GetVolumeCapability()) || len(req.GetSecrets()) != 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid Sandbox staging request")
	}
	m, err := n.mounts(stage, target)
	if err != nil {
		return nil, err
	}
	if m.staged {
		old, err := n.recorded()
		if err != nil || old == nil || *old != g || !n.device.Ready(g.Export) {
			return nil, wrongGrant
		}
		return &csi.NodeStageVolumeResponse{}, nil
	}
	if m.other || m.published {
		return nil, wrongMount
	}
	if err := n.mountDir(stage); err != nil {
		return nil, err
	}
	if err := n.pin(g); err != nil {
		return nil, err
	}
	if err := n.device.Connect(ctx, g.Export); err != nil {
		return nil, status.Error(codes.Unavailable, "cannot map the published Sandbox export")
	}
	if err := n.stage(ctx, g, stage); err != nil {
		// A failed mount may still have taken effect. Disconnect only
		// after a fresh mount-table check confirms no consumers.
		if refs, check := n.mounts(stage, target); check == nil && !refs.staged && !refs.published && !refs.other {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if n.device.Disconnect(cleanup, g.Export) != nil {
				return nil, status.Error(codes.Unavailable, "cannot release the failed Sandbox mapping")
			}
		}
		return nil, err
	}
	return &csi.NodeStageVolumeResponse{}, nil
}

func (n *SandboxNode) stage(ctx context.Context, g sandboxGrant, stage string) error {
	if !n.device.Ready(g.Export) {
		return wrongGrant
	}
	if err := n.fs.checkDevice(ctx, g.Export.Size); err != nil {
		return err
	}
	if err := n.fs.prepare(ctx, g.Export.Size, g.Format); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	if !n.device.Ready(g.Export) {
		return wrongGrant
	}
	if err := n.mounter.Mount(n.fs.dev, stage, "ext4", []string{"nodev", "nosuid"}); err != nil {
		return status.Error(codes.Internal, "cannot stage the Sandbox volume")
	}
	refs, err := n.mounts(stage, g.targetPath(n.root))
	if err != nil || !refs.staged || !n.device.Ready(g.Export) {
		return wrongMount
	}
	return nil
}

func (n *SandboxNode) NodePublishVolume(_ context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	g, err := n.grant(req.GetVolumeId(), req.GetPublishContext())
	if err != nil {
		return nil, err
	}
	stage, target := n.stagePath(g.Export.Volume), g.targetPath(n.root)
	if !guestCapability(req.GetVolumeCapability()) || req.GetStagingTargetPath() != stage || req.GetTargetPath() != target || len(req.GetSecrets()) != 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid Sandbox bind request")
	}
	old, err := n.recorded()
	if err != nil || old == nil || *old != g || !n.device.Ready(g.Export) {
		return nil, wrongGrant
	}
	m, err := n.mounts(stage, target)
	if err != nil || !m.staged {
		return nil, wrongMount
	}
	if m.published {
		if m.readOnly != req.GetReadonly() {
			return nil, status.Error(codes.AlreadyExists, "the existing Sandbox bind has different access")
		}
		return &csi.NodePublishVolumeResponse{}, nil
	}
	if err := n.mountDir(target); err != nil {
		return nil, err
	}
	options := []string{"bind", "nodev", "nosuid"}
	if req.GetReadonly() {
		options = append(options, "ro")
	}
	if err := n.mounter.Mount(stage, target, "ext4", options); err != nil {
		return nil, status.Error(codes.Internal, "cannot bind the Sandbox volume")
	}
	m, err = n.mounts(stage, target)
	if err != nil || !m.staged || !m.published || m.readOnly != req.GetReadonly() || !n.device.Ready(g.Export) {
		return nil, wrongMount
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

// cleanupGrant does not require a live relay: cleanup may follow a plugin
// restart. It never infers the identity of a mounted volume from a pathname.
func (n *SandboxNode) cleanupGrant(volume, path string, stage bool) (*sandboxGrant, sandboxMounts, error) {
	if !volumeID(volume) || path == "" {
		return nil, sandboxMounts{}, wrongGrant
	}
	g, err := n.recorded()
	if err != nil {
		return nil, sandboxMounts{}, err
	}
	staging, target := n.stagePath(volume), path
	if g != nil {
		target = g.targetPath(n.root)
		if g.Export.Volume != volume || (!stage && target != path) {
			return nil, sandboxMounts{}, wrongGrant
		}
	} else if stage {
		target = ""
	}
	if stage && staging != path {
		return nil, sandboxMounts{}, wrongMount
	}
	m, err := n.mounts(staging, target)
	if err == nil && g == nil && (m.published || m.staged || m.other) {
		err = wrongMount
	}
	return g, m, err
}

func (n *SandboxNode) NodeUnpublishVolume(_ context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, m, err := n.cleanupGrant(req.GetVolumeId(), req.GetTargetPath(), false)
	if err != nil {
		return nil, err
	}
	if m.published {
		if err := n.unmount(req.GetTargetPath()); err != nil {
			return nil, err
		}
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (n *SandboxNode) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	stage := req.GetStagingTargetPath()
	g, m, err := n.cleanupGrant(req.GetVolumeId(), stage, true)
	if err != nil {
		return nil, err
	}
	if g == nil {
		return &csi.NodeUnstageVolumeResponse{}, nil
	}
	if m.published || m.other {
		return nil, status.Error(codes.FailedPrecondition, "the Sandbox volume is still published")
	}
	if m.staged {
		if err := n.syncMount(stage); err != nil {
			return nil, status.Error(codes.Internal, "cannot sync the Sandbox filesystem")
		}
		if err := n.unmount(stage); err != nil {
			return nil, err
		}
	}
	m, err = n.mounts(stage, g.targetPath(n.root))
	if err != nil || m.published || m.staged || m.other {
		return nil, wrongMount
	}
	if n.device.Ready(g.Export) {
		if _, err := n.fs.run(ctx, "blockdev", "--flushbufs", n.fs.dev); err != nil {
			return nil, status.Error(codes.Internal, "cannot flush the Sandbox block device")
		}
	}
	if err := n.device.Disconnect(ctx, g.Export); err != nil {
		return nil, status.Error(codes.Unavailable, "cannot confirm Sandbox device disconnect")
	}
	return &csi.NodeUnstageVolumeResponse{}, nil
}

func (n *SandboxNode) mountedVolume(volume, path, staging string) (*sandboxGrant, error) {
	g, err := n.recorded()
	if err != nil || g == nil || g.Export.Volume != volume || !n.device.Ready(g.Export) {
		return nil, wrongGrant
	}
	stage, target := n.stagePath(volume), g.targetPath(n.root)
	if (staging != "" && stage != staging) || (path != stage && path != target) {
		return nil, wrongMount
	}
	m, err := n.mounts(stage, target)
	if err != nil || !m.staged || (path == target && !m.published) {
		return nil, wrongMount
	}
	return g, nil
}

// NodeExpandVolume verifies the completed offline grow. The frozen
// publication cannot authorize an online disk or filesystem resize.
func (n *SandboxNode) NodeExpandVolume(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	g, err := n.mountedVolume(req.GetVolumeId(), req.GetVolumePath(), req.GetStagingTargetPath())
	if err != nil {
		return nil, err
	}
	if vc := req.GetVolumeCapability(); vc != nil && !guestCapability(vc) {
		return nil, wrongGrant
	}
	capacity := req.GetCapacityRange()
	if capacity.GetRequiredBytes() < 0 || capacity.GetLimitBytes() < 0 || len(req.GetSecrets()) != 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid Sandbox expansion request")
	}
	size := g.Export.Size
	if capacity.GetRequiredBytes() > size {
		return nil, status.Error(codes.FailedPrecondition, "detach the Sandbox volume before expanding it")
	}
	if limit := capacity.GetLimitBytes(); limit > 0 && size > limit {
		return nil, status.Error(codes.OutOfRange, "the published capacity exceeds the requested limit")
	}
	if err := n.fs.checkDevice(ctx, size); err != nil {
		return nil, err
	}
	if err := n.fs.checkSize(ctx, size); err != nil {
		return nil, err
	}
	if !n.device.Ready(g.Export) {
		return nil, wrongGrant
	}
	return &csi.NodeExpandVolumeResponse{CapacityBytes: size}, nil
}

func (n *SandboxNode) NodeGetVolumeStats(_ context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, err := n.mountedVolume(req.GetVolumeId(), req.GetVolumePath(), req.GetStagingTargetPath()); err != nil {
		return nil, status.Error(codes.NotFound, "the Sandbox volume is not mounted")
	}
	return filesystemStats(req.GetVolumePath())
}
