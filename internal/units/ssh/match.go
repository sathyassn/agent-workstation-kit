package ssh

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// groupsOf are all groups of an account. known is false when the system cannot say.
type groupsOf func(name string) (groups []string, known bool)

// harmless are the settings below a Match that keep nobody out and let nobody in. Those
// that switch on another way to sign in are here too, because the kit sets
// AuthenticationMethods, and that one is not harmless.
func harmless(keyword string) bool {
	return slices.Contains([]string{
		"acceptenv", "allowagentforwarding", "allowstreamlocalforwarding", "allowtcpforwarding", "authorizedkeyscommand",
		"authorizedkeyscommanduser", "authorizedprincipalscommand", "authorizedprincipalscommanduser", "authorizedprincipalsfile",
		"banner", "casignaturealgorithms", "channeltimeout", "chrootdirectory", "clientalivecountmax", "clientaliveinterval",
		"disableforwarding", "exposeauthinfo", "forcecommand", "gatewayports", "gssapiauthentication", "hostbasedacceptedalgorithms",
		"hostbasedauthentication", "hostbasedusesnamefrompacketonly", "ignorerhosts", "ipqos", "kerberosauthentication", "loglevel",
		"maxauthtries", permitListen, permitOpen, "permittty", "permittunnel", "permituserrc", "rekeylimit", "setenv",
		"streamlocalbindmask", "streamlocalbindunlink", "subsystem", "trustedusercakeys", "unusedconnectiontimeout",
		"x11displayoffset", "x11uselocalhost",
	}, keyword)
}

// touches reports whether the line can count for a connection of the account name. It
// looks only at the account and its groups, so every other condition can be true.
func (d directive) touches(name string, groups groupsOf) bool {
	for i := 0; i < len(d.when); i++ {
		what, value, joined := strings.Cut(d.when[i], "=")
		what = strings.ToLower(what)
		if what == matchAll {
			continue
		}
		if what == "invalid-user" {
			return false // the account exists
		}
		if !joined {
			if i++; i == len(d.when) {
				return true // sshd refuses this line
			}
			value = d.when[i]
		}
		switch what {
		case "user":
			if !inList(name, value) {
				return false
			}
		case "group":
			if in, known := inGroups(name, value, groups); known && !in {
				return false
			}
		}
	}
	return true
}

// keepsOut reports whether DenyUsers, DenyGroups or AllowGroups with these values can
// keep the account name out, from anywhere.
func keepsOut(keyword string, values []string, name string, groups groupsOf) bool {
	if keyword == kwDenyUsers {
		return slices.ContainsFunc(values, func(pattern string) bool {
			pattern, _, _ = strings.Cut(pattern, "@")
			return matches(name, pattern)
		})
	}
	mine, known := groups(name)
	// The system lists the groups with spaces between them.
	if !known || slices.ContainsFunc(values, func(pattern string) bool { return strings.ContainsAny(pattern, " \t") }) {
		return true
	}
	in := slices.ContainsFunc(mine, func(group string) bool {
		return slices.ContainsFunc(values, func(pattern string) bool { return matches(group, pattern) })
	})
	return in == (keyword == kwDenyGroups)
}

// inGroups reports whether a group of the account name is in the list. One that the list
// takes out with ! decides.
func inGroups(name, list string, groups groupsOf) (in, known bool) {
	mine, known := groups(name)
	if !known || strings.ContainsAny(list, " \t") {
		return false, false
	}
	for _, group := range mine {
		if inList(group, strings.ReplaceAll(list, "!", "")) && !inList(group, list) {
			return false, true
		}
		in = in || inList(group, list)
	}
	return in, true
}

// inList reports whether name is in a list of patterns with commas. A pattern with !
// takes it out.
func inList(name, list string) bool {
	in := false
	for pattern := range strings.SplitSeq(list, ",") {
		if not, ok := strings.CutPrefix(pattern, "!"); ok && matches(name, not) {
			return false
		}
		in = in || matches(name, pattern)
	}
	return in
}

// matches compares name with a pattern of sshd: * is any text, and ? is one character.
func matches(name, pattern string) bool {
	switch {
	case pattern == "":
		return name == ""
	case pattern[0] == '*':
		return matches(name, pattern[1:]) || (name != "" && matches(name[1:], pattern))
	case name == "":
		return false
	}
	return (pattern[0] == '?' || pattern[0] == name[0]) && matches(name[1:], pattern[1:])
}

// listensElsewhere reports whether a ListenAddress makes the server listen where the
// options do not say so. Without ssh.listen_address every address is right.
func (c config) listensElsewhere(value string) bool {
	port := c.port
	addr, err := netip.ParseAddr(strings.Trim(value, "[]"))
	if err != nil {
		var with netip.AddrPort
		if with, err = netip.ParseAddrPort(value); err == nil {
			addr, port = with.Addr(), int(with.Port())
		}
	}
	if err != nil { // a name
		_, text, _ := strings.Cut(value, ":")
		return c.address != "" || (text != "" && text != strconv.Itoa(c.port))
	}
	return port != c.port || (c.address != "" && addr.String() != c.address)
}
