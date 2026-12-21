package blockstore

import (
	"net/http"
	"os"
	"sync"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

const (
	pvcUID    = "f36e7cce-08ec-4cc4-834c-8b8f9274e814"
	pvcName   = "data-index-0"
	pvName    = "pvc-" + pvcUID
	nodeName  = "sbx-0123456789ab"
	namespace = "media"
)

func managedClass() *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "ezgh-gp1"},
		Provisioner: Driver, Parameters: map[string]string{"type": "gp1", fstypeKey: "ext4"},
		VolumeBindingMode:    ptr.To(storagev1.VolumeBindingWaitForFirstConsumer),
		AllowVolumeExpansion: ptr.To(true),
	}
}

func managedClaim() *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: pvcName, UID: pvcUID, Annotations: map[string]string{
			"volume.kubernetes.io/selected-node": nodeName, "volume.kubernetes.io/storage-provisioner": Driver,
		}},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: ptr.To("ezgh-gp1"), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			VolumeMode: ptr.To(corev1.PersistentVolumeFilesystem),
			Resources:  corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}},
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
	}
}

func managedCreate() *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{Name: pvName, Parameters: map[string]string{
		metadataPrefix + "pvc/namespace": namespace, metadataPrefix + "pvc/name": pvcName, metadataPrefix + "pv/name": pvName,
		"type": "gp1",
	}, VolumeCapabilities: mountCap("ext4"), CapacityRange: &csi.CapacityRange{RequiredBytes: 10 * gib}}
}

func TestSandboxProvisionRecordsBeforeReplyAndReusesReceipt(t *testing.T) {
	c, f := newController(t, managedClaim(), managedClass())
	var mu sync.Mutex
	receipt := ""
	expected := brokerRequest{Namespace: namespace, PVCName: pvcName, PVCUID: pvcUID, PVName: pvName}
	c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) {
		mu.Lock()
		defer mu.Unlock()
		want := expected
		want.Verb = in.Verb
		switch in.Verb {
		case "lookup":
			writeJSON(w, 200, map[string]any{"volume": receipt})
		case "provision":
			want.Volume = testVolume
			if receipt != "" {
				t.Error("replaced an existing proof")
			}
			receipt = in.Volume
			w.WriteHeader(503) // durable write, lost reply
		default:
			t.Error(in)
			w.WriteHeader(400)
		}
		if want != in {
			t.Errorf("wire: %+v, want %+v", in, want)
		}
	})
	req := managedCreate()
	if got, err := c.CreateVolume(t.Context(), req); code(err) != codes.Unavailable || got != nil {
		t.Fatalf("acknowledged unconfirmed creation: %v %v", got, err)
	}
	got, err := c.CreateVolume(t.Context(), req)
	if err != nil || got.GetVolume().GetVolumeId() != testVolume || len(f.posts("/volumes")) != 1 {
		t.Fatalf("creation replay: %v %v %v", got, err, f.posts("/volumes"))
	}
	// Even after Block Storage's idempotency window a missing disk must not
	// silently become the first link in another create chain.
	delete(f.volumes, testVolume)
	if got, err := c.CreateVolume(t.Context(), req); err == nil || got != nil || len(f.posts("/volumes")) != 1 {
		t.Fatalf("replaced missing volume: %v %v", got, err)
	}
}

func TestSandboxProvisionChecksLiveClaimAndProof(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*corev1.PersistentVolumeClaim, *storagev1.StorageClass, *csi.CreateVolumeRequest)
	}{
		{"recreated PVC", func(p *corev1.PersistentVolumeClaim, _ *storagev1.StorageClass, _ *csi.CreateVolumeRequest) {
			p.UID = "e3b2cf62-e8a1-4723-a2c4-4ef3b9c33e16"
		}},
		{"no metadata", func(_ *corev1.PersistentVolumeClaim, _ *storagev1.StorageClass, r *csi.CreateVolumeRequest) {
			r.Parameters = nil
		}},
		{"different request name", func(_ *corev1.PersistentVolumeClaim, _ *storagev1.StorageClass, r *csi.CreateVolumeRequest) {
			r.Name = "pvc-other"
		}},
		{"different PV name", func(_ *corev1.PersistentVolumeClaim, _ *storagev1.StorageClass, r *csi.CreateVolumeRequest) {
			r.Parameters[metadataPrefix+"pv/name"] = "other"
		}},
		{"deleting PVC", func(p *corev1.PersistentVolumeClaim, _ *storagev1.StorageClass, _ *csi.CreateVolumeRequest) {
			p.DeletionTimestamp = ptr.To(metav1.Now())
		}},
		{"wrong class driver", func(_ *corev1.PersistentVolumeClaim, sc *storagev1.StorageClass, _ *csi.CreateVolumeRequest) {
			sc.Provisioner = "other"
		}},
		{"prebound", func(p *corev1.PersistentVolumeClaim, _ *storagev1.StorageClass, _ *csi.CreateVolumeRequest) {
			p.Spec.VolumeName = "static"
		}},
		{"unselected", func(p *corev1.PersistentVolumeClaim, _ *storagev1.StorageClass, _ *csi.CreateVolumeRequest) {
			delete(p.Annotations, "volume.kubernetes.io/selected-node")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sc, req := managedClaim(), managedClass(), managedCreate()
			tc.change(p, sc, req)
			c, f := newController(t, p, sc)
			c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) {
				if in.Verb != "lookup" {
					t.Errorf("unexpected request: %+v", in)
				}
				writeJSON(w, 200, map[string]string{"volume": ""})
			})
			if _, err := c.CreateVolume(t.Context(), req); err == nil || len(f.posts("/volumes")) != 0 {
				t.Fatalf("invalid intent created a volume: %v", err)
			}
		})
	}
}

func TestSandboxMarkerGatesNewWorkOnly(t *testing.T) {
	c, f := newController(t)
	c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) { t.Errorf("unexpected call: %+v", in) })
	if err := os.Remove(c.Sandbox.EnabledFile); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateVolume(t.Context(), managedCreate()); err != nil || len(f.posts("/volumes")) != 1 {
		t.Fatalf("ordinary create: %v", err)
	}
	if _, err := c.ControllerPublishVolume(t.Context(), &csi.ControllerPublishVolumeRequest{
		NodeId: testSandbox, VolumeId: testVolume, VolumeCapability: mountCap("ext4")[0],
	}); code(err) != codes.FailedPrecondition {
		t.Fatalf("Sandbox publish without marker: %v", err)
	}
}

func TestSandboxMarkerRemovalDoesNotLoseReceipt(t *testing.T) {
	c, f := newController(t, managedClaim(), managedClass())
	c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) {
		switch in.Verb {
		case "lookup":
			if err := os.Remove(c.Sandbox.EnabledFile); err != nil {
				t.Error(err)
			}
			writeJSON(w, 200, map[string]string{"volume": ""})
		case "provision":
			w.WriteHeader(503)
		default:
			t.Errorf("unexpected request %+v", in)
		}
	})
	if got, err := c.CreateVolume(t.Context(), managedCreate()); code(err) != codes.Unavailable || got != nil || len(f.posts("/volumes")) != 1 {
		t.Fatalf("lost proof after marker disappeared: %v %v", got, err)
	}
}
