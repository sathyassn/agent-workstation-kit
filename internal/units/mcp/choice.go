package mcp

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Options of the part. Add and Remove come from `wskit mcp add` and `remove`, and
// not from a file.
const (
	ConfigKeyServers             contract.ConfigKey = "mcp.servers"
	ConfigKeyAllowChatConnectors contract.ConfigKey = "mcp.allow_chat_connectors"
	ConfigKeyAdd                 contract.ConfigKey = "mcp.add"
	ConfigKeyRemove              contract.ConfigKey = "mcp.remove"
)

// Keys are the options that a file can name.
func Keys() []contract.ConfigKey {
	return []contract.ConfigKey{ConfigKeyServers, ConfigKeyAllowChatConnectors}
}

// choice is what a person chose. The record keeps it for later commands.
type choice struct {
	Servers []string `toml:"servers"`
	// AllowChatConnectors is nil when nobody chose. Then it depends on who uses the
	// login.
	AllowChatConnectors *bool `toml:"allow_chat_connectors"`
}

func (c choice) render() []byte {
	quoted := make([]string, len(c.Servers))
	for i, id := range c.Servers {
		quoted[i] = strconv.Quote(id)
	}
	text := "# Written by wskit mcp. To change the servers, use `wskit mcp add`, `wskit mcp remove` or --config.\n" +
		"servers = [" + strings.Join(quoted, ", ") + "]\n"
	if c.AllowChatConnectors != nil {
		text += "allow_chat_connectors = " + strconv.FormatBool(*c.AllowChatConnectors) + "\n"
	}
	return []byte(text)
}

// readChoice reads the record. An error names only the file and the line.
func readChoice(path string, data []byte) (c choice, err error) {
	if _, err := toml.Decode(string(data), &c); err != nil {
		var at toml.ParseError
		if errors.As(err, &at) && at.Position.Line > 0 {
			return c, fmt.Errorf("%w: %s, line %d has an error", ErrInvalidConfig, path, at.Position.Line)
		}
		return c, fmt.Errorf("%w: %s has an error", ErrInvalidConfig, path)
	}
	return c, nil
}

// CheckOptions says what is wrong with options, before anything is looked at.
func CheckOptions(cat *Catalog, values map[contract.ConfigKey]string) error {
	_, err := chooseFrom(cat, choice{}, values)
	return err
}

// chooseFrom applies options to the choice of the last apply. Options from a file
// replace it, and add and remove change it.
func chooseFrom(cat *Catalog, last choice, values map[contract.ConfigKey]string) (choice, error) {
	c := choice{Servers: slices.Clone(last.Servers), AllowChatConnectors: last.AllowChatConnectors}
	servers, named := values[ConfigKeyServers]
	allow, switched := values[ConfigKeyAllowChatConnectors]
	if named || switched {
		c = choice{}
	}
	if switched {
		on, err := strconv.ParseBool(strings.TrimSpace(allow))
		if err != nil {
			return c, fmt.Errorf("%w: %s must be true or false", ErrInvalidConfig, ConfigKeyAllowChatConnectors)
		}
		c.AllowChatConnectors = &on
	}
	for _, id := range strings.Split(servers, ",") {
		if id = strings.TrimSpace(id); id != "" {
			c.Servers = append(c.Servers, id)
		}
	}
	if id, ok := values[ConfigKeyAdd]; ok {
		c.Servers = append(c.Servers, id)
	}
	if id, ok := values[ConfigKeyRemove]; ok {
		if _, known := cat.Lookup(id); !known {
			return c, unknownServer(cat, id)
		}
		c.Servers = slices.DeleteFunc(c.Servers, func(s string) bool { return s == id })
	}
	slices.Sort(c.Servers)
	c.Servers = slices.Compact(c.Servers)
	for _, id := range c.Servers {
		server, known := cat.Lookup(id)
		if !known {
			return c, unknownServer(cat, id)
		}
		if server.Kind == KindChatConnector && (c.AllowChatConnectors == nil || !*c.AllowChatConnectors) {
			return c, fmt.Errorf("%w: %q needs %s = true", ErrChatConnectorDisabled, id, ConfigKeyAllowChatConnectors)
		}
	}
	return c, nil
}

func unknownServer(cat *Catalog, id string) error {
	return fmt.Errorf("%w: %q. The list has %s", ErrUnknownServer, id, strings.Join(cat.Names(), ", "))
}
