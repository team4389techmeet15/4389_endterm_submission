// Package capflow is the capability-flow layer. It separates control flow from untrusted
// data, so text in a page, an email or a document can never choose what the agent does.
// The design follows "Defeating Prompt Injections by Design" (Debenedetti et al., 2025,
// arXiv:2503.18813). The interpreter, policies and prompts are written for this
// repository; no code from the paper's reference implementation is used.
//
// How it works:
//
//   - The privileged model (P-LLM) sees only the user's request and the tool signatures.
//     It writes a program in a small Python subset. It never sees a tool result.
//   - The interpreter (Interp) runs that program. Every value carries Caps: the set of
//     sources it was derived from and the set of readers allowed to see it. Caps flow
//     through every operation, and in strict mode through control flow too: a value made
//     inside a branch or loop also depends on the branch condition or loop iterable.
//   - The quarantined model (Q-LLM) is reached only through the builtin
//     query_ai_assistant. It has no tools and returns only an object of a class that the
//     program declared, decoded under a JSON schema. Its output inherits the Caps of its
//     input.
//   - A Policy runs before every tool call with the Caps of each argument and of the
//     control context. It allows, denies, or asks the user to confirm.
//
// The package is pure: it makes no network calls. Callers pass the two models as Model
// values, which the app layer binds to an endpoint (see internal/model/openai).
//
// Proposal (DA-84): this package is not yet wired into the turn engine (internal/turn).
package capflow
