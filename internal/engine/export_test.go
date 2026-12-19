package engine

// SetPointHookForTest installs a deterministic test boundary callback on o.
// Because this helper lives in a _test.go file and writes an unexported field,
// non-test release builds cannot set a boundary hook.
func SetPointHookForTest(o *Options, fn FaultFunc) {
	o.pointHook = fn
}
