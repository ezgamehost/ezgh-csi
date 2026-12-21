package blockstore

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
)

// Exercise the actual controller-to-agent transport, including the Unix peer,
// marker and timeout/error handling. No cloud credentials enter the broker.
func testBroker(t *testing.T, serve func(http.ResponseWriter, brokerRequest)) *SandboxBroker {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "csi-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	b := &SandboxBroker{Socket: filepath.Join(dir, "agent.sock"), EnabledFile: filepath.Join(dir, "enabled"), uid: uint32(os.Geteuid())}
	l, err := net.Listen("unix", b.Socket)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(b.Socket, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.EnabledFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.RequestURI() != "/v1/sandbox-csi" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected Sandbox broker request")
			w.WriteHeader(400)
			return
		}
		var in brokerRequest
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		if err := d.Decode(&in); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		serve(w, in)
	})}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { _ = s.Close() })
	return b
}

func TestSandboxUnpublishRequiresExactDurableReceipt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   codes.Code
	}{
		{"closed", 200, `{"volume":"vol_000000000001","sandboxId":"sbx_0123456789ab","closed":true}`, codes.OK},
		{"pending", 200, `{"volume":"vol_000000000001","sandboxId":"sbx_0123456789ab","closed":false}`, codes.Aborted},
		{"old writer", 200, `{"volume":"vol_000000000001","sandboxId":"sbx_0123456789ac","closed":true}`, codes.Unavailable},
		{"wrong disk", 200, `{"volume":"vol_000000000002","sandboxId":"sbx_0123456789ab","closed":true}`, codes.Unavailable},
		{"missing", 404, "private host error", codes.FailedPrecondition},
		{"fence", 409, "private host error", codes.Aborted},
		{"accepted", 202, "private host error", codes.Aborted},
		{"forbidden", 403, "private host error", codes.PermissionDenied},
		{"rate limited", 429, "private host error", codes.Unavailable},
		{"unavailable", 503, "private host error", codes.Unavailable},
		{"missing payload", 204, "", codes.Unavailable},
		{"invalid json", 200, "{} private host error", codes.Unavailable},
		{"oversize", 200, `{"volume":"vol_000000000001","sandboxId":"sbx_0123456789ab","closed":true}` + strings.Repeat(" ", 4096), codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Controller{} // deliberately no Nodes, Config, Bot or Compute
			c.Sandbox = testBroker(t, func(w http.ResponseWriter, in brokerRequest) {
				if in != (brokerRequest{Verb: "unpublish", Volume: testVolume, SandboxID: testSandbox}) {
					t.Errorf("request: %+v", in)
				}
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			})
			if err := os.Remove(c.Sandbox.EnabledFile); err != nil {
				t.Fatal(err)
			}
			_, err := c.ControllerUnpublishVolume(t.Context(), &csi.ControllerUnpublishVolumeRequest{VolumeId: testVolume, NodeId: testSandbox})
			if code(err) != tc.want || strings.Contains(fmt.Sprint(err), "private") {
				t.Fatalf("result: %v, want %s", err, tc.want)
			}
		})
	}
}

func TestSandboxBrokerRequiresTrustedSocketAndMarker(t *testing.T) {
	b := testBroker(t, func(http.ResponseWriter, brokerRequest) { t.Error("reached untrusted socket") })
	if err := os.Chmod(b.EnabledFile, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := b.enabled(); code(err) != codes.Unavailable {
		t.Fatalf("world writable marker: %v", err)
	}
	if err := os.Chmod(b.Socket, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := b.call(t.Context(), brokerRequest{Verb: "unpublish"}); code(err) != codes.Unavailable {
		t.Fatalf("world writable socket: %v", err)
	}
	if err := os.Chmod(b.Socket, 0o600); err != nil {
		t.Fatal(err)
	}
	b.uid++
	if _, err := b.call(t.Context(), brokerRequest{Verb: "unpublish"}); code(err) != codes.Unavailable {
		t.Fatalf("untrusted user: %v", err)
	}
}
