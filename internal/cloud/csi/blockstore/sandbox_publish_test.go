package blockstore

import (
	"maps"
	"net/http"
	"os"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/ezgamehost/ezgh-csi/internal/cloud/ccm"
)

const (
	nodeUID        = "bea520f1-5842-45df-8cbf-8fe1dae67709"
	podUID         = "6ef5c648-b0a2-4e8c-b7eb-8b9e84211aeb"
	pvUID          = "23d92741-a689-41e1-889f-467e7221a119"
	setUID         = "75f163b5-5699-4d9f-8ddd-642d25a06487"
	profile        = "ksp_abcdefghijkl"
	attachmentName = "csi-005dfe004aa7c550f9921f5061454632319c0a68c300bd81148238aa2c22b454"
)

type publishFixture struct {
	node   *corev1.Node
	reg    *storagev1.CSINode
	pod    *corev1.Pod
	set    *appsv1.StatefulSet
	pvc    *corev1.PersistentVolumeClaim
	pv     *corev1.PersistentVolume
	va     *storagev1.VolumeAttachment
	volume map[string]any
	req    *csi.ControllerPublishVolumeRequest
}

func newPublishFixture() *publishFixture {
	x := &publishFixture{}
	x.node = &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName, UID: nodeUID, Labels: map[string]string{ccm.SandboxLabel: "true"}, Annotations: map[string]string{
			"kubernetes.ezghcloud.com/sandbox-namespace": namespace,
			"kubernetes.ezghcloud.com/sandbox-pod-name":  "index-0",
			"kubernetes.ezghcloud.com/sandbox-pod-uid":   podUID,
			"kubernetes.ezghcloud.com/sandbox-profile":   profile,
			"kubernetes.ezghcloud.com/sandbox-attempt":   "2",
			"kubernetes.ezghcloud.com/sandbox-node-ipv4": "10.22.1.2",
			"kubernetes.ezghcloud.com/sandbox-node-ipv6": "fd12::2",
			"kubernetes.ezghcloud.com/sandbox-pod-ipv4":  "10.22.1.3",
			"kubernetes.ezghcloud.com/sandbox-pod-ipv6":  "fd12::3",
		}},
		Spec: corev1.NodeSpec{Unschedulable: true, ProviderID: "ezgh-sandbox://us-west-1/" + testSandbox,
			Taints: []corev1.Taint{{Key: "kubernetes.ezghcloud.com/sandbox", Value: "true", Effect: corev1.TaintEffectNoSchedule}}},
	}
	x.reg = &storagev1.CSINode{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName, OwnerReferences: []metav1.OwnerReference{{Kind: "Node", APIVersion: "v1", Name: nodeName, UID: nodeUID}}},
		Spec:       storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{{Name: Driver, NodeID: testSandbox, Allocatable: &storagev1.VolumeNodeResources{Count: ptr.To(int32(1))}}}},
	}
	x.pod = &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "index-0", Namespace: namespace, UID: podUID, Annotations: map[string]string{ccm.SandboxProfileAnnotation: profile},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "index", UID: setUID, Controller: ptr.To(true)}}},
		Spec: corev1.PodSpec{NodeName: nodeName, SchedulerName: ccm.SandboxScheduler, NodeSelector: map[string]string{ccm.SandboxLabel: "true"},
			Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvcName}}}},
		},
	}
	x.pvc = managedClaim()
	x.set = &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "index", UID: setUID, Namespace: namespace}, Spec: appsv1.StatefulSetSpec{
		Replicas:             ptr.To(int32(1)),
		VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}, Spec: *x.pvc.Spec.DeepCopy()}},
	}}
	x.pvc.Spec.VolumeName = pvName
	x.pvc.Status.Phase = corev1.ClaimBound
	x.pv = &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: pvName, UID: pvUID, Annotations: map[string]string{"pv.kubernetes.io/provisioned-by": Driver}},
		Spec: corev1.PersistentVolumeSpec{StorageClassName: "ezgh-gp1", AccessModes: x.pvc.Spec.AccessModes, VolumeMode: x.pvc.Spec.VolumeMode,
			Capacity:               x.pvc.Spec.Resources.Requests.DeepCopy(),
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: Driver, VolumeHandle: testVolume, FSType: "ext4"}},
			ClaimRef:               &corev1.ObjectReference{Namespace: namespace, Name: pvcName, UID: pvcUID},
		},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
	x.va = &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: attachmentName, UID: "b458a41f-711d-40c7-b9e6-f38b6194a02a"},
		Spec:       storagev1.VolumeAttachmentSpec{Attacher: Driver, NodeName: nodeName, Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: ptr.To(pvName)}},
	}
	x.volume = map[string]any{"slug": testVolume, "volumeType": "gp1", "source": map[string]any{"kind": "empty"}, "sizeBytes": "10737418240", "status": "available", "region": "us-west-1", "tags": ours}
	x.req = &csi.ControllerPublishVolumeRequest{VolumeId: testVolume, NodeId: testSandbox, VolumeCapability: mountCap("ext4")[0]}
	return x
}

func (x *publishFixture) controller(t *testing.T) (*Controller, *fakeEZGH) {
	c, f := newController(t, x.node, x.reg, x.pod, x.set, x.pvc, x.pv, x.va, managedClass())
	f.volumes[testVolume] = x.volume
	return c, f
}

func TestSandboxPublishChecksLiveBindingAndBroker(t *testing.T) {
	x := newPublishFixture()
	x.pvc.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: x.set.Name, UID: x.set.UID}}
	c, f := x.controller(t)
	c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) {
		want := brokerRequest{Verb: "publish", NodeUID: nodeUID, PodUID: podUID, PVCUID: pvcUID, PVCName: pvcName, PVUID: pvUID, PVName: pvName,
			Namespace: namespace, Attempt: 2, SandboxID: testSandbox, Volume: testVolume}
		if in != want {
			t.Errorf("publish request: %+v", in)
		}
		writeJSON(w, 200, map[string]any{"volume": testVolume, "sandboxId": testSandbox, "generation": 7, "format": true})
	})
	want := map[string]string{"volume": testVolume, "sandboxId": testSandbox, "generation": "7", "capacityBytes": "10737418240", "format": "true", "podUid": podUID, "pvName": pvName}
	for _, mode := range []csi.VolumeCapability_AccessMode_Mode{csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER} {
		x.req.VolumeCapability.AccessMode.Mode = mode
		got, err := c.ControllerPublishVolume(t.Context(), x.req)
		if err != nil || !maps.Equal(got.GetPublishContext(), want) {
			t.Fatalf("publish: %v %v", got, err)
		}
		x.volume["status"] = "in-use"
		x.volume["sandboxAttachment"] = map[string]any{"sandbox": testSandbox, "state": "attached"}
	}
	if len(f.posts("")) != 0 {
		t.Error("used Compute or a direct volume mutation for a Sandbox")
	}
	// All local facts and tags are still valid. Only the region can prove
	// this specific volume came from the enrolled provisioner.
	c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) { w.WriteHeader(412) })
	if _, err := c.ControllerPublishVolume(t.Context(), x.req); code(err) != codes.FailedPrecondition {
		t.Fatalf("forged PV: %v", err)
	}
}

func TestSandboxRejectsSubstitutionBeforePublish(t *testing.T) {
	for name, change := range map[string]func(*publishFixture){
		"provider":                func(x *publishFixture) { x.node.Spec.ProviderID = "ezgh://us-west-1/ins_abcdefghijkl" },
		"unprotected":             func(x *publishFixture) { x.node.Labels = nil },
		"missing attempt":         func(x *publishFixture) { delete(x.node.Annotations, "kubernetes.ezghcloud.com/sandbox-attempt") },
		"retiring Node":           func(x *publishFixture) { x.node.DeletionTimestamp = ptr.To(metav1.Now()) },
		"CSINode reuse":           func(x *publishFixture) { x.reg.OwnerReferences[0].UID = pvUID },
		"unexpected CSI topology": func(x *publishFixture) { x.reg.Spec.Drivers[0].TopologyKeys = []string{"unverified"} },
		"stale StatefulSet claim owner": func(x *publishFixture) {
			x.pvc.OwnerReferences = []metav1.OwnerReference{{Kind: "StatefulSet", Name: x.set.Name, UID: pvUID}}
		},
		"stale Pod claim owner": func(x *publishFixture) {
			x.pvc.OwnerReferences = []metav1.OwnerReference{{Kind: "Pod", Name: x.pod.Name, UID: pvUID}}
		},
		"CSI limit":          func(x *publishFixture) { x.reg.Spec.Drivers[0].Allocatable = nil },
		"wrong Pod UID":      func(x *publishFixture) { x.pod.UID = pvUID },
		"wrong assignment":   func(x *publishFixture) { x.pod.Spec.NodeName = "another" },
		"wrong profile":      func(x *publishFixture) { x.pod.Annotations = nil },
		"retiring Pod":       func(x *publishFixture) { x.pod.DeletionTimestamp = ptr.To(metav1.Now()) },
		"recreated set":      func(x *publishFixture) { x.set.UID = nodeUID },
		"another ordinal":    func(x *publishFixture) { x.pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "data-index-1" },
		"second claim":       func(x *publishFixture) { x.pod.Spec.Volumes = append(x.pod.Spec.Volumes, x.pod.Spec.Volumes[0]) },
		"different template": func(x *publishFixture) { x.set.Spec.VolumeClaimTemplates[0].Name = "other" },
		"stale claim":        func(x *publishFixture) { x.pv.Spec.ClaimRef.UID = pvUID },
		"snapshot": func(x *publishFixture) {
			x.pvc.Spec.DataSource = &corev1.TypedLocalObjectReference{Kind: "VolumeSnapshot", Name: "other"}
		},
		"different handle":   func(x *publishFixture) { x.pv.Spec.CSI.VolumeHandle = "vol_000000000002" },
		"unbound":            func(x *publishFixture) { x.pvc.Status.Phase = corev1.ClaimPending },
		"topology":           func(x *publishFixture) { x.pv.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{} },
		"secret":             func(x *publishFixture) { x.pv.Spec.CSI.NodePublishSecretRef = &corev1.SecretReference{Name: "admin"} },
		"wrong attachment":   func(x *publishFixture) { x.va.Spec.Source.PersistentVolumeName = ptr.To("other") },
		"deleted attachment": func(x *publishFixture) { x.va.DeletionTimestamp = ptr.To(metav1.Now()) },
		"foreign cluster":    func(x *publishFixture) { x.volume["tags"] = nil },
		"another Sandbox": func(x *publishFixture) {
			x.volume["sandboxAttachment"] = map[string]any{"sandbox": "sbx_0123456789ac", "state": "attached"}
			x.volume["status"] = "in-use"
		},
		"Compute owner":     func(x *publishFixture) { x.volume["attachment"] = map[string]any{"instance": "ins_0123456789ab"} },
		"region":            func(x *publishFixture) { x.volume["region"] = "other" },
		"wrong capacity":    func(x *publishFixture) { x.volume["sizeBytes"] = "2147483648" },
		"raw block":         func(x *publishFixture) { x.req.VolumeCapability = blockCap() },
		"unsupported mount": func(x *publishFixture) { x.req.VolumeCapability.GetMount().MountFlags = []string{"bind"} },
		"read only claim":   func(x *publishFixture) { x.pod.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly = true },
	} {
		t.Run(name, func(t *testing.T) {
			x := newPublishFixture()
			change(x)
			c, f := x.controller(t)
			c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) { t.Errorf("unexpected publish: %+v", in) })
			if got, err := c.ControllerPublishVolume(t.Context(), x.req); err == nil || got != nil || len(f.posts("")) != 0 {
				t.Fatalf("publish: %v %v", got, err)
			}
		})
	}
}

func TestSandboxRechecksBindingAfterPublish(t *testing.T) {
	for _, change := range []string{"VolumeAttachment", "marker"} {
		t.Run(change, func(t *testing.T) {
			x := newPublishFixture()
			c, _ := x.controller(t)
			c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) {
				var err error
				if change == "VolumeAttachment" {
					err = c.Nodes.StorageV1().VolumeAttachments().Delete(t.Context(), attachmentName, metav1.DeleteOptions{})
				} else {
					err = os.Remove(c.Sandbox.EnabledFile)
				}
				if err != nil {
					t.Error(err)
				}
				writeJSON(w, 200, map[string]any{"volume": testVolume, "sandboxId": testSandbox, "generation": 7})
			})
			if got, err := c.ControllerPublishVolume(t.Context(), x.req); err == nil || got != nil {
				t.Fatalf("stale success: %v %v", got, err)
			}
		})
	}
}

func TestSandboxPublishRequiresActiveGeneration(t *testing.T) {
	for _, tc := range []struct {
		generation int64
		closed     bool
	}{{0, false}, {-1, false}, {1, true}} {
		x := newPublishFixture()
		c, _ := x.controller(t)
		c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) {
			writeJSON(w, 200, map[string]any{"volume": testVolume, "sandboxId": testSandbox, "generation": tc.generation, "closed": tc.closed})
		})
		if got, err := c.ControllerPublishVolume(t.Context(), x.req); code(err) != codes.FailedPrecondition || got != nil {
			t.Fatalf("accepted inactive generation: %v %v", got, err)
		}
	}
}
