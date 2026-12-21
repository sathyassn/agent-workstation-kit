//go:build !faultinject

package engine

func configureFault(*Options) {}

// Calls to this empty method are removed from release builds.
func (*Engine) fault(Point) {}
