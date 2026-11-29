// Package integrity holds actions whose input trips a deterministic lens of
// rules, with a model judge that stays advisory until its recorded evaluation
// passes.
//
// The lens proves what is present in an action's input: hidden or invisible
// text, secret-like strings, links that carry opaque payloads, tool calls
// outside the declared tools, schema and contract conformance, grounded claims,
// record completeness and the request hash. A proven violation escalates and a
// signal holds the action at propose and wait. The judge is asked the questions
// the lens cannot settle. Its answer sets no ceiling until the recorded
// evaluation shows the configured model passing its threshold, and it never
// overrules a proven violation. When no judge model is available the lens
// decides alone and the verdict says so.
package integrity
