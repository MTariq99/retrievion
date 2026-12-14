package errs

import "errors"

var (
	ErrSourceForbidden  = errors.New("sources: not allowed")
	ErrSourceNotFound   = errors.New("sources: not found")
	ErrSourceValidation = errors.New("sources: invalid request")
	ErrSourceDuplicate  = errors.New("sources: a source with this name already exists")
)
