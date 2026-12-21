package blockstore

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Use the guest image's filesystem tools directly. SafeFormatAndMount is
// unsuitable here: "no filesystem detected" alone is never permission to
// initialize a retained disk.
type sandboxFS struct {
	dev, state string
	run        func(context.Context, string, ...string) ([]byte, error)
}

func (f sandboxFS) checkDevice(ctx context.Context, expected int64) error {
	out, err := f.run(ctx, "blockdev", "--getsize64", f.dev)
	if err != nil || strings.TrimSpace(string(out)) != strconv.FormatInt(expected, 10) {
		return status.Error(codes.FailedPrecondition, "the mapped device does not match the published capacity")
	}
	return nil
}

var recoveryRequired = status.Error(codes.FailedPrecondition, "cannot verify a healthy ext4 filesystem on the Sandbox volume")

// probe requires independent agreement from the low-level libblkid probe
// and the inventory of *all* signatures. In particular, an ambiguous probe,
// partition table, failed read, or malformed output never means blank.
func (f sandboxFS) probe(ctx context.Context) (blank bool, err error) {
	out, err := f.run(ctx, "blkid", "-p", "-o", "export", f.dev)
	if err != nil {
		exit, ok := errors.AsType[*exec.ExitError](err)
		if !ok || exit.ExitCode() != 2 || len(exit.Stderr) != 0 || len(out) != 0 {
			return false, recoveryRequired
		}
		blank = true
	} else {
		var ext4, filesystem bool
		for line := range strings.SplitSeq(string(out), "\n") {
			switch key, value, _ := strings.Cut(line, "="); key {
			case "TYPE":
				if ext4 || value != "ext4" {
					return false, recoveryRequired
				}
				ext4 = true
			case "USAGE":
				filesystem = value == "filesystem"
			case "PTTYPE", "PTUUID":
				return false, recoveryRequired
			}
		}
		if !ext4 || !filesystem {
			return false, recoveryRequired
		}
	}
	sigs, err := f.run(ctx, "wipefs", "--no-act", "--noheadings", "--output", "TYPE", f.dev)
	if err != nil || blank && len(sigs) != 0 || !blank && strings.TrimSpace(string(sigs)) != "ext4" {
		return false, recoveryRequired
	}
	return blank, nil
}

// A positive, generation-bound new-volume grant is the proof of origin.
// Also check readable, zeroed disk headers and trailers before writing.
func (f sandboxFS) zeroHeaders(size int64) bool {
	dev, err := os.Open(f.dev)
	if err != nil {
		return false
	}
	defer dev.Close()
	var data [64 << 10]byte
	for _, off := range []int64{0, size - int64(len(data))} {
		if _, err := dev.ReadAt(data[:], off); err != nil || data != [len(data)]byte{} {
			return false
		}
	}
	return true
}

// consumeFormat spends permission before the first probe. A failed or
// interrupted mkfs, or a subsequent blank probe, must never start a second
// format. The root-only tmpfs directory survives a CSI process restart.
func (f sandboxFS) consumeFormat() (bool, error) {
	marker, err := os.OpenFile(filepath.Join(f.state, "format-spent"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil || marker.Close() != nil {
		return false, status.Error(codes.Internal, "cannot record the first-use decision")
	}
	return true, nil
}

// prepare runs exclusively on an unmounted, freshly verified mapping.
// Growth is completed before any bind mount, including on kubelets which
// ask NodeExpandVolume only after publishing the volume.
func (f sandboxFS) prepare(ctx context.Context, size int64, format bool) error {
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	// Once first use is spent, let filesystem changes finish under the
	// staging lock. An RPC timeout must not interrupt mkfs, a repair or
	// resize2fs. The caller checks cancellation before mounting and keeps
	// the export mapped until all filesystem tools have exited.
	ctx = context.WithoutCancel(ctx)
	if format {
		var err error
		format, err = f.consumeFormat()
		if err != nil {
			return err
		}
	}
	blank, err := f.probe(ctx)
	if err != nil {
		return err
	}
	if blank {
		if !format || !f.zeroHeaders(size) {
			return recoveryRequired
		}
		if _, err := f.run(ctx, "mkfs.ext4", "-q", "-F", "-m", "0", "-E", "nodiscard", f.dev); err != nil {
			return recoveryRequired
		}
		if blank, err := f.probe(ctx); err != nil || blank {
			return recoveryRequired
		}
	}
	current, err := f.ext4Size(ctx)
	if err != nil || current > size {
		return recoveryRequired
	}
	flag := "-p"
	if current < size {
		flag = "-pf" // offline resize2fs needs a full preflight check
	}
	if _, err := f.run(ctx, "e2fsck", flag, f.dev); err != nil {
		// Exit 1 means all necessary safe repairs completed. Anything
		// else, including a pending reboot, requires recovery.
		if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 {
			return recoveryRequired
		}
	}
	if current < size {
		if _, err := f.run(ctx, "resize2fs", f.dev); err != nil {
			return status.Error(codes.FailedPrecondition, "offline ext4 expansion failed")
		}
	}
	return f.checkSize(ctx, size)
}

func (f sandboxFS) checkSize(ctx context.Context, size int64) error {
	current, err := f.ext4Size(ctx)
	if err != nil || current != size {
		return status.Error(codes.FailedPrecondition, "the ext4 filesystem does not match the published capacity")
	}
	return nil
}

func (f sandboxFS) ext4Size(ctx context.Context) (int64, error) {
	out, err := f.run(ctx, "dumpe2fs", "-h", f.dev)
	if err != nil {
		return 0, recoveryRequired
	}
	var blocks, unit int64
	for line := range strings.SplitSeq(string(out), "\n") {
		switch key, value, _ := strings.Cut(line, ":"); key {
		case "Block count":
			blocks, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		case "Block size":
			unit, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		}
	}
	if (unit != 1024 && unit != 2048 && unit != 4096) || blocks <= 0 || blocks > (1<<63-1)/unit {
		return 0, recoveryRequired
	}
	return blocks * unit, nil
}
