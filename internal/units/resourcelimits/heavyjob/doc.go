// Package heavyjob holds back heavy jobs, such as full test runs, on a Mac
// when memory is short (EPC-010 AC-12, ADR 0005 section 7a). macOS has no
// memory limit for a group of programs, so each heavy job is started through
// a Runner:
//
//   - at the warn level, or when the limit of simultaneous jobs is reached,
//     the job waits, up to the time its caller allows;
//   - at the critical level the newest running job is stopped, first politely
//     and then firmly, and its caller gets ExitStopped.
//
// There is no background service. Each runner supervises only the job it
// started, and the runners of one account meet in a state folder (Store). At
// the critical level every runner looks there, and the one that owns the
// newest job stops it. No runner ever signals another runner's job.
//
// A runner holds a lock on its own file in that folder for as long as it
// lives. The kernel drops the lock when the runner dies, however it dies, so
// a crashed runner does not count and never blocks the others.
package heavyjob
