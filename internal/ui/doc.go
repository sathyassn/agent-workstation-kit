// Package ui provides the terminal UI, plain text and JSON front ends over
// typed engine events.
//
// The terminal views are the plan view (RenderPlan), live progress
// (ProgressModel), hand-over cards (RenderHandover), root confirmations
// (ConfirmModel), secret prompts (SecretPrompt), the final report
// (RenderReport) and the status dashboard (RenderStatus). Views build text
// and never print. NewProgram runs a view with Bubble Tea's signal handler
// off; a cancel from a view reaches the engine once through a Canceller.
package ui
