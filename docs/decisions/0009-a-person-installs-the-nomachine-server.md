---
id: ADR-0009
title: A person installs the NoMachine server
date: 2026-12-24
status: accepted
superseded_by: null
architecture_impact: none
---

[Previous decision](0008-mac-search-through-the-privacy-list.md) · [Documentation home](../README.md) · [Network and remote access](0002-network-and-remote-access.md)

# ADR-0009: A person installs the NoMachine server

This changes the line "Desktop" of [decision 0002](0002-network-and-remote-access.md).
Everything else there stays.

## Context

The earlier decision names NoMachine Enterprise Desktop and leaves open who gets it.
On 24 December 2026 the pages of the maker said:

- Also the Personal Edition needs a subscription for connections from other devices:
  "Once installed, the software needs to be activated with a subscription before it can
  accept remote connections." There is a trial of 14 days.
- The files have only an MD5 checksum. The kit installs nothing without a strong
  checksum or a signature.
- We found no clear answer to whether a company may use the Personal Edition. The
  licence terms of the maker decide that.

## Decision

- The kit buys, downloads and activates nothing of NoMachine. A person chooses the
  edition, accepts its licence and installs it.
- The part `remote-desktop` finds the server, needs the active firewall, opens the
  server only on the private network, shows how it is, and can undo that.
- Without a server the part ends as "not set up": not as an error and not as done.

## Consequences

- The kit is not tied to one edition. It needs the program `/etc/NX/nxserver`, the two
  files in `/usr/NX/etc` and the service `nxserver.service`.
- The tests use a stand-in for the server. A real connection is tried on the first
  machine that has a licensed one. Until then that is a known limit.
- Each organisation pays for its own subscriptions and renews them.

## Architecture impact

None. [Remote desktop](../remote-desktop.md) describes the part.
