package blockstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ezgamehost/ezgh-csi/internal/kit/ids"
)

// SandboxBroker is k8sagent's root-only Unix socket on this control-plane VM.
// The agent authenticates to the region as a member of this cluster. Neither a
// cluster ID nor a credential from a CSI request can choose that scope.
type SandboxBroker struct {
	Socket      string
	EnabledFile string
	uid         uint32 // root in production, the test process in Unix socket tests
}

type brokerRequest struct {
	Verb      string `json:"verb"`
	Namespace string `json:"namespace,omitempty"`
	PVCName   string `json:"pvcName,omitempty"`
	PVCUID    string `json:"pvcUid,omitempty"`
	PVName    string `json:"pvName,omitempty"`
	PVUID     string `json:"pvUid,omitempty"`
	Volume    string `json:"volume,omitempty"`
	SandboxID string `json:"sandboxId,omitempty"`
	NodeUID   string `json:"nodeUid,omitempty"`
	PodUID    string `json:"podUid,omitempty"`
	Attempt   int64  `json:"attempt,omitempty"`
}

type brokerResult struct {
	Volume     *string `json:"volume"`
	SandboxID  string  `json:"sandboxId"`
	Generation int64   `json:"generation"`
	Format     bool    `json:"format"`
	Closed     *bool   `json:"closed"`
	Error      string  `json:"error"`
	Status     int     `json:"status"`
}

func (r *brokerResult) closed() bool { return r.Closed != nil && *r.Closed }

func (r *brokerResult) matchesVolume(in brokerRequest) bool {
	if r.Volume == nil || (*r.Volume != "" && !volumeID(*r.Volume)) {
		return false
	}
	switch in.Verb {
	case "lookup":
		return !r.closed()
	case "replay":
		return *r.Volume == in.Volume || (*r.Volume == "" && !r.closed())
	default:
		return *r.Volume == in.Volume
	}
}

func (b *SandboxBroker) enabled() (bool, error) {
	if b == nil {
		return false, nil
	}
	if b.EnabledFile != "" {
		if !filepath.IsAbs(b.EnabledFile) {
			return false, brokerMissing()
		}
		fi, err := os.Lstat(b.EnabledFile)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil || !fi.Mode().IsRegular() ||
			fi.Mode().Perm()&0o022 != 0 || fi.Sys().(*syscall.Stat_t).Uid != b.uid {
			return false, status.Error(codes.Unavailable, "cannot verify the Sandbox CSI capability marker")
		}
		if b.Socket == "" {
			return false, brokerMissing()
		}
	}
	return b.Socket != "", nil
}

func (b *SandboxBroker) requireEnabled() error {
	enabled, err := b.enabled()
	if err != nil {
		return err
	}
	if !enabled {
		return brokerMissing()
	}
	return nil
}

func brokerMissing() error {
	return status.Error(codes.FailedPrecondition, "this controller requires the Sandbox storage broker")
}

func (b *SandboxBroker) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	// Check the endpoint on every call, including after an agent restart. A
	// path check alone cannot authenticate the process on the accepted socket.
	fi, err := os.Lstat(b.Socket)
	if err != nil || !filepath.IsAbs(b.Socket) || fi.Mode()&os.ModeSocket == 0 ||
		fi.Mode().Perm() != 0o600 || fi.Sys().(*syscall.Stat_t).Uid != b.uid {
		return nil, errors.New("invalid storage broker socket")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", b.Socket)
	if err != nil {
		return nil, err
	}
	raw, err := conn.(*net.UnixConn).SyscallConn()
	verified := false
	if err == nil {
		err = raw.Control(func(fd uintptr) { verified = brokerPeer(int(fd), b.uid) })
	}
	if err != nil || !verified {
		_ = conn.Close()
		return nil, errors.New("invalid storage broker peer")
	}
	return conn, nil
}

func (b *SandboxBroker) call(ctx context.Context, in brokerRequest) (*brokerResult, error) {
	if b == nil || b.Socket == "" {
		return nil, brokerMissing()
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, status.Error(codes.Internal, "encoding the Sandbox storage request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://k8sagent/v1/sandbox-csi", bytes.NewReader(body))
	if err != nil {
		return nil, status.Error(codes.Internal, "building the Sandbox storage request")
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{
		Transport:     &http.Transport{DialContext: b.dial, DisableKeepAlives: true, DisableCompression: true},
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Error(codes.Unavailable, "Sandbox storage broker unavailable")
	}
	defer res.Body.Close()
	// A missing Node, volume, or receipt cannot prove that a writer has stopped.
	// Never include untrusted error bodies, headers or host details in Events.
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusAccepted, http.StatusConflict:
		return nil, status.Error(codes.Aborted, "Sandbox storage operation is pending or fenced")
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, status.Error(codes.PermissionDenied, "Sandbox storage request denied")
	case http.StatusBadRequest:
		return nil, status.Error(codes.InvalidArgument, "invalid Sandbox storage request")
	case http.StatusNotFound, http.StatusPreconditionFailed:
		return nil, status.Error(codes.FailedPrecondition, "Sandbox storage binding could not be verified")
	default:
		return nil, status.Error(codes.Unavailable, "Sandbox storage broker unavailable")
	}
	const limit = 4096
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	var out brokerResult
	if err != nil || len(data) > limit || json.Unmarshal(data, &out) != nil || out.Error != "" ||
		(out.Status != 0 && out.Status != http.StatusOK) || (out.closed() && in.Verb == "provision") ||
		out.SandboxID != in.SandboxID || !out.matchesVolume(in) {
		return nil, status.Error(codes.Unavailable, "invalid Sandbox storage receipt")
	}
	if in.Verb == "publish" && (out.Generation < 1 || out.closed()) {
		return nil, status.Error(codes.FailedPrecondition, "no active Sandbox attachment generation")
	}
	if (in.Verb == "reclaim" || in.Verb == "replay") && out.Closed == nil {
		return nil, status.Error(codes.Unavailable, "missing Sandbox reclaim disposition")
	}
	if (in.Verb == "unpublish" || in.Verb == "reclaimed") && !out.closed() {
		return nil, status.Error(codes.Aborted, "waiting for confirmed Sandbox volume release")
	}
	return &out, nil
}

func volumeID(s string) bool  { return ids.IsSlug(s) && s[:4] == "vol_" }
func sandboxID(s string) bool { return ids.IsSlug(s) && s[:4] == "sbx_" }
