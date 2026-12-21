package blockstore

import (
	"context"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/ezgamehost/ezgh-csi/internal/cloud/config"
	cloudcsi "github.com/ezgamehost/ezgh-csi/internal/cloud/csi"
	"github.com/ezgamehost/ezgh-csi/internal/ezghclient/blockstoreapi"
	"github.com/ezgamehost/ezgh-csi/internal/kit/ids"
)

const sandboxClass = "ezgh-gp1"

func readError(resource string, err error) error {
	switch {
	case apierrors.IsNotFound(err):
		return status.Errorf(codes.FailedPrecondition, "Sandbox %s no longer exists", resource)
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return status.Errorf(codes.PermissionDenied, "cannot read Sandbox %s", resource)
	default:
		return status.Errorf(codes.Unavailable, "reading Sandbox %s", resource)
	}
}

// Both forms of ReadWriteOnce can reach the driver. SINGLE_NODE_SINGLE_WRITER
// represents ReadWriteOncePod, a different Kubernetes access mode.
func sandboxCapability(vc *csi.VolumeCapability) bool {
	m := vc.GetMount()
	if m == nil || (m.GetFsType() != "" && m.GetFsType() != "ext4") || len(m.GetMountFlags()) != 0 {
		return false
	}
	switch vc.GetAccessMode().GetMode() {
	case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:
		return true
	}
	return false
}

func filesystemRWO(modes []corev1.PersistentVolumeAccessMode, mode *corev1.PersistentVolumeMode) bool {
	return len(modes) == 1 && modes[0] == corev1.ReadWriteOnce && ptr.Deref(mode, corev1.PersistentVolumeFilesystem) == corev1.PersistentVolumeFilesystem
}

func supportedClaim(s *corev1.PersistentVolumeClaimSpec) bool {
	return ptr.Deref(s.StorageClassName, "") == sandboxClass && filesystemRWO(s.AccessModes, s.VolumeMode) &&
		s.Selector == nil && s.DataSource == nil && s.DataSourceRef == nil && s.VolumeAttributesClassName == nil &&
		s.Resources.Requests.Storage().Sign() > 0
}

func (c *Controller) checkClass(ctx context.Context) error {
	sc, err := c.Nodes.StorageV1().StorageClasses().Get(ctx, sandboxClass, metav1.GetOptions{})
	if err != nil {
		return readError("StorageClass", err)
	}
	if sc.DeletionTimestamp != nil || sc.Provisioner != Driver || sc.Parameters["type"] != "gp1" || sc.Parameters[fstypeKey] != "ext4" ||
		len(sc.MountOptions) != 0 || len(sc.AllowedTopologies) != 0 ||
		ptr.Deref(sc.VolumeBindingMode, storagev1.VolumeBindingImmediate) != storagev1.VolumeBindingWaitForFirstConsumer {
		return status.Error(codes.FailedPrecondition, "Sandbox storage requires the managed ezgh-gp1 StorageClass with delayed binding")
	}
	return nil
}

func matchesVolume(cfg config.Config, v *blockstoreapi.Volume, id string) bool {
	return volumeID(id) && v.Slug == id && v.Region == cfg.Region && v.VolumeType == "gp1" && v.Source.Kind == "empty" &&
		cloudcsi.Owned(cfg, v.Tags) && sizeBytes(v.SizeBytes) > 0 && sizeBytes(v.SizeBytes)%gib == 0
}

// Verify the provisioner's actual PVC before creating anything. This also
// records eligible ordinary claims, so a later explicit placement change can
// prove their origin. The broker keys receipts by the authenticated cluster
// and PVC UID. A PV, volume name or tag alone cannot create such a receipt.
func (c *Controller) provisionVolume(ctx context.Context, cfg config.Config, req *csi.CreateVolumeRequest, body blockstoreapi.VolumeCreate) (*blockstoreapi.Volume, error) {
	create := func() (*blockstoreapi.Volume, error) { return c.createVolume(ctx, cfg, req.GetName(), body) }
	caps := req.GetVolumeCapabilities()
	if body.VolumeType != "gp1" || body.Source.Kind != "empty" || len(caps) != 1 || !sandboxCapability(caps[0]) {
		return create()
	}
	enabled, err := c.Sandbox.enabled()
	if err != nil {
		return nil, err
	}
	if !enabled {
		return create()
	}

	params := req.GetParameters()
	proof := brokerRequest{Verb: "lookup", Namespace: params[metadataPrefix+"pvc/namespace"], PVCName: params[metadataPrefix+"pvc/name"], PVName: params[metadataPrefix+"pv/name"]}
	if proof.Namespace == "" || proof.PVCName == "" || proof.PVName != req.GetName() {
		return nil, status.Error(codes.FailedPrecondition, "the CSI provisioner must supply matching PVC and PV metadata")
	}
	claim, err := c.Nodes.CoreV1().PersistentVolumeClaims(proof.Namespace).Get(ctx, proof.PVCName, metav1.GetOptions{})
	if err != nil {
		return nil, readError("PVC", err)
	}
	proof.PVCUID = string(claim.UID)
	if !ids.IsUUID(proof.PVCUID) || proof.PVName != "pvc-"+proof.PVCUID || claim.DeletionTimestamp != nil {
		return nil, status.Error(codes.FailedPrecondition, "the live PVC does not match the provisioner's request")
	}
	if !supportedClaim(&claim.Spec) {
		return create()
	}
	if err := c.checkClass(ctx); err != nil {
		return nil, err
	}
	if (claim.Spec.VolumeName != "" && claim.Spec.VolumeName != proof.PVName) || claim.Spec.Resources.Requests.Storage().Value() > sizeBytes(body.SizeBytes) {
		return nil, status.Error(codes.FailedPrecondition, "the PVC binding or capacity changed")
	}
	// Look up the permanent receipt before invoking even an idempotent create.
	// The service's POST replay window can expire before the sidecar recovers.
	prior, err := c.Sandbox.call(ctx, proof)
	if err != nil {
		return nil, err
	}
	if *prior.Volume != "" {
		v, err := c.Blockstore.GetVolume(ctx, cfg.Org, cfg.Project, *prior.Volume)
		if err != nil {
			return nil, cloudcsi.APIStatus(err, nil)
		}
		limit := req.GetCapacityRange().GetLimitBytes()
		if !matchesVolume(cfg, v, *prior.Volume) || (v.Status != "available" && v.Status != "in-use") ||
			sizeBytes(v.SizeBytes) < sizeBytes(body.SizeBytes) || (limit > 0 && sizeBytes(v.SizeBytes) > limit) {
			return nil, status.Error(codes.AlreadyExists, "recorded PVC volume is incompatible with this request")
		}
		return v, nil
	}
	if claim.Spec.VolumeName != "" || claim.Status.Phase != corev1.ClaimPending ||
		claim.Annotations["volume.kubernetes.io/selected-node"] == "" ||
		claim.Annotations["volume.kubernetes.io/storage-provisioner"] != Driver {
		return nil, status.Error(codes.FailedPrecondition, "a new ezgh-gp1 volume requires a pending PVC selected for provisioning")
	}
	v, err := create()
	if err != nil {
		return nil, err
	}
	if !matchesVolume(cfg, v, v.Slug) || v.SizeBytes != body.SizeBytes || v.Status != "available" ||
		v.Attachment != nil || v.Modification != nil {
		return nil, status.Error(codes.FailedPrecondition, "Block Storage returned an incompatible provisioned volume")
	}
	// Finish this receipt even if the marker disappeared during provisioning.
	proof.Verb, proof.Volume = "provision", v.Slug
	if _, err := c.Sandbox.call(ctx, proof); err != nil {
		return nil, err
	}
	return v, nil
}
