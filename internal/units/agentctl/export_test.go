package agentctl

import "errors"

// Rule is the rule for sudo as the part writes it.
func Rule(agent string) ([]byte, error) {
	wanted, err := files(agent, "lab-ws-01")
	if err != nil {
		return nil, err
	}
	last := wanted[len(wanted)-1]
	if last.Path != rulePath {
		return nil, errors.New("the rule is not the last file")
	}
	return last.Data, nil
}
