package registry

import (
	"errors"
	"net/http"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

func classifyRemote(err error) error {
	var transportError *transport.Error
	if errors.As(err, &transportError) {
		switch transportError.StatusCode {
		case http.StatusUnauthorized:
			return &Error{Kind: ErrorUnauthorized, Err: errors.New("registry authentication is required or the supplied credentials are invalid")}
		case http.StatusForbidden:
			return &Error{Kind: ErrorForbidden, Err: errors.New("registry access was denied")}
		case http.StatusNotFound:
			return &Error{Kind: ErrorNotFound, Err: errors.New("image or manifest was not found")}
		case http.StatusTooManyRequests:
			return &Error{Kind: ErrorRateLimited, Err: errors.New("the registry rate limit was exceeded; wait and try again")}
		}
	}
	return &Error{Kind: ErrorRemote, Err: err}
}
