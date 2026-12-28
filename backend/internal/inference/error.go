package inference

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// Error describes a provider failure without retaining URLs, payloads or
// credentials. Callers use the kind and HTTP status to decide when to retry.
type Error struct {
	Status int
	Kind   string
}

func (e *Error) Error() string {
	switch e.Kind {
	case "status":
		return fmt.Sprintf("Provider returned HTTP %d", e.Status)
	case "timeout":
		return "Provider request timed out"
	case "connect":
		return "Provider connection failed"
	case "body", "transport":
		return "Provider transfer failed"
	case "decode":
		return "Could not decode provider response"
	default:
		return "Provider request failed"
	}
}

var errProviderJSON = errors.New("Invalid provider JSON response")

// TransferError classifies transfer failures, including deadlines reached
// after receiving the response headers.
func TransferError(ctx context.Context, err error, kind string) error {
	var netErr net.Error
	var op *net.OpError
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return context.Canceled
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout():
		kind = "timeout"
	case errors.As(err, &op) && op.Op == "dial":
		kind = "connect"
	}
	return &Error{Kind: kind}
}
