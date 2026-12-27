// Package power implements the "power" system-scope unit for macOS. On a Mac
// that stands in one place and has always-on services, it turns off sleep on
// wall power and makes the Mac start again after a power failure. It records
// the exact earlier values first, and undo puts them back unless somebody
// changed a value since.
//
// The package also holds the read-only check of whether a Mac comes back
// after a power cut (Comeback).
package power
