// Package blockstore is the CSI driver blockstore.csi.ezghcloud.com: EZGH Block Storage volumes
// as PersistentVolumes. The controller runs on the control-plane VMs as the cluster's Bot; the
// node plugin runs in the blockstore-csi add-on and on storage-capable Sandbox guests.
package blockstore

import (
	"context"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Driver is the CSI driver's name.
const Driver = "blockstore.csi.ezghcloud.com"

// Version is the driver's version, the add-on bundle's.
const Version = "0.2.0"

// Identity is the CSI Identity service. Compute supports online growth.
type Identity struct {
	csi.UnimplementedIdentityServer
	Offline bool // Sandbox guest expansion requires a new, detached publication.
}

func (Identity) GetPluginInfo(context.Context, *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{Name: Driver, VendorVersion: Version}, nil
}

func (i Identity) GetPluginCapabilities(context.Context, *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	expansion := csi.PluginCapability_VolumeExpansion_ONLINE
	if i.Offline {
		expansion = csi.PluginCapability_VolumeExpansion_OFFLINE
	}
	return &csi.GetPluginCapabilitiesResponse{Capabilities: []*csi.PluginCapability{
		{Type: &csi.PluginCapability_Service_{Service: &csi.PluginCapability_Service{Type: csi.PluginCapability_Service_CONTROLLER_SERVICE}}},
		{Type: &csi.PluginCapability_VolumeExpansion_{VolumeExpansion: &csi.PluginCapability_VolumeExpansion{Type: expansion}}},
	}}, nil
}

func (Identity) Probe(context.Context, *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{Ready: wrapperspb.Bool(true)}, nil
}
