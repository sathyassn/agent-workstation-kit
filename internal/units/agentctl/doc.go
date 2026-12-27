// Package agentctl is the administrator part "agentctl" on Ubuntu. It installs the
// program agentctl, with which people work in the account of the agents or watch it,
// and the rule for sudo that lets them. The rule gives nobody administrator rights,
// and the account of the agents gets no rule at all. Package managed makes the change
// and the undo from it.
package agentctl
