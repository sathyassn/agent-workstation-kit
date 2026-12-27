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
// A folder that the check made goes away again, unless the server started meanwhile: it
// needs the folder for every connection. The server can also start between the question
// and the removal, so the check asks again and then puts the folder back.
const checkScript = `sshd=$1 keygen=$2 folder=$3 meanwhile=$4 ctl=$5
shift 5
[ -x "$sshd" ] || exit 0
work= made=
stopped() { case $("$ctl" show --property=ActiveState --value ssh.service) in inactive|failed) ;; *) return 1 ;; esac; }
clean() {
	[ -z "$work" ] || rm -rf "$work"
	[ -n "$made" ] && stopped || return 0
	rmdir "$folder" || return 0
	stopped || mkdir -p -m 0755 "$folder"
}
trap clean EXIT
if [ "$folder" != ` + noFolder + ` ] && [ ! -d "$folder" ]; then
	if mkdir -m 0755 "$folder"; then made=yes; elif [ ! -d "$folder" ]; then exit 1; fi
fi
umask 077
work=$(mktemp -d "$meanwhile/wskit-sshd.XXXXXX") || exit 1
"$keygen" -q -t ed25519 -N "" -f "$work/key" || exit 1
"$sshd" -h "$work/key" "$@"`

// noFolder stands for the folder on a Mac, where sshd wants none.
const noFolder = "none"

// reloadScript makes the SSH server of Ubuntu read its settings. $1 is systemctl.
//
// The port belongs to the socket. systemd takes it from the settings of sshd when it
// reads its units again, and the socket takes it when it starts again, which needs a
// stopped server. The connections that are open go on, because each has its own
// process. A server that the undo masked again must not go on alone.
const reloadScript = `ctl=$1
"$ctl" daemon-reload || exit 1
boot=$("$ctl" show --property=UnitFileState --value ssh.service) || exit 1
if [ "$boot" = masked ]; then exec "$ctl" stop ssh.service; fi
if "$ctl" is-active --quiet ssh.socket || "$ctl" is-enabled --quiet ssh.socket; then
	"$ctl" stop ssh.service || exit 1
	exec "$ctl" restart ssh.socket
fi
if "$ctl" is-active --quiet ssh.service; then exec "$ctl" reload-or-restart ssh.service; fi`

func checkCommand(folder string, args ...string) []string {
	return append([]string{shellProgram, "-c", checkScript, "sh", sshdProgram, keygenProgram, folder, "/tmp", systemctl}, args...)
}

func reloadCommand() []string { return []string{shellProgram, "-c", reloadScript, "sh", systemctl} }
