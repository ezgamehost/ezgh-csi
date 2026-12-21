package blockstore

import (
	"context"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
)

const (
	testSandbox = "sbx_0123456789ab"
	testVolume  = "vol_000000000001"
)

func TestSandboxNeedsBrokerEvenOnUnpublish(t *testing.T) {
	c, f := newController(t)
	if _, err := c.ControllerPublishVolume(t.Context(), &csi.ControllerPublishVolumeRequest{
		NodeId: testSandbox, VolumeId: testVolume, VolumeCapability: mountCap("ext4")[0],
	}); code(err) != codes.FailedPrecondition {
		t.Errorf("publish with no broker: %v", err)
	}
	if _, err := c.ControllerUnpublishVolume(t.Context(), &csi.ControllerUnpublishVolumeRequest{
		NodeId: testSandbox, VolumeId: testVolume,
	}); code(err) != codes.FailedPrecondition {
		t.Errorf("unpublish with no receipt: %v", err)
	}
	for _, node := range []string{"", "sbx-malformed", "sbx_invalid"} {
		if _, err := c.ControllerUnpublishVolume(t.Context(), &csi.ControllerUnpublishVolumeRequest{NodeId: node, VolumeId: testVolume}); err == nil {
			t.Errorf("unidentified unpublish succeeded for %q", node)
		}
	}
	if len(f.reqs) != 0 {
		t.Fatalf("misrouted request to public API: %v", f.reqs)
	}
}

func TestSandboxBlocksOnlineGrowthAndDelete(t *testing.T) {
	c, f := newController(t)
	v := map[string]any{"slug": testVolume, "status": "in-use", "tags": ours, "sizeBytes": "1073741824",
		"sandboxAttachment": map[string]any{"sandbox": testSandbox, "state": "attached"}}
	f.volumes[testVolume] = v
	expand := func(ctx context.Context, size int64) (*csi.ControllerExpandVolumeResponse, error) {
		return c.ControllerExpandVolume(ctx, &csi.ControllerExpandVolumeRequest{
			VolumeId: testVolume, VolumeCapability: mountCap("ext4")[0], CapacityRange: &csi.CapacityRange{RequiredBytes: size},
		})
	}
	if _, err := expand(t.Context(), 2*gib); code(err) != codes.FailedPrecondition {
		t.Fatalf("online growth: %v", err)
	}
	if _, err := c.DeleteVolume(t.Context(), &csi.DeleteVolumeRequest{VolumeId: testVolume}); code(err) != codes.FailedPrecondition {
		t.Fatalf("delete attached volume: %v", err)
	}
	for _, r := range f.reqs {
		if r.Method != "GET" {
			t.Fatalf("mutated an attached volume: %v", r)
		}
	}
	v["status"], v["sandboxAttachment"] = "available", nil
	got, err := expand(t.Context(), 2*gib)
	if err != nil || got.GetCapacityBytes() != 2*gib || !got.GetNodeExpansionRequired() {
		t.Fatalf("offline growth: %v %v", got, err)
	}
	v["status"], v["sandboxAttachment"] = "in-use", map[string]any{"sandbox": testSandbox, "state": "attached"}
	if _, err := expand(t.Context(), 2*gib); err != nil || len(f.posts("/modify")) != 1 {
		t.Fatalf("lost resize reply retried a completed grow: %v", err)
	}
}
