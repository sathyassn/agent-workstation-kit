// Package gitidentity implements the "git-identity" user-scope unit (EPC-014):
// the name and the address that Git writes into the commits of one account. It
// keeps them in a file of its own, ~/.gitconfig-wskit, and adds one marked block
// to ~/.gitconfig that includes this file.
//
// The unit reads and writes the files itself. Which name Git really uses can also
// depend on files that others include, so it asks Git that, and only that. On a
// Mac without the developer tools /usr/bin/git opens an installer window, so there
// it starts no Git.
package gitidentity
