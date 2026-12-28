// Package accounts is the administrator part "accounts". It checks the account of the
// agents and those of the people, the two groups that may use the agent account with exactly
// their members, the home folders, and on Ubuntu the rule for polkit. It makes and changes
// none of them: an administrator sets them up by hand, and its provider refuses every write.
// It gives nobody administrator rights and sets no password.
package accounts
