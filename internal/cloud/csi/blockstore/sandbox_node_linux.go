package blockstore

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
	"k8s.io/mount-utils"

	"github.com/ezgamehost/ezgh-csi/internal/cloud/csi/blockstore/nbd"
)

const guestState = "/run/ezgh-csi-sandbox"

// NewSandboxNode verifies the protected guest environment before the
// registrar can advertise this node as a possible storage target.
func NewSandboxNode(ctx context.Context, id string) (*SandboxNode, error) {
	if !sandboxID(id) || os.Geteuid() != 0 {
		return nil, errors.New("missing trusted Sandbox guest identity")
	}
	for _, tool := range []string{"mount", "umount", "blkid", "wipefs", "blockdev", "mkfs.ext4", "dumpe2fs", "e2fsck", "resize2fs"} {
		if _, err := exec.LookPath(tool); err != nil {
			return nil, err
		}
	}
	device, err := nbd.New(ctx)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(guestState, 0o700); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(guestState)
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 || fi.Sys().(*syscall.Stat_t).Uid != 0 {
		return nil, errors.New("unprotected Sandbox CSI state directory")
	}
	lock, err := os.Open(guestState)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, errors.New("another process owns the Sandbox CSI device")
	}
	return &SandboxNode{
		id: id, root: "/var/lib/kubelet", device: device, lock: lock,
		fs:      sandboxFS{state: guestState, dev: nbd.Path, run: runTool},
		mounter: mount.New(""), syncMount: syncStage,
	}, nil
}

func runTool(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	return cmd.Output()
}

func syncStage(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Syncfs(fd)
}
