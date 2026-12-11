package schema

import "errors"

// Sentinel errors returned by package schema.
var (
	ErrInvalidConfig    = errors.New("invalid schema configuration")
	ErrUnknownKey       = errors.New("unknown configuration key")
	ErrSecretForbidden  = errors.New("secrets must never be stored in configuration")
	ErrUnsupportedMode  = errors.New("unsupported interview mode")
	ErrUnsupportedLayer = errors.New("unsupported configuration layer")
)
