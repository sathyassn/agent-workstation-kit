// Package safetytimer takes a change back by itself, unless a person confirms in
// time that they still get into the machine. It is for changes that can lock a
// person out: firewall, remote login, remote desktop, office VPN (ADR 0005
// section 6, SPC-001 "Dead-man timer").
//
// The order of one change is:
//
//  1. The engine saves the way back in its journal.
//  2. Start writes the state file and installs the job of the operating system.
//     Without the job, nothing is changed.
//  3. The engine makes the change and checks it.
//  4. The timer waits for Confirm, for a fixed time from here on.
//
// The job calls Check again and again, and at every start of the machine. It takes
// the run back when the time is over, when the machine was started again, or when
// the program that made the change ended before the change was finished. The
// take-back is the undo of the engine (Engine.TakeBack). This package only decides
// when.
//
// One write decides each step, so a kill at any moment leaves either the state
// before or the state after it. The confirmation is a write in the journal, beside
// the way back of the run. Every other step is a write of the state file.
//
// In doubt the change goes back, except when its confirmation is proven. So a lost
// or damaged state file takes the run of the job back, and so do maxUndecided
// checks in a row that could not read what they need. The job itself knows the
// run and the program that makes the change. A confirmation that is there and
// cannot be read is not proven, but nothing goes back beside it.
//
// After the files are back, Options.Settle makes the service read them, because
// files alone let nobody in.
//
// Each change names the ways in that it can block. A person confirms over one of
// them, and the change asks for exactly these before its first write (ForParts).
//
// The package sysjob is the job of systemd and launchd. NewSessions finds the
// connection of the person among the processes of the machine.
package safetytimer
