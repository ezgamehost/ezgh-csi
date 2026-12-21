//go:build !linux

package blockstore

import (
	"context"
	"errors"
)

func NewSandboxNode(context.Context, string) (*SandboxNode, error) {
	return nil, errors.New("the Sandbox CSI guest requires Linux")
}
