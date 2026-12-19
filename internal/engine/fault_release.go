//go:build !faultinject

package engine

func configureFault(*Options) {}

// fault runs only an unexported test-only boundary callback when present;
// non-test release builds have no setter for pointHook and ignore Options.Fault.
func (e *Engine) fault(p Point) {
	if e.opts.pointHook != nil {
		e.opts.pointHook(p)
	}
}
