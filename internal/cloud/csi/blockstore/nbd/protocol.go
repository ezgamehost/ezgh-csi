// Package nbd maps the one export authorized for a managed Sandbox worker.
// The guest never receives a Ceph credential, host path or NBD export selector.
package nbd

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/ezgamehost/ezgh-csi/internal/kit/ids"
)

// Export is immutable for the lifetime of this one-Pod guest. Size is bytes.
type Export struct {
	Sandbox, Volume  string
	Generation, Size int64
}

func (e Export) Valid() bool {
	return ids.IsSlug(e.Sandbox) && strings.HasPrefix(e.Sandbox, "sbx_") &&
		ids.IsSlug(e.Volume) && strings.HasPrefix(e.Volume, "vol_") &&
		e.Generation > 0 && e.Size > 0 && e.Size%4096 == 0
}

func (e Export) identifier() string {
	return fmt.Sprintf("EZGH-NBD/1 %s %s %d", e.Sandbox, e.Volume, e.Generation)
}

// This line is consumed by sandboxd before it opens the single-export stream.
// It must agree with the active grant in this specific Firecracker jail.
func (e Export) identify(w io.Writer) error {
	if !e.Valid() {
		return errors.New("invalid Sandbox export identity")
	}
	line := e.identifier() + "\n"
	n, err := io.WriteString(w, line)
	if err == nil && n != len(line) {
		return io.ErrShortWrite
	}
	return err
}

// https://github.com/NetworkBlockDevice/nbd/blob/master/doc/proto.md
// Use the negotiated server flags only for features we pass to Linux.
const (
	magic         = 0x4e42444d41474943
	optionMagic   = 0x49484156454f5054
	replyMagic    = 0x0003e889045565a9
	fixedNewstyle = 1
	noZeroes      = 2
	optionGo      = 7
	replyAck      = 1
	replyInfo     = 3
	infoExport    = 0
	infoBlockSize = 3
	hasFlags      = 1
	readOnly      = 2
	sendFlush     = 4
	sendFUA       = 8
)

type parameters struct {
	flags uint16
	block uint32
}

var errNegotiation = errors.New("incompatible NBD export")

// negotiate uses fixed newstyle NBD_OPT_GO for the unnamed export only.
// Read exact lengths: any read-ahead would steal transmission bytes from
// the kernel. Do not request multi-connection, structured or extended replies.
func negotiate(rw io.ReadWriter, size int64) (parameters, error) {
	be := binary.BigEndian
	var p parameters
	var greeting struct {
		Magic, Options uint64
		Flags          uint16
	}
	if err := binary.Read(rw, be, &greeting); err != nil {
		return p, err
	}
	if greeting.Magic != magic || greeting.Options != optionMagic || greeting.Flags&fixedNewstyle == 0 {
		return p, errNegotiation
	}
	request := struct {
		Flags                      uint32
		Magic                      uint64
		Option, Length, NameLength uint32
		Count, Info                uint16
	}{uint32(greeting.Flags & (fixedNewstyle | noZeroes)), optionMagic, optionGo, 8, 0, 1, infoBlockSize}
	if err := binary.Write(rw, be, request); err != nil {
		return p, err
	}
	p.block = 512
	var gotSize, gotBlock bool
	for range 16 {
		var hdr struct {
			Magic                uint64
			Option, Kind, Length uint32
		}
		if err := binary.Read(rw, be, &hdr); err != nil {
			return p, err
		}
		if hdr.Magic != replyMagic || hdr.Option != optionGo {
			return p, errNegotiation
		}
		if hdr.Kind == replyAck && hdr.Length == 0 && gotSize {
			return p, nil
		}
		if hdr.Kind != replyInfo || hdr.Length < 2 || hdr.Length > 4098 {
			return p, errNegotiation
		}
		data := make([]byte, hdr.Length)
		if _, err := io.ReadFull(rw, data); err != nil {
			return p, err
		}
		switch be.Uint16(data) {
		case infoExport:
			if gotSize || len(data) != 12 || be.Uint64(data[2:]) != uint64(size) {
				return p, errNegotiation
			}
			flags := be.Uint16(data[10:])
			if flags&(hasFlags|readOnly|sendFlush) != hasFlags|sendFlush {
				return p, errNegotiation
			}
			p.flags = flags & (hasFlags | sendFlush | sendFUA)
			gotSize = true
		case infoBlockSize:
			if gotBlock || len(data) != 14 {
				return p, errNegotiation
			}
			minimum, preferred, maximum := be.Uint32(data[2:]), be.Uint32(data[6:]), be.Uint32(data[10:])
			// Linux NBD can issue requests up to 32 MiB. Do not accept a
			// server whose limits the block queue cannot satisfy.
			if minimum == 0 || minimum > 4096 || minimum&(minimum-1) != 0 ||
				preferred < minimum || preferred&(preferred-1) != 0 || preferred > maximum || maximum < 32<<20 {
				return p, errNegotiation
			}
			p.block = max(512, minimum)
			gotBlock = true
		}
	}
	return p, errNegotiation
}
