package blockstore

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ezgamehost/ezgh-csi/internal/cloud/csi/blockstore/nbd"
	"github.com/ezgamehost/ezgh-csi/internal/kit/ids"
)

// sandboxGrant is the controller's immutable publication for a single guest.
// Every path is derived locally from the authenticated tuple and kubelet's
// layout. No publish context can select a host, device, socket or mount option.
type sandboxGrant struct {
	Export nbd.Export
	PodUID string
	PVName string
	Format bool
}

var wrongGrant = status.Error(codes.FailedPrecondition, "volume does not match this Sandbox publication")

func (g sandboxGrant) valid(id string) bool {
	uid, ok := strings.CutPrefix(g.PVName, "pvc-")
	return g.Export.Valid() && g.Export.Sandbox == id && g.Export.Size%gib == 0 &&
		ok && ids.IsUUID(uid) && ids.IsUUID(g.PodUID)
}

func (n *SandboxNode) grant(volume string, publish map[string]string) (sandboxGrant, error) {
	generation, _ := strconv.ParseInt(publish["generation"], 10, 64)
	size, _ := strconv.ParseInt(publish["capacityBytes"], 10, 64)
	g := sandboxGrant{
		Export: nbd.Export{Sandbox: publish["sandboxId"], Volume: volume, Generation: generation, Size: size},
		PodUID: publish["podUid"], PVName: publish["pvName"], Format: publish["format"] == "true",
	}
	if len(publish) != 7 || !g.valid(n.id) || publish["volume"] != volume ||
		strconv.FormatInt(generation, 10) != publish["generation"] ||
		strconv.FormatInt(size, 10) != publish["capacityBytes"] || strconv.FormatBool(g.Format) != publish["format"] {
		return sandboxGrant{}, wrongGrant
	}
	return g, nil
}

// Kubernetes' CSI attacher uses globalVolumeDirName(volumeHandle). A Pod
// bind target uses the escaped plugin name and the PV name (specVolID).
func (n *SandboxNode) stagePath(volume string) string {
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(volume)))
	return filepath.Join(n.root, "plugins/kubernetes.io/csi", Driver, hash, "globalmount")
}

func (g sandboxGrant) targetPath(root string) string {
	return filepath.Join(root, "pods", g.PodUID, "volumes/kubernetes.io~csi", g.PVName, "mount")
}

func (n *SandboxNode) recorded() (*sandboxGrant, error) {
	data, err := os.ReadFile(filepath.Join(n.fs.state, "publication"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var g sandboxGrant
	if err != nil || json.Unmarshal(data, &g) != nil || !g.valid(n.id) {
		return nil, wrongGrant
	}
	return &g, nil
}

// pin survives controller retries and a node plugin restart. The record
// outlives unstage: this one-Pod VM must never reconnect a different
// generation. Publish only a complete file, and never replace an existing one.
func (n *SandboxNode) pin(g sandboxGrant) error {
	if old, err := n.recorded(); err != nil {
		return err
	} else if old != nil {
		if *old != g {
			return wrongGrant
		}
		return nil
	}
	failure := status.Error(codes.Internal, "cannot record the Sandbox publication")
	file, err := os.CreateTemp(n.fs.state, ".publication-")
	if err != nil {
		return failure
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(g)
	if file.Close() != nil || err != nil {
		return failure
	}
	if os.Link(file.Name(), filepath.Join(n.fs.state, "publication")) != nil {
		return failure
	}
	return nil
}
