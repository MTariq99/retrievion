package errs

import "errors"

var (
	ErrInvalidURL     = errors.New("web: invalid url")
	ErrNotHTML        = errors.New("web: url is not an html page")
	ErrTooLarge       = errors.New("web: page is too large")
	ErrNoContent      = errors.New("web: page has no readable text")
	ErrUpstreamStatus = errors.New("web: unexpected upstream status")
	ErrBlockedAddress = errors.New("web: address is not allowed")
)
