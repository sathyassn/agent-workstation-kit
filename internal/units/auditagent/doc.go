// Package auditagent is the check of an account in which coding agents work
// (EPC-022, contract.UnitAuditAgent). It asks the parts shell, tools,
// agent-settings and mcp of the account how they are, with the questions of the
// health check, and says what is wrong.
//
// Its only file is a record of the last check that found everything in place. The
// record belongs to the account, so nobody may take it as a proof for a step of an
// administrator.
package auditagent
