package seerr

import "errors"

// ErrNotFound means a checked title has no order for the requested tier.
var ErrNotFound = errors.New("seerr: not found")
