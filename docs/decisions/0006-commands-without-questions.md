---
id: ADR-0006
title: Agent programs run commands without a question only in a login that agents alone use
date: 2026-12-23
status: accepted
superseded_by: null
architecture_impact: none
---

[Previous decision](../design/setup-architecture.md) · [Documentation home](../README.md) · [Next decision](0007-health-check-reads-only.md)

# ADR-0006: Agent programs run commands without a question only in a login that agents alone use

## Context

The kit was designed to give Claude Code, Codex, Grok and `agy` a mode in which
they run commands without a question first, in every login that it sets up.
An agent alone in a login has nobody to ask, so there the mode is needed. In
the login of a person, the same mode lets an agent change or delete the files
of that person without a question. The kit cannot see who uses a login.

Writing no mode does not make a program ask. Claude Code since version 2.1.283,
`agy` since version 1.5.7 and Grok start by themselves in a mode that runs most
commands without a question. Codex can send its questions to an automatic
reviewer.

## Decision

The owner decided on 23 December 2026: agent programs run commands without a
question first only in a login that agents alone use. In the login of a person
the programs ask. The kit asks once at setup who uses the login. No answer, or a
run without a terminal, means a person. A machine that is already set up does
not change by itself.

So that the programs do ask, the kit stores the asking mode of each installed
program in the login of a person and shows it in the preview. It names a mode
that it did not write and leaves it as it is. The undo puts the old state back.

## Consequences

- A person can still choose another mode in the settings of a program, also one
  without questions. The kit keeps it.
- Codex in its asking mode changes files in the project folder without asking. It
  asks before it uses the network or other folders. The preview and the guide say
  so, and name the stricter way to start it.
- A program can drop the stored mode when it writes its file. The kit then says
  that the mode is not set, and does not claim that the program asks.
- The kit makes the settings folder of an installed program that never started,
  so that the first start already has the mode. The undo removes the folder only
  while it is empty.
- The makers change the default modes. The guide names the versions in which the
  modes were checked.
- A later change of the answer puts the earlier settings back. The journal of
  `agent-settings` records the answer and the settings together, so one undo
  takes both back.
- An unattended setup of a login for agents must name the answer, with
  `--login-used-by agents-only` or in the configuration file. Without it, the
  agents there stop at the first question.
- On a machine that was set up before, `wskit agent-settings status` says that
  the question is open. The settings of the agent programs stay as they are
  until somebody answers.
- The kit relies on the answer. It does not check who signs in.
- This narrows criterion AC-3 of `EPC-009`, which gave every login the modes
  without questions.

## Architecture impact

None.
