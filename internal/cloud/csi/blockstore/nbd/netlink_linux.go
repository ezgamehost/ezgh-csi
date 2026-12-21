package nbd

import (
	"context"
	"time"

	"github.com/mdlayher/genetlink"
	"github.com/mdlayher/netlink"
)

// Linux UAPI <linux/nbd-netlink.h>. Always request minor zero explicitly.
// Do not let the kernel allocate another device on a conflicting attachment.
const (
	cmdConnect    = 1
	cmdDisconnect = 2

	attrIndex     = 1
	attrSizeBytes = 2
	attrBlockSize = 3
	attrTimeout   = 4
	attrFlags     = 5
	attrSockets   = 7
	attrBackend   = 10
	sockItem      = 1
	sockFD        = 1
)

func connectAttributes(e Export, p parameters, fd int) ([]byte, error) {
	a := netlink.NewAttributeEncoder()
	a.Uint32(attrIndex, 0)
	a.Uint64(attrSizeBytes, uint64(e.Size))
	a.Uint64(attrBlockSize, uint64(p.block))
	a.Uint64(attrTimeout, 30) // seconds without a block request completing
	a.Uint64(attrFlags, uint64(p.flags))
	a.Nested(attrSockets, func(list *netlink.AttributeEncoder) error {
		list.Nested(sockItem, func(item *netlink.AttributeEncoder) error {
			item.Uint32(sockFD, uint32(fd))
			return nil
		})
		return nil
	})
	a.String(attrBackend, e.identifier())
	return a.Encode()
}

func control(ctx context.Context, command uint8, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c, err := genetlink.Dial(nil)
	if err != nil {
		return err
	}
	defer c.Close()
	deadline := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := c.SetDeadline(deadline); err != nil {
		return err
	}
	family, err := c.GetFamily("nbd")
	if err != nil || command == 0 {
		return err
	}
	flags := netlink.Request
	if command == cmdDisconnect {
		a := netlink.NewAttributeEncoder()
		a.Uint32(attrIndex, 0)
		data, err = a.Encode()
		if err != nil {
			return err
		}
		flags |= netlink.Acknowledge
	}
	_, err = c.Execute(genetlink.Message{
		Header: genetlink.Header{Command: command, Version: 1}, Data: data,
	}, family.ID, flags)
	return err
}
