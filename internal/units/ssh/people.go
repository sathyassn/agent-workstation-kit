package ssh

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// macAccess is the group of macOS that says who may use Remote Login. Without the
// group everybody may.
const macAccess = "com.apple.access_ssh"

// adminGroups are the groups whose members are administrators.
func (p *part) adminGroups() []string {
	const both = "admin" // of a Mac, and of an older Ubuntu
	if p.o.OS == platform.Darwin {
		return []string{both}
	}
	return []string{"sudo", both}
}

// person is one account and its keys.
type person struct {
	name   string
	exists bool
	// place is where its keys belong, or empty when wskit cannot work it out.
	place string
	// keyed is a key that is a sure way in, and until its end if it has one.
	keyed bool
	until time.Time
	// perhaps says that something is there that could be a key.
	perhaps bool
	// shut says that Remote Login of a Mac does not let this account in now.
	shut bool
	// why are the reasons that a key does not count.
	why []string
}

func (p *part) person(ctx context.Context, name string, now reading) (person, error) {
	account, found, err := p.o.Accounts.Account(ctx, name)
	if err != nil {
		return person{}, fmt.Errorf("look for the account %s: %w", name, err)
	}
	out := person{name: name, exists: found, perhaps: now.keysElsewhere()}
	if !found {
		return out, nil
	}
	for _, pattern := range now.keyFiles() {
		file, ok := keyFile(pattern, account)
		if !ok {
			out.perhaps = true
			out.why = append(out.why, "the settings of the SSH server put keys into a place that wskit cannot work out ("+kwAuthorizedKeys+")")
			continue
		}
		if out.place == "" {
			out.place = file
		}
		if err := p.keysIn(file, account, now.keyRules(), &out); err != nil {
			return person{}, fmt.Errorf("look for the keys of %s: %w", name, err)
		}
	}
	return out, p.remoteLogin(ctx, &out)
}

// remoteLogin takes a key as no sure way in when Remote Login of this Mac has a list and
// who is not in it, or macOS does not say.
func (p *part) remoteLogin(ctx context.Context, who *person) error {
	if p.o.OS != platform.Darwin {
		return nil
	}
	_, list, err := p.o.Accounts.Group(ctx, macAccess)
	if err != nil {
		return fmt.Errorf("look who may use Remote Login: %w", err)
	}
	if !list {
		return nil
	}
	in, known, err := p.o.Accounts.InGroup(ctx, macAccess, who.name)
	switch {
	case err != nil:
		return fmt.Errorf("look who may use Remote Login: %w", err)
	case in:
		return nil
	}
	const where = "System Settings > General > Sharing > Remote Login"
	if known {
		who.shut = true
		who.why = append(who.why, "this Mac does not let "+who.name+" use Remote Login. Add the account in "+where)
	} else {
		who.why = append(who.why, "macOS does not say whether "+who.name+" may use Remote Login. Look at the list in "+where)
	}
	if who.keyed {
		who.keyed, who.until, who.place = false, time.Time{}, "" // the key itself is good
	}
	return nil
}

// keysIn adds what one key file has to who.
func (p *part) keysIn(file string, account contract.AccountEntry, rules keyRules, who *person) error {
	bad, there, err := refused(p.o.Host, file, account)
	if err != nil || !there {
		return err
	}
	if bad != "" {
		who.perhaps, who.why = true, append(who.why, bad)
		return nil
	}
	text, err := p.o.Host.Text(file)
	if err != nil {
		return err //nolint:wrapcheck // it names the file
	}
	number := 0
	for line := range strings.Lines(text) {
		number++
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		who.perhaps = true
		until, why := keyLine(line, time.Now(), rules)
		switch {
		case why != "":
			who.why = append(who.why, fmt.Sprintf("line %d of %s %s", number, file, why))
		case !who.keyed || until.IsZero() || (!who.until.IsZero() && until.After(who.until)):
			who.keyed, who.until = true, until
		}
	}
	return nil
}

// people blocks a change after which nobody could come in, or after which an
// administrator loses the way in that they have now. on says that the SSH server is on
// now.
func (p *part) people(ctx context.Context, c config, now reading, on bool, w *managed.Want) error {
	var without []person
	for _, name := range c.users {
		who, err := p.person(ctx, name, now)
		if err != nil {
			return err
		}
		switch {
		case !who.exists:
			w.Blocked = append(w.Blocked, "There is no account "+name+". An administrator makes it in the settings of the system, as docs/accounts.md says, or you name the accounts that may come in with "+string(KeyAllowUsers))
		case !who.keyed:
			without = append(without, who)
		case !who.until.IsZero():
			w.Notes = append(w.Notes, "The key of "+name+" ends on "+who.until.Format(time.DateOnly)+". After that "+name+" no longer comes in over SSH")
		}
	}
	if len(without) == len(c.users) {
		places, reasons := []string{}, []string{}
		for _, who := range without {
			if who.place != "" {
				places = append(places, who.place)
			}
			reasons = append(reasons, who.why...)
		}
		reason := "No account could come in, because none has a key"
		if len(reasons) > 0 {
			reason += " that is sure to work: " + strings.Join(reasons, "; ")
		}
		if len(places) > 0 {
			reason += ". Put the public key of your other device into " + strings.Join(places, " or ")
		}
		w.Blocked = append(w.Blocked, reason)
		return nil
	}
	if on {
		lose, err := p.administrators(ctx, c, now, w)
		if err != nil {
			return err
		}
		without = slices.DeleteFunc(without, func(who person) bool { return slices.Contains(lose, who.name) })
	}
	for _, who := range without {
		if len(who.why) > 0 {
			w.Notes = append(w.Notes, who.name+" has no key that is sure to work: "+strings.Join(who.why, "; "))
			continue
		}
		w.Notes = append(w.Notes, who.name+" cannot come in without a key: "+who.place+" has none")
	}
	return nil
}

// groups are all groups of an account, as the system itself puts them together.
func (p *part) groups(ctx context.Context) groupsOf {
	return func(name string) ([]string, bool) {
		res, err := p.o.Host.RunTool(ctx, idProgram, "-Gn", name)
		if err != nil || res.ExitCode != 0 {
			return nil, false
		}
		groups := strings.Fields(res.Stdout)
		return groups, len(groups) > 0
	}
}

// administratorNames are the person who runs this and the members of the groups of the
// administrators, also those whose main group it is. A group of a Mac can hold another
// group, and its members are administrators too, so the system answers for each account. unclear are those that it
// gives no clear answer for. They count, because they can be administrators.
func (p *part) administratorNames(ctx context.Context) (names, unclear []string, err error) {
	if p.o.Person != "" {
		names = append(names, p.o.Person)
	}
	for _, name := range p.adminGroups() {
		group, _, err := p.o.Accounts.Group(ctx, name)
		if err != nil {
			return nil, nil, fmt.Errorf("look for the administrators: %w", err)
		}
		names = append(names, slices.Sorted(slices.Values(group.Members))...)
	}
	// The list of a group leaves out those whose main group it is, such as a second
	// administrator of Ubuntu made with the group sudo, so each account is asked too.
	all, err := p.o.Accounts.Names(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("look for the administrators: %w", err)
	}
	for _, name := range all {
		// A Mac has many accounts of its own programs, all named with "_". On Ubuntu each
		// account is asked, so that the preview can name a system account in the group.
		if (p.o.OS == platform.Darwin && p.service(ctx, name) != "") || slices.Contains(names, name) {
			continue
		}
		for _, group := range p.adminGroups() {
			in, known, err := p.o.Accounts.InGroup(ctx, group, name)
			switch {
			case err != nil:
				return nil, nil, fmt.Errorf("look for the administrators: %w", err)
			case in:
				names = append(names, name)
			case !known:
				names, unclear = append(names, name), append(unclear, name)
			}
		}
	}
	return names, unclear, nil
}

// service says why an account is one that the system made for one of its own programs,
// or is empty. On a Mac its name begins with "_". On Ubuntu a name says nothing, so it is
// an account below the numbers of people whose shell is nologin or false. Such an account
// can still use SSH with a key for SFTP or forwarding. An account that cannot be read
// counts as a person, so that no administrator is left out.
func (p *part) service(ctx context.Context, name string) string {
	if p.o.OS == platform.Darwin {
		if strings.HasPrefix(name, "_") {
			return "its name begins with _, as the accounts of macOS's own programs do"
		}
		return ""
	}
	account, found, err := p.o.Accounts.Account(ctx, name)
	if err != nil || !found || account.UID == 0 || account.UID >= firstPersonUID {
		return ""
	}
	if !slices.Contains([]string{"/usr/sbin/nologin", "/sbin/nologin", "/bin/false", "/usr/bin/false"}, account.Shell) {
		return ""
	}
	return fmt.Sprintf("it looks like an account of the system: number %d, below %d, and the shell %s", account.UID, firstPersonUID, account.Shell)
}

// firstPersonUID is the first number that Ubuntu gives to the account of a person
// (FIRST_UID in /etc/adduser.conf).
const firstPersonUID = 1000

// administrators blocks a change that takes the way in over SSH from one of them. It
// returns the names that it blocked for.
func (p *part) administrators(ctx context.Context, c config, now reading, w *managed.Want) (lose []string, err error) {
	names, unclear, err := p.administratorNames(ctx)
	if err != nil {
		return nil, err
	}
	before, written, err := p.allowedNow()
	if err != nil {
		return nil, err
	}
	var seen []string
	for _, name := range names {
		if slices.Contains(seen, name) || name == c.agent {
			continue
		}
		seen = append(seen, name)
		if why := p.service(ctx, name); why != "" {
			w.Notes = append(w.Notes, name+" is in a group of the administrators and is not counted, because "+why+
				". If somebody uses it over SSH for SFTP or forwarding, that ends. To keep it, add "+name+" to "+string(KeyAllowUsers))
			continue
		}
		if written && !slices.Contains(before, name) { // the file of the kit keeps them out already
			continue
		}
		who, err := p.person(ctx, name, now)
		if err != nil {
			return nil, err
		}
		listed := slices.Contains(c.users, name)
		is := " is an administrator"
		if slices.Contains(unclear, name) {
			is = " may be an administrator (macOS gives no clear answer)"
		}
		// For somebody who stays named, only a sure key counts. For the others, anything
		// that could be a key is something to lose.
		switch {
		case !who.exists || who.shut || (listed && who.keyed): // shut has no way in to lose
		case name == rootAccount:
			if who.perhaps {
				w.Notes = append(w.Notes, "root comes in over SSH with a key now, and no longer does after this")
			}
		case !listed && who.perhaps:
			w.Blocked = append(w.Blocked, name+is+", has a key and could no longer come in over SSH. Add "+name+" to "+string(KeyAllowUsers)+", or take the keys away first")
			lose = append(lose, name)
		case written: // passwords are off already, so there is nothing to lose
		case listed || name == p.o.Person:
			reason := name + is + " without a key"
			if len(who.why) > 0 {
				reason += " that is sure to work (" + strings.Join(who.why, "; ") + ")"
			}
			reason += " and could no longer come in over SSH, because passwords end"
			if who.place != "" {
				reason += ". Put a public key into " + who.place + map[bool]string{true: "", false: ", and add " + name + " to " + string(KeyAllowUsers)}[listed] + " first"
			}
			w.Blocked = append(w.Blocked, reason)
			lose = append(lose, name)
		default:
			w.Notes = append(w.Notes, name+is+" without a key and not in "+string(KeyAllowUsers)+". A password no longer gets this account in over SSH")
		}
	}
	return lose, nil
}

// allowedNow are the accounts in the file of the kit from an earlier apply.
func (p *part) allowedNow() (names []string, written bool, err error) {
	own := p.folder + ownFile
	if _, written, err = p.o.Host.File(own); err != nil || !written {
		return nil, false, err //nolint:wrapcheck // it names the file
	}
	text, err := p.o.Host.Text(own)
	if err != nil {
		return nil, false, err //nolint:wrapcheck // it names the file
	}
	for line := range strings.Lines(text) {
		if words := strings.Fields(line); len(words) > 1 && strings.EqualFold(words[0], kwAllowUsers) {
			names = append(names, words[1:]...)
		}
	}
	return names, true, nil
}
