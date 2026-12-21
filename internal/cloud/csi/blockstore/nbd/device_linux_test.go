package nbd

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

func TestConnectAttributes(t *testing.T) {
	data, err := connectAttributes(example(), parameters{flags: 13, block: 512}, 42)
	if err != nil {
		t.Fatal(err)
	}
	attrs, err := netlink.NewAttributeDecoder(data)
	if err != nil {
		t.Fatal(err)
	}
	found := map[uint16]uint64{}
	var id string
	for attrs.Next() {
		switch typ := attrs.Type(); typ {
		case 1:
			found[typ] = uint64(attrs.Uint32())
		case 2, 3, 4, 5:
			found[typ] = attrs.Uint64()
		case 10:
			id = attrs.String()
		case 7:
			attrs.Nested(func(list *netlink.AttributeDecoder) error {
				if !list.Next() || list.Type() != 1 {
					t.Fatal("missing NBD_SOCK_ITEM")
				}
				list.Nested(func(sock *netlink.AttributeDecoder) error {
					if !sock.Next() || sock.Type() != 1 {
						t.Fatal("missing NBD_SOCK_FD")
					}
					found[typ] = uint64(sock.Uint32())
					if sock.Next() {
						t.Fatal("unexpected extra socket attribute")
					}
					return sock.Err()
				})
				if list.Next() {
					t.Fatal("unexpected extra socket")
				}
				return list.Err()
			})
		default:
			t.Fatalf("unexpected NBD attribute %d", typ)
		}
	}
	if attrs.Err() != nil || len(found) != 6 || found[1] != 0 || found[2] != (1<<30) || found[3] != 512 || found[4] == 0 || found[5] != 13 || found[7] != 42 ||
		id != "EZGH-NBD/1 sbx_123456789abc vol_abcdef123456 17" {
		t.Fatalf("invalid connect request: %v %v %q", attrs.Err(), found, id)
	}
}

func TestRelaySocketPair(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	kernel := os.NewFile(uintptr(fds[0]), "kernel")
	defer kernel.Close()
	host, guest := net.Pipe()
	defer host.Close()
	if err := host.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	r, err := startRelay(fds[1], guest)
	if err != nil {
		t.Fatal(err)
	}
	defer r.stop()
	for _, side := range []struct {
		in  io.Writer
		out io.Reader
	}{{host, kernel}, {kernel, host}} {
		data := []byte{0, 0xfe, 0xff, 0, 0, 77}
		if _, err := side.in.Write(data); err != nil {
			t.Fatal(err)
		}
		b := make([]byte, len(data))
		if _, err := io.ReadFull(side.out, b); err != nil || !bytes.Equal(b, data) {
			t.Fatalf("%x %v", b, err)
		}
	}
	_ = host.Close()
	select {
	case <-r.done:
	case <-time.After(2 * time.Second):
		t.Fatal("relay did not shut down")
	}
	if _, err := kernel.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("kernel socket still open: %v", err)
	}
}

func TestUnknownDeviceCannotBeAdopted(t *testing.T) {
	d := &Device{sysfs: t.TempDir()}
	e := example()
	if err := os.WriteFile(d.sysfs+"/size", []byte("2097152\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.Disconnect(context.Background(), e); err == nil {
		t.Fatal("disconnected an unidentified device")
	}
	if err := os.WriteFile(d.sysfs+"/backend", []byte(e.identifier()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if d.Ready(e) {
		t.Fatal("accepted a mapping without the live transport")
	}
	e.Generation++
	if err := d.Disconnect(context.Background(), e); err == nil {
		t.Fatal("detached another generation")
	}
}
