package nbd

import (
	"context"
	"encoding/binary"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Exercise the real QEMU server with an anonymous temporary disk, entirely
// over a private Unix socket. No network listener, root or kernel NBD needed.
func TestQEMUHandshakeAndFlush(t *testing.T) {
	qemu, err := exec.LookPath("qemu-nbd")
	if err != nil {
		t.Skip("qemu-nbd is not installed")
	}
	dir := t.TempDir()
	socketPath, disk := filepath.Join(dir, "nbd.sock"), filepath.Join(dir, "raw")
	if err := os.WriteFile(disk, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const size = 64 << 20
	if err := os.Truncate(disk, size); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, qemu, "--format=raw", "--socket", socketPath, disk)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	var conn net.Conn
	for {
		conn, err = (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("QEMU did not open its private export")
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	params, err := negotiate(conn, size)
	if err != nil || params.flags&sendFlush == 0 {
		t.Fatalf("QEMU negotiation: %+v %v", params, err)
	}
	request := struct {
		Magic          uint32
		Flags, Command uint16
		Cookie, Offset uint64
		Length         uint32
	}{Magic: 0x25609513, Command: 3, Cookie: 13}
	if err := binary.Write(conn, binary.BigEndian, request); err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Magic, Error uint32
		Cookie       uint64
	}
	if err := binary.Read(conn, binary.BigEndian, &reply); err != nil || reply.Magic != 0x67446698 || reply.Error != 0 || reply.Cookie != request.Cookie {
		t.Fatalf("QEMU flush: %+v %v", reply, err)
	}
	request.Command = 2 // NBD_CMD_DISC
	if err := binary.Write(conn, binary.BigEndian, request); err != nil {
		t.Fatal(err)
	}
}
