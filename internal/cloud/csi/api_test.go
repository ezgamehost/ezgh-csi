package csi

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ezgamehost/ezgh-csi/internal/ezghclient/apiclient"
)

func TestUnauthorizedIsUnavailable(t *testing.T) {
	err := APIStatus(&apiclient.Error{Service: "Block Storage", Status: 401, Code: "unauthenticated", Message: "no"}, nil)
	if status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
}

func TestSpendLimitIsNotAnInternalError(t *testing.T) {
	err := APIStatus(&apiclient.Error{Service: "Block Storage", Status: 403, Code: "spend_limit_reached", Message: "Spend limit reached."}, nil)
	if status.Code(err) != codes.PermissionDenied || status.Convert(err).Message() != "Spend limit reached." {
		t.Fatal(err)
	}
}
