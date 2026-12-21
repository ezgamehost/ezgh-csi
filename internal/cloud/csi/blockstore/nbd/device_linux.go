package nbd

import (
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mdlayher/socket"
	"golang.org/x/sys/unix"
)

const (
	Path = "/dev/nbd0"
	port = 10789
)

// Device is owned by the guest CSI process. The caller serializes access
// and checks for live mounts before connecting or disconnecting the device.
type Device struct {
	sysfs  string
	active Export
	relay  *relay
}

func New(ctx context.Context) (*Device, error) {
	var st unix.Stat_t
	if err := unix.Lstat(Path, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFBLK || unix.Major(st.Rdev) != 43 || unix.Minor(st.Rdev) != 0 {
		return nil, errors.New("unexpected guest block device")
	}
	d := &Device{sysfs: "/sys/block/nbd0"}
	if _, _, err := d.backend(); err != nil {
		return nil, err
	}
	if err := control(ctx, 0, nil); err != nil {
		return nil, err
	}
	return d, nil
}

// Linux records the generation-specific backend identifier for the lifetime
// of the mapping, even if the process which configured it has gone away.
func (d *Device) backend() (id string, sectors int64, err error) {
	data, err := os.ReadFile(d.sysfs + "/backend")
	if errors.Is(err, os.ErrNotExist) {
		data = nil
	} else if err != nil {
		return "", 0, err
	}
	size, err := os.ReadFile(d.sysfs + "/size")
	if err != nil {
		return "", 0, err
	}
	sectors, err = strconv.ParseInt(strings.TrimSpace(string(size)), 10, 64)
	return strings.TrimSuffix(string(data), "\n"), sectors, err
}

func (d *Device) Ready(e Export) bool {
	if !e.Valid() || d.active != e || d.relay == nil {
		return false
	}
	select {
	case <-d.relay.done:
		return false
	default:
	}
	id, sectors, err := d.backend()
	return err == nil && id == e.identifier() && sectors == e.Size/512
}

func (d *Device) Connect(ctx context.Context, e Export) error {
	if !e.Valid() {
		return errors.New("invalid export")
	}
	if d.Ready(e) {
		return nil
	}
	// A previous daemon may have died between mapping and mounting. Only
	// unwind this exact same mapping, never adopt its stale transport.
	if err := d.Disconnect(ctx, e); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	host, err := socket.Socket(unix.AF_VSOCK, unix.SOCK_STREAM, 0, "nbd-vsock", nil)
	if err != nil {
		return err
	}
	defer func() {
		if host != nil {
			_ = host.Close()
		}
	}()
	if _, err := host.Connect(ctx, &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: port}); err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	if err := host.SetDeadline(deadline); err != nil {
		return err
	}
	if err := e.identify(host); err != nil {
		return err
	}
	p, err := negotiate(host, e.Size)
	if err != nil {
		return err
	}
	if err := host.SetDeadline(time.Time{}); err != nil {
		return err
	}
	if err := d.mapExport(ctx, e, host, p); err != nil {
		return err
	}
	host = nil // the relay owns the socket from now on
	return nil
}

func (d *Device) mapExport(ctx context.Context, e Export, host io.ReadWriteCloser, p parameters) error {
	// The Linux NBD driver accepts stream TCP and AF_UNIX sockets, not
	// AF_VSOCK. Give it one end of an anonymous, private socketpair.
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(pair[0])
	r, err := startRelay(pair[1], host)
	if err != nil {
		return err
	}
	data, err := connectAttributes(e, p, pair[0])
	if err == nil {
		err = control(ctx, cmdConnect, data)
	}
	if err != nil {
		r.stop()
		return err
	}
	d.active, d.relay = e, r
	if !d.Ready(e) {
		r.stop()
		return errors.New("kernel did not confirm the expected export")
	}
	return nil
}

func (d *Device) Disconnect(ctx context.Context, e Export) error {
	if !e.Valid() || (d.relay != nil && d.active != e) {
		return errors.New("invalid disconnect identity")
	}
	id, sectors, err := d.backend()
	if err != nil {
		return err
	}
	if id != "" || sectors != 0 {
		if id != e.identifier() {
			return errors.New("cannot disconnect unknown NBD backend")
		}
		if err := control(ctx, cmdDisconnect, nil); err != nil {
			return err
		}
	}
	if d.relay != nil {
		d.relay.stop()
		d.relay, d.active = nil, Export{}
	}
	// DISCONNECT is asynchronous. Only report success when the kernel has
	// actually dropped the mapping. This is not a host release receipt.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		id, sectors, err = d.backend()
		if err != nil {
			return err
		}
		if id == "" && sectors == 0 {
			return nil
		}
		if id != "" && id != e.identifier() {
			return errors.New("NBD backend changed during disconnect")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

type relay struct {
	close func()
	done  chan struct{}
}

func startRelay(fd int, host io.ReadWriteCloser) (*relay, error) {
	guest, err := socket.New(fd, "nbd-kernel")
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	r := &relay{done: make(chan struct{})}
	r.close = sync.OnceFunc(func() {
		_ = host.Close()
		_ = guest.Close()
	})
	var wg sync.WaitGroup
	pipe := func(dst io.Writer, src io.Reader) {
		_, _ = io.Copy(dst, src)
		r.close()
	}
	wg.Go(func() { pipe(guest, host) })
	wg.Go(func() { pipe(host, guest) })
	go func() {
		wg.Wait()
		close(r.done)
	}()
	return r, nil
}

func (r *relay) stop() {
	r.close()
	<-r.done
}
