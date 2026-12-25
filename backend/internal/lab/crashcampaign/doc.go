// Package crashcampaign is the adversarial recovery campaign of Execution OS
// V2 (card CRASH, #211). It implements the seeded crash and transport matrix of
// the qualification runbook against a small, real, file-backed effect ledger:
// a fenced lease owner, intents, write-ahead sends, receipts, a drain barrier
// and a release selector, each driven by a separate OS process that is killed
// at a named boundary (before and after each transaction, send, acknowledgement,
// release, journal sync, switch and resume).
//
// After every schedule the recovery procedure runs and an independent checker
// traces every accepted effect to proof (a receipt matching an external
// delivery) or to an explicit hold, and flags a double owner, a stale write, a
// duplicate effect, a lost receipt or a receipt without proof. The checker
// itself is qualified by deliberately seeded defects that it must detect.
//
// Each schedule runs in a fresh disposable directory (the image is reset per
// seed). A breached schedule is minimized, retained as JSON in a caller-chosen
// directory, and blocks promotion in the verdict.
//
// The campaign is test support only: nothing in the daemon imports it and it
// never touches live services, credentials or ~/.ao.
package crashcampaign
