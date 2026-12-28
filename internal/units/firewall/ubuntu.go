package firewall

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

const (
	noUFW = "UFW is not installed. Apply the part packages first"
	// halfOn is a firewall whose file and loaded rules say two things. An undo could
	// not bring that back, and off is safe because nothing is closed then.
	halfOn = "UFW is turned on in its settings and does not work now, or the other way round. Turn it off first, and the kit turns it on: sudo ufw disable"

	// reliedFile names the rules of a person that the last apply counted on.
	reliedFile = "/var/lib/agent-workstation-kit/firewall/rules-of-yours"

	ipv6Unknown = "UFW leaves IPv6 out (IPV6 in /etc/default/ufw is not yes), so wskit cannot say what comes in over IPv6"

	mdnsStays = "UFW comes with a rule that lets in questions from devices that look for others (mDNS), on every network. The kit leaves that file alone"
	noAnswer  = "With mdns = \"off\", Avahi stops, so Ubuntu does not answer them. Printers and screens are no longer found by themselves. A printer that you added by its address goes on working"
)

// ubuntu is the work of one look at an Ubuntu machine.
type ubuntu struct {
	p   *part
	c   config
	now linux.UFWState
	you present
	w   managed.Want
	// private is the interface of the private network, or empty.
	private string
	// asked are the openings so far, and wanted those of them that need a rule of the
	// kit.
	asked, wanted []linux.UFWOpening
	// relied are the openings that a rule of a person makes, each with that rule.
	relied []string
	// answers are the interfaces on which the machine answers questions of mDNS.
	answers []string
}

func (p *part) onUbuntu(ctx context.Context, c config) (managed.Want, error) {
	u := &ubuntu{p: p, c: c}
	var err error
	if u.now, err = p.ufw.Look(ctx); err != nil {
		return managed.Want{}, fmt.Errorf("firewall: %w", err)
	}
	if !u.now.Installed {
		return managed.Want{Blocked: []string{noUFW}}, nil
	}
	if u.you, err = p.login(ctx); err != nil {
		return managed.Want{}, err
	}
	server, err := p.ufw.SSHServer(ctx)
	if err != nil {
		return managed.Want{}, fmt.Errorf("firewall: %w", err)
	}
	if u.now.On != u.now.Loaded {
		u.block(halfOn)
	}
	var notes []string
	u.w.Ways, notes = ways(c.remoteAccess, server)
	missing, err := u.privateNetwork(ctx)
	if err != nil {
		return managed.Want{}, err
	}
	if c.remoteAccess && missing != "" {
		u.block("Nothing is closed before the private network is up: " + missing)
		return u.w, nil
	}
	u.loginFirst()
	if c.remoteAccess {
		u.open(linux.UFWOpening{Interface: u.private, Port: c.sshPort, Protocol: protocolTCP}, "SSH over the private network")
		u.note(notes...)
		u.note("Do not count on UFW to limit what devices of the private network reach here. Tailscale has a rule of its own that lets in " +
			"everything on " + u.private + ", and it can stand before UFW. Set the limits in the access rules of your private network")
		u.undoWays()
	}
	if err := u.localNetworks(); err != nil {
		return managed.Want{}, err
	}
	u.keepsYouOut()
	u.withoutIPv6()
	u.policies()
	if err := u.avahi(ctx); err != nil {
		return managed.Want{}, err
	}
	u.relies()
	u.rulesOfOthers()
	return u.w, nil
}

func (u *ubuntu) block(reason string) { u.w.Blocked = append(u.w.Blocked, reason) }

func (u *ubuntu) note(lines ...string) { u.w.Notes = append(u.w.Notes, lines...) }

func (u *ubuntu) set(key contract.StateKey, value, label string) {
	u.w.Settings = append(u.w.Settings, managed.Setting{Provider: u.p.ufw, Key: key, Value: value, Label: label})
}

// privateNetwork finds the interface of the private network. missing says why it is not
// up.
func (u *ubuntu) privateNetwork(ctx context.Context) (missing string, err error) {
	network, err := u.p.o.PrivateNetwork(ctx)
	switch {
	case ctx.Err() != nil:
		return "", fmt.Errorf("ask about the private network: %w", ctx.Err())
	case err != nil:
		return err.Error(), nil // it names no address
	case !network.Up():
		return network.Reason(), nil
	}
	u.private = network.Interface
	return "", nil
}

// others are the rules that the kit did not write.
func (u *ubuntu) others() []linux.UFWRule {
	return slices.DeleteFunc(slices.Clone(u.now.Rules), linux.UFWRule.OfKit)
}

// closes reports whether the change stops something that gets in now.
func (u *ubuntu) closes() bool { return !u.now.On || u.now.Incoming == linux.UFWAllow }

// loginFirst makes the first rule: the one for the connection in use.
func (u *ubuntu) loginFirst() {
	switch {
	case !u.you.known:
		return // keepsYouOut decides
	case !u.you.network():
		u.note(u.you.atTheMachine())
		return
	case !u.c.remoteAccess:
		u.block(noAccessWanted(u.you))
		return
	}
	o := linux.UFWOpening{Interface: u.you.via, Port: u.you.Local.Port(), Protocol: protocolTCP}
	where := fmt.Sprintf("You are connected over %s, port %d, over ", u.you.through(), o.Port)
	if o.Interface == u.private {
		u.note(where + "the private network (" + u.private + "). The rule for this comes first")
		u.open(o, "Your connection now")
		return
	}
	// A local network stays closed, except while somebody needs it to work here.
	where += "the network of " + o.Interface
	mine := slices.ContainsFunc(u.now.Rules, func(r linux.UFWRule) bool { return r.OfKit() && r.Same(o) })
	rule, found := linux.FirstRule(u.others(), o)
	switch {
	case found && rule.LetsIn() && u.now.OthersLetIn(o): // in each address family
		u.note(where + ". Your own rule lets that in and stays: " + rule.Text())
	case !mine && !u.closes():
		u.note(where + ". UFW is on already, and the kit closes nothing that is open now")
	default:
		u.note(where+". The rule for this comes first, and it lets every device of that network ask for this port",
			"Connect over the private network later and make the same change again. It then takes this rule away")
		u.open(o, "Your connection now")
	}
}

// open wants a rule for o, unless a person has one for the same. UFW keeps only one of
// that kind, and it would not add a second one. The rule of the kit comes before all
// others, so a rule of a person that keeps some of o out stops the change.
func (u *ubuntu) open(o linux.UFWOpening, label string) {
	if slices.Contains(u.asked, o) {
		return
	}
	u.asked = append(u.asked, o)
	// The way that the plan took is in the rules: a rule of the kit for o means that
	// the kit added its own. Verify and a later plan keep that way and do not decide
	// anew, also when a rule of the person now stands beside it (A12).
	mine := slices.ContainsFunc(u.now.Rules, func(r linux.UFWRule) bool { return r.Same(o) && r.OfKit() })
	i := slices.IndexFunc(u.now.Rules, func(r linux.UFWRule) bool { return r.Same(o) && !r.OfKit() })
	if i < 0 || mine {
		u.addRule(o, label)
		return
	}
	own := u.now.Rules[i]
	if !own.LetsIn() {
		u.block(label + ": your rule keeps it out. Take the rule away first: sudo ufw delete " + own.Text())
		return
	}
	// In each address family. Your own rule is your choice, also a limit.
	proof := u.now.Own(o)
	switch {
	case proof.HasStopped:
		u.block(label + ": your rule `" + own.Text() + "` lets it in, but an earlier one can stop it: " + proof.Stopped.Text() + ". Put them in the right order first")
	case proof.Unknown && u.stoppedUnknown(o, label):
	case proof.Unknown:
		// UFW would not add the rule of the kit where yours is, so the kit counts on
		// yours and says what it cannot see.
		u.note(label+": your own rule lets it in: "+own.Text(),
			label+": wskit "+u.whyUnknown()+", so it cannot tell whether your rule holds for IPv4 and IPv6. wskit firewall verify checks each of them after the change")
		u.relied = append(u.relied, string(o.Key())+" "+own.Text())
	case !proof.Proven && own.Action == linux.UFWLimit:
		// The rule of the kit would take the place of your limit, because UFW keeps
		// one rule of that kind.
		u.block(label + ": " + u.notProven() + " The rule of the kit for it would take the place of your limit `" + own.Text() +
			"`. Take your limit away first, or add it again so that IPv4 and IPv6 both have it: sudo ufw " + own.Text())
	case !proof.Proven:
		u.note(label + ": " + u.notProven() + " The kit adds its own rule for it, as for a port without your rule")
		u.addRule(o, label)
	default:
		u.note(label + ": your own rule lets it in already: " + own.Text())
		if proof.HasLimit {
			u.note(label + ": " + LimitBefore(proof.Limit))
		}
		u.relied = append(u.relied, string(o.Key())+" "+own.Text())
	}
}

// addRule wants the rule of the kit for o, before all others. A rule of a person that
// keeps some of o out, a deny or a limit, stops the change and is named.
func (u *ubuntu) addRule(o linux.UFWOpening, label string) {
	u.wanted = append(u.wanted, o)
	// For each address family, because a rule can be there for one of them only.
	if rule, kitFirst, found := u.now.KeptOut(o); found {
		switch {
		case !u.now.OrderKnown():
			u.block(label + ": " + u.unknownOrder(rule))
		case kitFirst:
			u.note(label + ": your rule `" + rule.Text() + "` comes after the rule of the kit, so it keeps nothing out here")
		default:
			u.block(label + ": your rule `" + rule.Text() + "` keeps some or all of this out, and the rule of the kit would come before it. " +
				"Take your rule away first, or let this in yourself: " + o.AllowFirst())
		}
	}
	u.set(o.Key(), linux.RuleOfKit, fmt.Sprintf("%s: rule of UFW for port %d/%s on %s", label, o.Port, o.Protocol, o.Interface))
}

// LimitBefore is the sentence for a limit of a person that comes before their own
// rule for a port. The limit is their choice, and it keeps counting.
func LimitBefore(limit linux.UFWRule) string {
	return "your limit `" + limit.Text() + "` comes before it and keeps counting"
}

// notProven says why the kit does not count on a rule of a person.
func (u *ubuntu) notProven() string {
	return "Your rule for it does not hold for both IPv4 and IPv6."
}

// stoppedUnknown blocks when wskit cannot read the order of each address family and
// another rule of a person can keep some of o out. It names that rule.
func (u *ubuntu) stoppedUnknown(o linux.UFWOpening, label string) bool {
	rule, _, found := u.now.KeptOut(o)
	if !found || rule.Same(o) {
		return false
	}
	u.block(label + ": " + u.unknownOrder(rule))
	return true
}

// whyUnknown says why wskit cannot read the rules of each address family.
func (u *ubuntu) whyUnknown() string {
	if u.now.Loaded {
		return "cannot read the rule table of UFW"
	}
	return "cannot read the order of the rules for IPv6 while UFW is not active"
}

// unknownOrder says why a rule of a person stops the change while wskit cannot read
// the rules of each address family.
func (u *ubuntu) unknownOrder(rule linux.UFWRule) string {
	return "wskit " + u.whyUnknown() + ", so it cannot tell whether your rule `" + rule.Text() +
		"` keeps some or all of this out. Take it away first, make the change, and add it again afterwards if you still want it"
}

// relies writes down which rules of a person take the place of one of the kit, so the
// check sees when one of them is gone.
func (u *ubuntu) relies() {
	if len(u.relied) == 0 {
		return
	}
	text := "# Written by the Agent Workstation Kit. It counts on these rules of UFW, which it did not write.\n" + strings.Join(u.relied, "\n") + "\n"
	u.w.Files = append(u.w.Files, managed.File{Path: reliedFile, Data: []byte(text)})
	u.note("The kit counts on your own rules above and remembers them in " + reliedFile + ". wskit firewall verify says when one of them is gone")
}

// withoutIPv6 stops a change that would leave the machine open on addresses that UFW
// does not look at.
func (u *ubuntu) withoutIPv6() {
	switch {
	case !u.now.WithoutIPv6:
	case u.now.HasIPv6:
		u.block(ipv6Unknown + ", and this machine has an address for IPv6. Set IPV6=yes in that file first")
	default:
		u.note(ipv6Unknown + ". This machine has no address for IPv6 now")
	}
}

// keepsYouOut blocks a change that could cut off a connection that nobody knows.
func (u *ubuntu) keepsYouOut() {
	if u.you.known {
		return
	}
	drops := slices.ContainsFunc(u.now.Rules, func(r linux.UFWRule) bool {
		o, ok := r.Opening()
		return ok && r.OfKit() && o.Protocol == protocolTCP && !slices.Contains(u.wanted, o)
	})
	if u.closes() || drops {
		u.block(unknownLogin)
	}
}

// policies closes what no rule opens, and turns UFW on at the end. What leaves the
// machine stays as it is.
func (u *ubuntu) policies() {
	closed := func(policy string) string {
		if policy == linux.UFWAllow {
			return linux.UFWDeny
		}
		return policy // reject closes too
	}
	u.set(linux.UFWKeyIncoming, closed(u.now.Incoming), "What comes in without a rule")
	u.set(linux.UFWKeyRouted, closed(u.now.Routed), "What passes through this machine without a rule")
	if u.now.Boot == linux.FirewallOn || u.now.Boot == linux.FirewallOff {
		u.set(linux.UFWKeyBoot, linux.FirewallOn, "UFW when the machine starts")
	} else {
		u.block("The service ufw is " + u.now.Boot + ", so the firewall would be gone after a restart. Set it back first: sudo systemctl unmask ufw")
	}
	u.set(linux.UFWKeyOn, linux.FirewallOn, "The firewall UFW")
	if u.now.Outgoing != linux.UFWAllow {
		u.note("UFW also stops what leaves this machine, because somebody set that. If the private network does not come up with it, wait: the safety timer puts everything back")
	}
}

// undoWays are others when the undo closes SSH again: UFW was on before the kit, and
// no rule let SSH in.
func (u *ubuntu) undoWays() {
	if u.closes() {
		return
	}
	o := linux.UFWOpening{Interface: u.private, Port: u.c.sshPort, Protocol: protocolTCP}
	if rule, found := linux.FirstRule(u.others(), o); !found || !rule.LetsIn() {
		u.w.UndoWays = []guard.Way{guard.Console}
	}
}

// localNetworks opens mDNS on the networks that a person chose.
func (u *ubuntu) localNetworks() error {
	if u.c.mdns == mdnsOff {
		return nil
	}
	cards, err := u.p.ufw.LocalNetworks()
	if err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	u.answers = u.c.interfaces
	if u.c.mdns == mdnsOn {
		if u.answers = cards; len(cards) == 0 {
			u.block("This machine has no network card, so mdns = \"on\" has nothing to open")
		}
	}
	for _, name := range u.answers {
		switch {
		case name == u.private:
			u.block(string(KeyMDNSInterfaces) + " names the private network " + name + ". The kit keeps mDNS off it")
		case !slices.Contains(cards, name):
			u.block(string(KeyMDNSInterfaces) + " names " + name + ", and this machine has no such network card. It has: " + strings.Join(cards, ", "))
		default:
			u.open(linux.UFWOpening{Interface: name, Port: mdnsPort, Protocol: protocolUDP}, "Devices that look for others (mDNS)")
		}
	}
	return nil
}

// avahi stops the service that answers in the local network, or lets it answer only on
// the interfaces that a person chose.
func (u *ubuntu) avahi(ctx context.Context) error {
	now, err := u.p.ufw.Avahi(ctx)
	if err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	running, boot := linux.AvahiStopped, linux.FirewallOff
	if u.c.mdns == mdnsOff {
		u.note(mdnsStays, noAnswer)
	} else {
		if !now.Installed {
			u.block("Avahi is not installed, and it answers for Ubuntu. Install the package avahi-daemon, or set mdns = \"off\"")
			return nil
		}
		running, boot = linux.AvahiRunning, linux.FirewallOn
		text, err := u.p.o.Host.Text(linux.AvahiConfig)
		if err != nil {
			return fmt.Errorf("firewall: %w", err)
		}
		if twice := namedTwice(text); twice != "" {
			u.block(linux.AvahiConfig + " " + twice + ", so wskit cannot tell which one you want. Leave only one of these lines")
			return nil
		}
		u.w.Files = append(u.w.Files, managed.File{Path: linux.AvahiConfig, Data: []byte(avahiFile(text, u.answers, u.private)), Shared: true})
		u.note("Avahi answers only on: " + strings.Join(u.answers, ", "))
	}
	switch now.Boot {
	case linux.ServiceMixed:
		u.block("Only one half of Avahi starts with the machine, and an undo could not bring that back. Turn it off first: sudo systemctl disable --now avahi-daemon.service avahi-daemon.socket")
	case linux.ServiceBlocked:
		if u.c.mdns != mdnsOff {
			u.block("Somebody masked Avahi, so it cannot answer. Take that away first: sudo systemctl unmask avahi-daemon.service avahi-daemon.socket")
			return nil
		}
		u.set(linux.AvahiKeyRunning, running, "Avahi now")
	default:
		u.set(linux.AvahiKeyRunning, running, "Avahi now")
		u.set(linux.AvahiKeyBoot, boot, "Avahi when the machine starts")
	}
	return nil
}

// rulesOfOthers lists the rules that stay.
func (u *ubuntu) rulesOfOthers() {
	others := u.others()
	if len(others) == 0 {
		return
	}
	u.note("These rules are not from the kit, and they stay:")
	for _, r := range others {
		line := "  " + r.Text()
		if r.LetsIn() && r.InterfaceIn == "" && r.From == "" {
			line += " (lets in from every network)"
		}
		u.note(line)
	}
}

// reliedOn reads which rules of a person the last apply counted on.
func (p *part) reliedOn() (map[linux.UFWOpening]string, error) {
	text, err := p.o.Host.Text(reliedFile)
	if err != nil {
		return nil, fmt.Errorf("firewall: %w", err)
	}
	out := map[linux.UFWOpening]string{}
	for line := range strings.Lines(text) {
		key, rule, _ := strings.Cut(strings.TrimSpace(line), " ")
		if o, err := linux.OpeningOf(contract.StateKey(key)); err == nil {
			out[o] = rule
		}
	}
	return out, nil
}

// checkPolicies fails when UFW lets in what no rule lets in. The apply sets both
// policies to deny, unless they were reject, so somebody changed them later.
func checkPolicies(now linux.UFWState) contract.CheckResult {
	var open []string
	if now.Incoming == linux.UFWAllow {
		open = append(open, "incoming")
	}
	if now.Routed == linux.UFWAllow {
		open = append(open, "routed")
	}
	wrong := ""
	if len(open) > 0 {
		wrong = "UFW lets in what no rule lets in (default " + strings.Join(open, " and ") + " policy allow). Make the change again, or set it yourself: " +
			"sudo ufw default deny " + strings.Join(open, " && sudo ufw default deny ")
	}
	return result("What no rule lets in", wrong, "it stays out")
}

// checkLoaded fails when the system lets in now what no rule lets in, incoming or
// routed, and when nobody can say (A09). Only when the file of UFW says otherwise does
// it name a reload.
func (p *part) checkLoaded(ctx context.Context, now linux.UFWState) contract.CheckResult {
	const name = "What no rule lets in now"
	if !now.Installed || !now.On || !now.Loaded {
		return result(name, "not checked: UFW is not active", "")
	}
	var open, differ []string
	for _, chain := range []struct{ name, word, file string }{{"INPUT", "incoming", now.Incoming}, {"FORWARD", "routed", now.Routed}} {
		loaded, err := p.ufw.LoadedPolicy(ctx, chain.name, now.IPv6)
		switch {
		case ctx.Err() != nil:
			return result(name, "not checked: "+ctx.Err().Error(), "")
		case err != nil:
			return result(name, "cannot tell: wskit could not read what the system lets in now: "+err.Error(), "")
		case loaded != linux.UFWAllow:
		case chain.file == linux.UFWAllow:
			open = append(open, chain.word)
		default:
			differ = append(differ, chain.word)
		}
	}
	switch {
	case len(differ) > 0:
		return result(name, "the system lets in "+strings.Join(differ, " and ")+" traffic that no rule lets in, although the settings of UFW say otherwise. Load them: sudo ufw reload", "")
	case len(open) > 0:
		return result(name, "the system lets in "+strings.Join(open, " and ")+" traffic that no rule lets in", "")
	}
	return result(name, "", "it stays out")
}

func (p *part) checkUbuntu(ctx context.Context, c config) ([]contract.CheckResult, error) {
	now, err := p.ufw.Look(ctx)
	if err != nil {
		return nil, fmt.Errorf("firewall: %w", err)
	}
	active := ""
	if !now.Installed || !now.On || !now.Loaded {
		active = "UFW is not active"
	}
	out := []contract.CheckResult{result("UFW now", active, "it is active"), checkPolicies(now), p.checkLoaded(ctx, now)}
	switch {
	case !now.WithoutIPv6:
	case now.HasIPv6:
		out = append(out, result("IPv6", ipv6Unknown+", and this machine has an address for IPv6. Set IPV6=yes in that file and make the change again", ""))
	default:
		out = append(out, result("IPv6", "", "not proven: "+ipv6Unknown+". This machine has no address for IPv6 now, so what follows is about IPv4"))
	}
	relied, err := p.reliedOn()
	if err != nil {
		return nil, err
	}
	var done []linux.UFWOpening
	check := func(name string, o linux.UFWOpening) {
		if slices.Contains(done, o) {
			return
		}
		done = append(done, o)
		wrong := now.Works(o)
		if rule := relied[o]; wrong != "" && rule != "" {
			wrong = "the kit counts on your rule `" + rule + "`, and it is gone or no longer works: " + wrong
		}
		out = append(out, result(name, wrong, "the rule works"))
	}
	named := func(o linux.UFWOpening) string {
		return fmt.Sprintf("port %d/%s on %s", o.Port, o.Protocol, o.Interface)
	}
	if c.remoteAccess {
		const wayIn = "SSH over the private network"
		network, err := p.o.PrivateNetwork(ctx)
		switch {
		case ctx.Err() != nil:
			return nil, fmt.Errorf("ask about the private network: %w", ctx.Err())
		case err != nil:
			out = append(out, result(wayIn, "wskit cannot check it: "+err.Error(), "")) // it names no address
		case !network.Up():
			out = append(out, result(wayIn, "nobody gets in this way now: "+network.Reason(), ""))
		default:
			o := linux.UFWOpening{Interface: network.Interface, Port: c.sshPort, Protocol: protocolTCP}
			check(wayIn+", "+named(o), o)
		}
	}
	for _, r := range now.Rules {
		if o, ok := r.Opening(); ok && r.OfKit() {
			check(named(o), o)
		}
	}
	for _, o := range slices.SortedFunc(maps.Keys(relied), func(a, b linux.UFWOpening) int { return strings.Compare(string(a.Key()), string(b.Key())) }) {
		check(named(o), o)
	}
	if c.mdns != mdnsOn {
		return out, nil
	}
	cards, err := p.ufw.LocalNetworks()
	if err != nil {
		return nil, fmt.Errorf("firewall: %w", err)
	}
	for _, name := range cards {
		if now.Works(linux.UFWOpening{Interface: name, Port: mdnsPort, Protocol: protocolUDP}) != "" {
			out = append(out, result("mDNS on "+name, "this network came later or its rule is gone. Make the change again", ""))
		}
	}
	return out, nil
}
