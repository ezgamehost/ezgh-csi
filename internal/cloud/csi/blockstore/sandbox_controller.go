package blockstore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/ezgamehost/ezgh-csi/internal/cloud/ccm"
	"github.com/ezgamehost/ezgh-csi/internal/cloud/config"
	cloudcsi "github.com/ezgamehost/ezgh-csi/internal/cloud/csi"
	"github.com/ezgamehost/ezgh-csi/internal/ezghclient/apiclient"
	"github.com/ezgamehost/ezgh-csi/internal/ezghclient/blockstoreapi"
	"github.com/ezgamehost/ezgh-csi/internal/kit/ids"
)

// The vendored CLI client predates sandboxAttachment. Decode the additive
// field alongside its unmodified resource using the same authenticated client.
type volumeView struct {
	blockstoreapi.Volume
	SandboxAttachment *struct {
		Sandbox string `json:"sandbox"`
		State   string `json:"state"`
	} `json:"sandboxAttachment"`
}

func (c *Controller) volume(ctx context.Context, cfg config.Config, id string) (*volumeView, error) {
	var v volumeView
	path := apiclient.Path("/v1/organizations/{}/projects/{}/volumes/{}", cfg.Org, cfg.Project, id)
	_, err := c.Blockstore.API.Do(ctx, apiclient.Request{Method: http.MethodGet, Path: path}, &v)
	return &v, err
}

func (c *Controller) publishSandbox(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	if !sandboxID(req.GetNodeId()) || !volumeID(req.GetVolumeId()) {
		return nil, status.Error(codes.InvalidArgument, "invalid Sandbox volume or node ID")
	}
	if err := c.Sandbox.requireEnabled(); err != nil {
		return nil, err
	}
	if req.GetReadonly() || !sandboxCapability(req.GetVolumeCapability()) {
		return nil, status.Error(codes.InvalidArgument, "Sandbox storage requires an ext4 ReadWriteOnce filesystem")
	}
	cfg, err := c.config()
	if err != nil {
		return nil, err
	}
	binding, err := c.binding(ctx, cfg.Region, req.GetNodeId(), req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	v, err := c.volume(ctx, cfg, binding.Volume)
	if err != nil {
		return nil, cloudcsi.APIStatus(err, nil)
	}
	if !matchesVolume(cfg, &v.Volume, binding.Volume) || binding.capacity != sizeBytes(v.SizeBytes) ||
		v.Attachment != nil || v.Modification != nil || !v.attachable(binding.SandboxID) {
		return nil, status.Error(codes.FailedPrecondition, "Block Storage volume is incompatible, changing or attached to another worker")
	}
	// Only the regional broker can attest the original dynamic create and
	// authorize an export on this attempt. It rejects a closed generation.
	result, err := c.Sandbox.call(ctx, binding.brokerRequest)
	if err != nil {
		return nil, err
	}
	// Opening an export may outlive its Pod or VolumeAttachment. Never pass a
	// stale success to kubelet. Regional cleanup still owns the original tuple.
	current, err := c.binding(ctx, cfg.Region, req.GetNodeId(), req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	if *current != *binding {
		return nil, status.Error(codes.FailedPrecondition, "Sandbox attachment changed while publishing")
	}
	if err := c.Sandbox.requireEnabled(); err != nil {
		return nil, err
	}
	return &csi.ControllerPublishVolumeResponse{PublishContext: map[string]string{
		"sandboxId": binding.SandboxID, "volume": binding.Volume, "generation": strconv.FormatInt(result.Generation, 10),
		"format": strconv.FormatBool(result.Format), "capacityBytes": v.SizeBytes, "podUid": binding.PodUID, "pvName": binding.PVName,
	}}, nil
}

func (v *volumeView) attachable(sandbox string) bool {
	a := v.SandboxAttachment
	if a == nil {
		return v.Status == "available"
	}
	return v.Status == "in-use" && a.Sandbox == sandbox && (a.State == "attaching" || a.State == "attached")
}

type publishBinding struct {
	brokerRequest
	capacity      int64
	attachmentUID types.UID
}

func (c *Controller) binding(ctx context.Context, region, sandbox, volume string) (*publishBinding, error) {
	core, storage := c.Nodes.CoreV1(), c.Nodes.StorageV1()
	nodeName := ccm.SandboxNodePrefix + strings.TrimPrefix(sandbox, "sbx_")
	n, err := core.Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, readError("Node", err)
	}
	b, err := ccm.SandboxReservation(n, region)
	if err != nil || b == nil || b.SandboxID != sandbox || n.DeletionTimestamp != nil {
		return nil, status.Error(codes.FailedPrecondition, "invalid Sandbox Node reservation")
	}
	reg, err := storage.CSINodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, readError("CSINode", err)
	}
	if !registered(reg, n, b.SandboxID) {
		return nil, status.Error(codes.FailedPrecondition, "Sandbox CSI driver is not registered for this Node")
	}
	pod, err := core.Pods(b.Namespace).Get(ctx, b.PodName, metav1.GetOptions{})
	if err != nil {
		return nil, readError("Pod", err)
	}
	if pod.UID != b.PodUID || pod.DeletionTimestamp != nil || pod.Spec.NodeName != nodeName ||
		pod.Spec.SchedulerName != ccm.SandboxScheduler || pod.Spec.NodeSelector[ccm.SandboxLabel] != "true" ||
		pod.Annotations[ccm.SandboxProfileAnnotation] != b.Profile || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return nil, status.Error(codes.FailedPrecondition, "Pod does not match the Sandbox reservation")
	}
	claim, err := c.replicaClaim(ctx, pod)
	if err != nil {
		return nil, err
	}
	if err := c.checkClass(ctx); err != nil {
		return nil, err
	}
	pv, err := core.PersistentVolumes().Get(ctx, claim.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return nil, readError("PV", err)
	}
	if !boundVolume(pv, claim, volume) {
		return nil, status.Error(codes.FailedPrecondition, "Sandbox PV does not match the bound claim and volume")
	}
	// Kubernetes pkg/volume/csi.getAttachmentName uses the volume handle,
	// driver and Node name, in that order. Read this one object, never a list.
	name := fmt.Sprintf("csi-%x", sha256.Sum256([]byte(volume+Driver+nodeName)))
	va, err := storage.VolumeAttachments().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, readError("VolumeAttachment", err)
	}
	if !ids.IsUUID(string(va.UID)) || va.DeletionTimestamp != nil || va.Spec.NodeName != nodeName || va.Spec.Attacher != Driver ||
		va.Spec.Source.InlineVolumeSpec != nil || ptr.Deref(va.Spec.Source.PersistentVolumeName, "") != pv.Name {
		return nil, status.Error(codes.FailedPrecondition, "Sandbox VolumeAttachment is stale or does not match the PV")
	}
	return &publishBinding{brokerRequest: brokerRequest{Verb: "publish", SandboxID: sandbox, NodeUID: string(n.UID),
		PodUID: string(pod.UID), Namespace: pod.Namespace, Attempt: b.Attempt, PVCName: claim.Name, PVCUID: string(claim.UID),
		PVName: pv.Name, PVUID: string(pv.UID), Volume: volume}, capacity: pv.Spec.Capacity.Storage().Value(), attachmentUID: va.UID}, nil
}

func registered(reg *storagev1.CSINode, n *corev1.Node, sandbox string) bool {
	if reg.DeletionTimestamp != nil || len(reg.Spec.Drivers) != 1 {
		return false
	}
	d := reg.Spec.Drivers[0]
	if d.Name != Driver || d.NodeID != sandbox || len(d.TopologyKeys) != 0 || d.Allocatable == nil || ptr.Deref(d.Allocatable.Count, 0) != 1 {
		return false
	}
	for _, ref := range reg.OwnerReferences {
		if ref.Kind == "Node" && ref.APIVersion == "v1" && ref.Name == n.Name && ref.UID == n.UID {
			return true
		}
	}
	return false
}

// Resolve the live StatefulSet and derive the ordinal's claim. An owner
// reference alone, or a second PVC borrowed from a sibling, cannot authorize it.
func (c *Controller) replicaClaim(ctx context.Context, pod *corev1.Pod) (*corev1.PersistentVolumeClaim, error) {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.APIVersion != "apps/v1" || owner.Kind != "StatefulSet" || !ids.IsUUID(string(owner.UID)) {
		return nil, status.Error(codes.FailedPrecondition, "Sandbox PVC requires a controlling StatefulSet")
	}
	set, err := c.Nodes.AppsV1().StatefulSets(pod.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
	if err != nil {
		return nil, readError("StatefulSet", err)
	}
	suffix, ok := strings.CutPrefix(pod.Name, set.Name+"-")
	ordinal, err := strconv.ParseInt(suffix, 10, 32)
	var start int64
	if set.Spec.Ordinals != nil {
		start = int64(set.Spec.Ordinals.Start)
	}
	if set.UID != owner.UID || set.DeletionTimestamp != nil || !ok || err != nil || strconv.FormatInt(ordinal, 10) != suffix ||
		ordinal < start || ordinal >= start+int64(ptr.Deref(set.Spec.Replicas, 1)) || len(set.Spec.VolumeClaimTemplates) != 1 {
		return nil, status.Error(codes.FailedPrecondition, "Sandbox Pod is not an active StatefulSet ordinal with one claim")
	}
	tmpl := &set.Spec.VolumeClaimTemplates[0]
	if tmpl.Name == "" || !supportedClaim(&tmpl.Spec) || tmpl.Spec.VolumeName != "" {
		return nil, status.Error(codes.FailedPrecondition, "unsupported StatefulSet volume claim template")
	}
	name := tmpl.Name + "-" + pod.Name
	found := false
	for _, v := range pod.Spec.Volumes {
		if v.CSI != nil || v.Ephemeral != nil {
			return nil, status.Error(codes.FailedPrecondition, "inline Sandbox volumes are unsupported")
		}
		if p := v.PersistentVolumeClaim; p != nil {
			if found || v.Name != tmpl.Name || p.ClaimName != name || p.ReadOnly {
				return nil, status.Error(codes.FailedPrecondition, "Pod must use only its own StatefulSet claim")
			}
			found = true
		}
	}
	if !found {
		return nil, status.Error(codes.FailedPrecondition, "Pod does not reference its StatefulSet claim")
	}
	claim, err := c.Nodes.CoreV1().PersistentVolumeClaims(pod.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, readError("PVC", err)
	}
	if !ids.IsUUID(string(claim.UID)) || claim.DeletionTimestamp != nil || claim.Status.Phase != corev1.ClaimBound ||
		claim.Spec.VolumeName != "pvc-"+string(claim.UID) || !supportedClaim(&claim.Spec) ||
		claim.Spec.Resources.Requests.Storage().Value() < tmpl.Spec.Resources.Requests.Storage().Value() {
		return nil, status.Error(codes.FailedPrecondition, "StatefulSet claim is not bound to its dynamically provisioned PV")
	}
	// Retain normally has no owner reference. With explicit deletion
	// policies the StatefulSet controller must first reconcile obsolete
	// references from an earlier Pod or a previously deleted set.
	for _, ref := range claim.OwnerReferences {
		if (ref.Kind == "StatefulSet" && (ref.UID != set.UID || ref.Name != set.Name)) ||
			(ref.Kind == "Pod" && (ref.UID != pod.UID || ref.Name != pod.Name)) {
			return nil, status.Error(codes.FailedPrecondition, "StatefulSet claim has a stale retention owner")
		}
	}
	return claim, nil
}

func boundVolume(pv *corev1.PersistentVolume, claim *corev1.PersistentVolumeClaim, id string) bool {
	// The managed class has Topology=false. A PV with extra affinity,
	// options, secret refs or a different access mode is not its output.
	s := &pv.Spec
	r, v := s.ClaimRef, s.CSI
	return ids.IsUUID(string(pv.UID)) && pv.DeletionTimestamp == nil && pv.Status.Phase == corev1.VolumeBound &&
		pv.Annotations["pv.kubernetes.io/provisioned-by"] == Driver && pv.Name == claim.Spec.VolumeName &&
		s.StorageClassName == sandboxClass && s.NodeAffinity == nil && s.VolumeAttributesClassName == nil && len(s.MountOptions) == 0 &&
		filesystemRWO(s.AccessModes, s.VolumeMode) && s.Capacity.Storage().Value() >= claim.Spec.Resources.Requests.Storage().Value() &&
		r != nil && r.Name == claim.Name && r.Namespace == claim.Namespace && r.UID == claim.UID &&
		v != nil && v.Driver == Driver && v.VolumeHandle == id && !v.ReadOnly && v.FSType == "ext4" &&
		v.ControllerPublishSecretRef == nil && v.NodeStageSecretRef == nil && v.NodePublishSecretRef == nil &&
		v.ControllerExpandSecretRef == nil && v.NodeExpandSecretRef == nil
}
