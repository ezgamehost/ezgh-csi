package nbd

import (
	"bytes"
	"encoding/hex"
	"io"
	"strings"
	"testing"
)

func example() Export {
	return Export{Sandbox: "sbx_123456789abc", Volume: "vol_abcdef123456", Generation: 17, Size: 1 << 30}
}

func TestScopePreamble(t *testing.T) {
	e := example()
	var b bytes.Buffer
	if err := e.identify(&b); err != nil || b.String() != "EZGH-NBD/1 sbx_123456789abc vol_abcdef123456 17\n" {
		t.Fatalf("preamble %q %v", b.String(), err)
	}
	for _, bad := range []Export{
		{Sandbox: "sbx_123456789ab\n", Volume: e.Volume, Generation: 1, Size: e.Size},
		{Sandbox: e.Sandbox, Volume: "/dev/nbd0", Generation: 1, Size: e.Size},
		{Sandbox: e.Sandbox, Volume: e.Volume, Size: e.Size},
		{Sandbox: e.Sandbox, Volume: e.Volume, Generation: 1, Size: 513},
	} {
		b.Reset()
		if err := bad.identify(&b); err == nil || b.Len() != 0 {
			t.Fatalf("invalid export sent %#v", bad)
		}
	}
}

// Fixed-newstyle wire values from the NBD protocol, big-endian. The info
// replies may arrive in either order. No vendor server is emulated here.
const (
	hello     = "4e42444d41474943 49484156454f5054 0003"
	goRequest = "00000003 49484156454f5054 00000007 00000008 00000000 0001 0003"
	info      = "0003e889045565a9 00000007 00000003 "
	export    = info + "0000000c 0000 0000000040000000 0d6d"
	blocks    = info + "0000000e 0003 00000200 00001000 02000000"
	ack       = "0003e889045565a9 00000007 00000001 00000000"
)

func wire(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFixedNewstyleNBD(t *testing.T) {
	for _, payload := range []string{export + blocks, blocks + export, export, info + "00000004 ffff 0000" + export} {
		r := bytes.NewReader(wire(t, hello+payload+ack+"cafe"))
		var w bytes.Buffer
		got, err := negotiate(struct {
			io.Reader
			io.Writer
		}{r, &w}, example().Size)
		if err != nil || got.flags != 13 || got.block != 512 || r.Len() != 2 || !bytes.Equal(w.Bytes(), wire(t, goRequest)) {
			t.Fatalf("negotiate=%+v, request=%x, remaining=%d, err=%v", got, w.Bytes(), r.Len(), err)
		}
	}
}

func TestRejectUnusableExport(t *testing.T) {
	for name, raw := range map[string]string{
		"bad greeting":     "ff" + hello,
		"not fixed":        strings.TrimSuffix(hello, "0003") + "0000" + export + ack,
		"no export":        hello + ack,
		"duplicate export": hello + export + export + ack,
		"oversize":         hello + info + "ffffffff",
		"truncated":        hello + export + ack[:10],
		"wrong size":       hello + strings.Replace(export, "40000000", "80000000", 1) + ack,
		"read only":        hello + strings.TrimSuffix(export, "0d6d") + "0007" + ack,
		"no flush":         hello + strings.TrimSuffix(export, "0d6d") + "0009" + ack,
		"error reply":      hello + "0003e889045565a9 00000007 80000001 00000000",
		"bad constraints":  hello + strings.Replace(blocks, "00000200", "00000201", 1) + export + ack,
		"small maximum":    hello + strings.TrimSuffix(blocks, "02000000") + "00010000" + export + ack,
		"wrong option":     hello + export + strings.Replace(ack, "00000007", "00000006", 1),
	} {
		t.Run(name, func(t *testing.T) {
			stream := struct {
				io.Reader
				io.Writer
			}{bytes.NewReader(wire(t, raw)), io.Discard}
			if _, err := negotiate(stream, example().Size); err == nil {
				t.Fatal("negotiated an unusable export")
			}
		})
	}
}
