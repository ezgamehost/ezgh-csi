package blockstore

import (
	"context"
	"net/http"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ezgamehost/ezgh-csi/internal/cloud/config"
	cloudcsi "github.com/ezgamehost/ezgh-csi/internal/cloud/csi"
	"github.com/ezgamehost/ezgh-csi/internal/ezghclient"
	"github.com/ezgamehost/ezgh-csi/internal/ezghclient/apiclient"
	"github.com/ezgamehost/ezgh-csi/internal/ezghclient/blockstoreapi"
	"github.com/ezgamehost/ezgh-csi/internal/kit/ids"
)

// reclaim is reached only from CSI DeleteVolume. A protected ordinal can
// take a different claim only after this cluster's explicit, authorized
// deletion. Neither a disappearing disk nor a lost reply establishes that.
func (c *Controller) reclaim(ctx context.Context, cfg config.Config, id string, missing bool) (*csi.DeleteVolumeResponse, error) {
	if !ids.IsUUID(cfg.ClusterUUID) {
		return nil, status.Error(codes.FailedPrecondition, "cluster identity is unavailable")
	}
	verb := "reclaim"
	if missing {
		// Read only: never establish a new intent or try a blind DELETE
		// when there was no matching live, cluster-owned volume.
		verb = "replay"
	}
	receipt, err := c.Sandbox.call(ctx, brokerRequest{Verb: verb, Volume: id})
	if err != nil {
		return nil, err
	}
	if receipt.closed() || (missing && *receipt.Volume == "") {
		return &csi.DeleteVolumeResponse{}, nil
	}
	// WithIdempotencyKey in the copied client only overrides POST. Use
	// the same authenticated transport with an explicit key for DELETE.
	var op blockstoreapi.VolumeOperation
	res, err := c.Blockstore.API.Do(ctx, apiclient.Request{
		Method: http.MethodDelete, Path: apiclient.Path("/v1/organizations/{}/projects/{}/volumes/{}", cfg.Org, cfg.Project, id),
		IdempotencyKey: "csi-delete-" + cfg.ClusterUUID + "-" + id, Create: true,
	}, &op)
	if ezghclient.IsNotFound(err) {
		return nil, status.Error(codes.FailedPrecondition, "no verified Block Storage delete receipt")
	}
	if err != nil {
		return nil, cloudcsi.APIStatus(err, map[string]codes.Code{"volume_in_use": codes.FailedPrecondition})
	}
	if res.Status != http.StatusAccepted || op.ID == "" || op.Type != "DeleteVolume" ||
		(op.Status != "queued" && op.Status != "running" && op.Status != "succeeded") ||
		op.Volume.Slug != id || !cloudcsi.Owned(cfg, op.Volume.Tags) ||
		op.Volume.ID == "" || op.Target.ID != op.Volume.ID {
		return nil, status.Error(codes.Unavailable, "invalid Block Storage delete receipt")
	}
	if _, err := c.Sandbox.call(ctx, brokerRequest{Verb: "reclaimed", Volume: id}); err != nil {
		return nil, err
	}
	return &csi.DeleteVolumeResponse{}, nil
}
