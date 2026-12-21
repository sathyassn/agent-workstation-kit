// Package testroot holds an engine-private capability token that allows only
// internal/engine/enginetest to construct simulated-root test engines.
package testroot

// Token authorises a test-only simulated-root engine inside internal/engine.
// Go's internal package visibility prevents any package outside
// internal/engine/... from importing or constructing this type.
type Token struct {
	allowed bool
}

// NewToken returns a valid Token for test-only simulated-root engines.
func NewToken() Token {
	return Token{allowed: true}
}

// Allowed reports whether t was created by NewToken.
func (t Token) Allowed() bool {
	return t.allowed
}
