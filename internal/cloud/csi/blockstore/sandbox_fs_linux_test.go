package blockstore

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Real filesystem tools on a private sparse file. No loop device, root,
// mount, network or cloud credentials are needed for this check.
func TestSandboxExt4OfflineExpansion(t *testing.T) {
	for _, name := range []string{"blkid", "wipefs", "mkfs.ext4", "e2fsck", "dumpe2fs", "resize2fs", "debugfs"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s is not installed", name)
		}
	}
	ctx := t.Context()
	dir := t.TempDir()
	fs := sandboxFS{dev: filepath.Join(dir, "disk"), state: dir, run: runTool}
	const size = 64 << 20
	if err := os.WriteFile(fs.dev, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(fs.dev, size); err != nil {
		t.Fatal(err)
	}
	if err := fs.prepare(ctx, size, false); err == nil {
		t.Fatal("formatted a disk without a new-volume grant")
	}
	if err := fs.prepare(ctx, size, true); err != nil {
		t.Fatal(err)
	}
	if err := fs.checkSize(ctx, size); err != nil {
		t.Fatal(err)
	}
	content := []byte("retained ordinal data")
	dataFile := filepath.Join(dir, "content")
	if err := os.WriteFile(dataFile, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runTool(ctx, "debugfs", "-w", "-R", "write "+dataFile+" retained", fs.dev); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(fs.dev, 2*size); err != nil {
		t.Fatal(err)
	}
	if err := fs.checkSize(ctx, 2*size); err == nil {
		t.Fatal("acknowledged growth before resizing ext4")
	}
	if err := fs.prepare(ctx, 2*size, false); err != nil {
		t.Fatal(err)
	}
	if err := fs.checkSize(ctx, 2*size); err != nil {
		t.Fatal(err)
	}
	got, err := runTool(ctx, "debugfs", "-R", "cat retained", fs.dev)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("retained data %q, err %v", got, err)
	}
	// A blank probe after a successful format must not initialize a
	// replacement, even after a process restart in the same guest.
	if err := os.Truncate(fs.dev, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(fs.dev, size); err != nil {
		t.Fatal(err)
	}
	if err := fs.prepare(ctx, size, true); err == nil {
		t.Fatal("reused one-shot format permission")
	}
}

func TestSandboxFailsClosedOnProbeFailure(t *testing.T) {
	for _, test := range []string{"read", "wipefs", "blkid", "existing bytes", "other signature", "interrupted mkfs"} {
		t.Run(test, func(t *testing.T) {
			dir := t.TempDir()
			const size = 1 << 20
			fs := sandboxFS{dev: filepath.Join(dir, "disk"), state: dir}
			if err := os.WriteFile(fs.dev, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if test != "read" {
				if err := os.Truncate(fs.dev, size); err != nil {
					t.Fatal(err)
				}
			}
			if test == "existing bytes" {
				f, err := os.OpenFile(fs.dev, os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteAt([]byte("data"), size-4); err != nil {
					t.Fatal(err)
				}
				_ = f.Close()
			}
			var formats int
			fs.run = func(ctx context.Context, tool string, args ...string) ([]byte, error) {
				switch tool {
				case test:
					return nil, os.ErrPermission
				case "blkid":
					return nil, exec.CommandContext(ctx, "sh", "-c", "exit 2").Run()
				case "wipefs":
					if test == "other signature" {
						return []byte("gpt\n"), nil
					}
					return nil, nil
				case "mkfs.ext4":
					formats++
				}
				return nil, os.ErrInvalid
			}
			for range 2 {
				if err := fs.prepare(t.Context(), size, true); err == nil {
					t.Error("accepted unsafe disk")
				}
			}
			if (test == "interrupted mkfs" && formats != 1) || (test != "interrupted mkfs" && formats != 0) {
				t.Fatalf("tried to initialize disk %d times", formats)
			}
		})
	}
}

func TestSandboxDeviceSizeIsExact(t *testing.T) {
	fs := sandboxFS{dev: "/dev/nbd0", run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "blockdev" || len(args) != 2 || args[0] != "--getsize64" || args[1] != "/dev/nbd0" {
			t.Fatal(name, args)
		}
		return []byte("1073741824\n"), nil
	}}
	if fs.checkDevice(t.Context(), 1<<30) != nil || fs.checkDevice(t.Context(), 2<<30) == nil {
		t.Fatal("accepted mismatched capacity")
	}
}
