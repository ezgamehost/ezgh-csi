package blockstore

import (
	"net/http"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
)

func deletion() map[string]any {
	const uuid = "0190c0de-0000-7000-8000-000000000002"
	return map[string]any{
		"id": "op-1", "type": "DeleteVolume", "status": "running", "target": map[string]any{"id": uuid},
		"volume": map[string]any{"id": uuid, "slug": testVolume, "status": "deleting", "tags": ours},
	}
}

func TestSandboxReclaimReplaysAfterLostAcknowledgement(t *testing.T) {
	c, f := newController(t)
	f.volumes[testVolume] = map[string]any{"slug": testVolume, "tags": ours, "status": "available"}
	f.answer["DELETE /volumes/"+testVolume] = func(w http.ResponseWriter, _ map[string]any) {
		delete(f.volumes, testVolume)
		writeJSON(w, 202, deletion())
	}
	var mu sync.Mutex
	var calls []string
	c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, in.Verb)
		if in != (brokerRequest{Verb: in.Verb, Volume: testVolume}) {
			t.Errorf("unexpected scope: %+v", in)
		}
		f.mu.Lock()
		_, exists := f.volumes[testVolume]
		f.mu.Unlock()
		if exists != (in.Verb == "reclaim") {
			t.Errorf("wrong reclaim order: %v", calls)
		}
		switch len(calls) {
		case 1:
			w.WriteHeader(http.StatusConflict) // active attachment
		case 3:
			w.WriteHeader(http.StatusServiceUnavailable) // lost receipt
		default:
			writeJSON(w, 200, map[string]any{"volume": in.Volume, "closed": in.Verb == "reclaimed"})
		}
	})
	for _, want := range []codes.Code{codes.Aborted, codes.Unavailable, codes.OK} {
		_, err := c.DeleteVolume(t.Context(), &csi.DeleteVolumeRequest{VolumeId: testVolume})
		if code(err) != want {
			t.Fatalf("delete: got %v want %v", err, want)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(calls, []string{"reclaim", "reclaim", "reclaimed", "replay", "reclaimed"}) {
		t.Fatalf("calls: %v", calls)
	}
	var keys []string
	for _, r := range f.reqs {
		if r.Method == "DELETE" {
			keys = append(keys, r.Key)
		}
	}
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("unexpected DELETE keys: %v", keys)
	}
}

func TestSandboxReclaimHonorsOwnershipAndProviderDenial(t *testing.T) {
	c, f := newController(t)
	vol := map[string]any{"slug": testVolume, "status": "available"}
	f.volumes[testVolume] = vol
	var mu sync.Mutex
	var calls int
	c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if in != (brokerRequest{Verb: "reclaim", Volume: testVolume}) {
			t.Errorf("unexpected final disposition: %+v", in)
		}
		writeJSON(w, 200, map[string]any{"volume": in.Volume, "closed": false})
	})
	reclaim := func(want codes.Code) {
		t.Helper()
		_, err := c.DeleteVolume(t.Context(), &csi.DeleteVolumeRequest{VolumeId: testVolume})
		if code(err) != want {
			t.Fatalf("delete: got %v want %v", err, want)
		}
	}
	reclaim(codes.OK) // not owned
	vol["tags"] = ours
	vol["attachment"] = map[string]any{"instance": "ins_aaaaaaaaaaaa"}
	reclaim(codes.FailedPrecondition)
	delete(vol, "attachment")
	f.deny["DELETE /volumes/"+testVolume] = "blockstore.volumes.delete"
	reclaim(codes.PermissionDenied)
	if _, ok := f.volumes[testVolume]; !ok {
		t.Fatal("deleted without authorization")
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("unexpected intents: %d", calls)
	}
}

func TestSandboxReclaimRequiresVerifiedDeletionAndFinalReceipt(t *testing.T) {
	for _, tt := range []struct {
		name      string
		change    func(map[string]any)
		confirmed bool
		want      codes.Code
	}{
		{"wrong target", func(v map[string]any) { v["target"] = map[string]any{"id": "other"} }, false, codes.Unavailable},
		{"wrong action", func(v map[string]any) { v["type"] = "CreateVolume" }, false, codes.Unavailable},
		{"failed", func(v map[string]any) { v["status"] = "failed" }, false, codes.Unavailable},
		{"wrong volume", func(v map[string]any) { v["volume"].(map[string]any)["slug"] = "vol_aaaaaaaaaaaa" }, false, codes.Unavailable},
		{"missing closure", nil, false, codes.Aborted},
		{"ordinary delete", nil, true, codes.OK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := newController(t)
			f.volumes[testVolume] = map[string]any{"slug": testVolume, "status": "available", "tags": ours}
			f.answer["DELETE /volumes/"+testVolume] = func(w http.ResponseWriter, _ map[string]any) {
				op := deletion()
				if tt.change != nil {
					tt.change(op)
				}
				writeJSON(w, 202, op)
			}
			c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) {
				if tt.change != nil && in.Verb != "reclaim" {
					t.Errorf("unexpected completion %+v", in)
				}
				writeJSON(w, 200, map[string]any{"volume": in.Volume, "closed": in.Verb == "reclaimed" && tt.confirmed})
			})
			if err := os.Remove(c.Sandbox.EnabledFile); err != nil {
				t.Fatal(err)
			} // cleanup survives marker revocation
			if _, err := c.DeleteVolume(t.Context(), &csi.DeleteVolumeRequest{VolumeId: testVolume}); code(err) != tt.want {
				t.Fatalf("got %v want %v", err, tt.want)
			}
		})
	}
}

func TestSandboxReclaimMissingDiskIsNotProof(t *testing.T) {
	for _, tt := range []struct {
		name, volume string
		closed       bool
		want         codes.Code
	}{
		{"unknown", "", false, codes.OK},
		{"already recorded", testVolume, true, codes.OK},
		{"pending but no positive replay", testVolume, false, codes.FailedPrecondition},
		{"wrong volume", "vol_aaaaaaaaaaaa", true, codes.Unavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := newController(t)
			c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) {
				if in != (brokerRequest{Verb: "replay", Volume: testVolume}) {
					t.Errorf("mutated missing volume: %+v", in)
				}
				writeJSON(w, 200, map[string]any{"volume": tt.volume, "closed": tt.closed})
			})
			if _, err := c.DeleteVolume(t.Context(), &csi.DeleteVolumeRequest{VolumeId: testVolume}); code(err) != tt.want {
				t.Fatalf("got %v want %v", err, tt.want)
			}
			if tt.want != codes.FailedPrecondition && len(f.reqs) != 1 {
				t.Fatalf("blind delete: %+v", f.reqs)
			}
		})
	}
}
