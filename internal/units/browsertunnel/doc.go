// Package browsertunnel is the part "browser-tunnel" (EPC-006, SPC-002). With it a
// person finishes the sign-in of a remote program in their own browser.
//
// Unit writes the files of the part: on a workstation the hook that takes the
// address of a sign-in, on the person's machine the entries for SSH. The undo comes
// from the journal of the part.
//
// HandleStore keeps an address on the workstation until it is fetched once. Client
// fetches it, opens the tunnel and the browser, and closes the tunnel again. The
// tunnel belongs to a job of systemd or launchd, which runs Job. So it ends when
// Client is gone, and at its time limit at the latest.
//
// What Client says about a tunnel comes from the sockets and the processes of its own
// machine. The workstation can write into the log of ssh, so that log decides nothing.
// An answer that could not be read is unknown, and never "nothing listens".
package browsertunnel
