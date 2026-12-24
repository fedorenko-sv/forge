// Package domain holds the shared contracts of the Forge pipeline: tasks,
// stage inputs/outputs, structured-output schemas, QA verdicts, approvals.
//
// RULES FOR THIS PACKAGE (frozen; changes require architect sign-off):
//
//  1. No IO imports. This package must not import net/http, database/sql,
//     pgx, go-rod, go.temporal.io/* — types only plus stdlib (time, errors,
//     fmt, sort). This keeps Temporal workflow code deterministic-friendly.
//
//  2. Everything that crosses a Temporal activity boundary is a plain
//     JSON-serializable struct from this package. Binary payloads (screenshots,
//     HTML bundles, logs) NEVER travel through Temporal payloads or history —
//     they live in the run workspace on disk (volume keyed by execution id)
//     and are referenced by FileRef. See docs/architecture-review.md, B1.
//
//  3. Payload budget: one activity input or output must stay under
//     PayloadBudgetSoft (target) and must never exceed PayloadBudgetHard.
//     A unit test enforces this for all sample contracts.
//
//  4. Every structured LLM output type implements Validator. Schema checking
//     is OURS (Go types + Validate), never the LLM provider's.
package domain

// Payload size budgets for activity inputs/outputs (serialized JSON).
// Temporal defaults: 2 MiB per payload, 4 MiB per gRPC message, 50 MiB history.
// We stay an order of magnitude below that on purpose.
const (
	PayloadBudgetSoft = 64 * 1024
	PayloadBudgetHard = 256 * 1024
)

// Validator is implemented by every structured-output schema type.
type Validator interface {
	Validate() error
}
