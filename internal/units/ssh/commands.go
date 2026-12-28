package ssh

const (
	sshdProgram   = "/usr/sbin/sshd"
	keygenProgram = "/usr/bin/ssh-keygen"
	shellProgram  = "/bin/sh"
	systemctl     = "/usr/bin/systemctl"
	idProgram     = "/usr/bin/id"

	// runFolder is where sshd wants an empty folder on Ubuntu. systemd makes it when
	// the server starts, so it is not there while nobody was connected yet.
	runFolder = "/run/sshd"
)

// checkScript asks sshd about its settings and changes nothing. $1 is sshd, $2
// ssh-keygen, $3 the folder that sshd wants, or noFolder, $4 a folder for what the
// check needs meanwhile, $5 systemctl, and the rest are the arguments for sshd.
//
// sshd refuses to check anything while the machine has no key of its own, which a
// Mac gets only at the first connection. So the check brings a key that nobody
// uses. Without sshd there is nothing to check.
//
// It names every other tool by its full path: it runs as root, and on an Intel Mac
// another account can own a folder that a search path names, such as /usr/local/bin.
//
// A folder that the check made goes away again, unless the server started meanwhile: it
// needs the folder for every connection. The server can also start between the question
// and the removal, so the check asks again and then puts the folder back.
const checkScript = `sshd=$1 keygen=$2 folder=$3 meanwhile=$4 ctl=$5
shift 5
[ -x "$sshd" ] || exit 0
work= made=
stopped() { case $("$ctl" show --property=ActiveState --value ssh.service) in inactive|failed) ;; *) return 1 ;; esac; }
clean() {
	[ -z "$work" ] || /bin/rm -rf "$work"
	[ -n "$made" ] && stopped || return 0
	/bin/rmdir "$folder" || return 0
	stopped || /bin/mkdir -p -m 0755 "$folder"
}
trap clean EXIT
if [ "$folder" != ` + noFolder + ` ] && [ ! -d "$folder" ]; then
	if /bin/mkdir -m 0755 "$folder"; then made=yes; elif [ ! -d "$folder" ]; then exit 1; fi
fi
umask 077
work=$(/usr/bin/mktemp -d "$meanwhile/wskit-sshd.XXXXXX") || exit 1
"$keygen" -q -t ed25519 -N "" -f "$work/key" || exit 1
"$sshd" -h "$work/key" "$@"`

// noFolder stands for the folder on a Mac, where sshd wants none.
const noFolder = "none"

// reloadScript makes the SSH server of Ubuntu read its settings. $1 is systemctl and $2
// the note that the socket was active before this script restarted it.
//
// The port belongs to the socket. systemd takes it from the settings of sshd when it
// reads its units again, and the socket takes it when it starts again, which needs a
// stopped server. The connections that are open go on, because each has its own
// process. A server that the undo masked again must not go on alone.
//
// The note goes only when the socket has been seen active again after its restart. A
// socket whose restart failed, such as one of an apply whose settings the timer then took
// back, is failed; a cut can also leave it stopped between the steps. While the note is
// there and no ssh.service runs alone, the next run starts the socket, whatever the
// settings are: this script runs after each apply, undo and take-back, and a second try
// after a cut does the same. A socket that a person stopped has no note and stays
// stopped, also when it starts with the machine.
const reloadScript = `ctl=$1 note=$2
"$ctl" daemon-reload || exit 1
boot=$("$ctl" show --property=UnitFileState --value ssh.service) || exit 1
if [ "$boot" = masked ]; then exec "$ctl" stop ssh.service; fi
if "$ctl" is-active --quiet ssh.socket; then
	/bin/mkdir -p -m 0700 "${note%/*}" && : > "$note" || exit 1
	"$ctl" stop ssh.service || exit 1
	"$ctl" restart ssh.socket || exit 1
	"$ctl" is-active --quiet ssh.socket || exit 1
	exec /bin/rm -f "$note"
fi
if [ -e "$note" ] && ! "$ctl" is-active --quiet ssh.service; then
	if "$ctl" is-failed --quiet ssh.socket; then "$ctl" reset-failed ssh.socket || exit 1; fi
	"$ctl" start ssh.socket || exit 1
	"$ctl" is-active --quiet ssh.socket || exit 1
	exec /bin/rm -f "$note"
fi
if "$ctl" is-active --quiet ssh.service; then exec "$ctl" reload-or-restart ssh.service; fi`

// socketNote is where reloadScript notes that ssh.socket was active before it restarted
// it. It lives in /run, so it goes with a restart of the machine, which starts the
// socket again anyway.
const socketNote = "/run/agent-workstation-kit/ssh-socket-was-active"

func checkCommand(folder string, args ...string) []string {
	return append([]string{shellProgram, "-c", checkScript, "sh", sshdProgram, keygenProgram, folder, "/tmp", systemctl}, args...)
}

func reloadCommand() []string {
	return []string{shellProgram, "-c", reloadScript, "sh", systemctl, socketNote}
}
