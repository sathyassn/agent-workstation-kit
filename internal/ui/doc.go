// Package ui provides the rendering layer over typed engine events and
// contract results: output mode precedence, accessibility rules, and the JSON
// and plain front ends (SPC-001 "Output", ADR 0005 section 2b).
//
// Mode precedence:
//  1. --json: versioned JSON result on standard output; JSON-line events on
//     standard error; tool output only in the run log. Wins over WSKIT_PLAIN.
//  2. --plain or WSKIT_PLAIN=1: plain lines, no colour, animation or prompts.
//  3. Terminal UI only when both standard output and standard error are
//     terminals, TERM is not "dumb", and neither of the above is set.
//  4. Otherwise plain.
//
// Tool output (contract.EventOutput) never reaches standard output or standard
// error in JSON or plain mode.
package ui
