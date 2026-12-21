package blockstore

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type sandboxMounts struct {
	staged, published, readOnly, other bool
}

var wrongMount = status.Error(codes.FailedPrecondition, "unexpected Sandbox volume mount")

// A successful retry requires the right source and filesystem. Existence
// of a mount point is insufficient. Never detach with another reference.
func (n *SandboxNode) mounts(stage, target string) (sandboxMounts, error) {
	var state sandboxMounts
	list, err := n.mounter.List()
	if err != nil {
		return state, status.Error(codes.Internal, "cannot inspect guest mounts")
	}
	for _, m := range list {
		if m.Path != stage && m.Path != target {
			state.other = state.other || m.Device == n.fs.dev
			continue
		}
		if m.Device != n.fs.dev || m.Type != "ext4" {
			return state, wrongMount
		}
		ro := slices.Contains(m.Opts, "ro")
		if m.Path == stage {
			if state.staged || ro {
				return state, wrongMount
			}
			state.staged = true
		} else {
			if state.published {
				return state, wrongMount
			}
			state.published, state.readOnly = true, ro
		}
	}
	return state, nil
}

// Paths are derived under the guest's protected kubelet root. Do not follow
// a symlink on a stale target or let it redirect a subsequent mount.
func (n *SandboxNode) mountDir(path string) error {
	root, err := os.OpenRoot(n.root)
	if err != nil {
		return wrongMount
	}
	defer root.Close()
	rel, err := filepath.Rel(n.root, path)
	if err != nil || !filepath.IsLocal(rel) || root.MkdirAll(rel, 0o750) != nil {
		return wrongMount
	}
	if p, err := filepath.EvalSymlinks(path); err != nil || p != path {
		return wrongMount
	}
	return nil
}

func (n *SandboxNode) unmount(path string) error {
	if p, err := filepath.EvalSymlinks(path); err != nil || p != path {
		return wrongMount
	}
	if err := n.mounter.Unmount(path); err != nil {
		return status.Error(codes.Internal, "cannot unmount the Sandbox volume")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return status.Error(codes.Internal, "cannot remove the Sandbox mount directory")
	}
	return nil
}
