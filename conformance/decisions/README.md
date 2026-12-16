# Decision span cases

Experimental. `cases.json` defines the decision span and decision outcome span contract for the Go and Python SDKs and for tools that read these spans.
The JSON Schemas for the JSON attributes are in [`schemas/`](../../schemas/).
The public reference is [`docs/concepts/decisions.md`](../../docs/concepts/decisions.md).
No case needs network access.

Both SDK suites compare every attribute string with this file byte for byte.
So the Go and Python SDKs emit identical strings for every case, and this file is the cross-language check.

`generate_cases.py` writes `cases.json`. The expectations in it are written by hand; the script only applies the canonical JSON rules. Regenerate with `python3 conformance/decisions/generate_cases.py conformance/decisions/cases.json`.

## Schema (version 1)

- `cases`: independent calls. A case with `start` is one decision; a case with `outcome` is one `RecordDecisionOutcome` call.
- `id`, `description`: test name and purpose.
- `gate`: experimental opt-in state; defaults to `true`.
- `capture_mode`: SDK content capture mode; defaults to `no_tool_content`.
- `start`: snake-case `DecisionStart` fields. `questions` uses the wire field names of `agento11y.decision.questions`, but `role` may be absent. Timestamps are RFC 3339.
- `call_error`: optional error set with `SetCallError` before the result. `timeout` means `context.DeadlineExceeded` (Go) or `TimeoutError` (Python). `canceled` means `context.Canceled` or `asyncio.CancelledError`. Any other value is a plain error with that message.
- `end`: optional `DecisionEnd` fields, set with `SetResult`. `results` uses the wire field names of `agento11y.decision.results` without `type`; the SDK takes `type` from the question. A boolean `value` is a predicate answer, a string is a choice label, and a number is a score expected value. An absent `end` means `End` without `SetResult`.
- `outcome`: snake-case `DecisionOutcome` fields. `decision_span` holds hex `trace_id` and `span_id`.
- `expect.error`: the recorder error after `End`, or the `RecordDecisionOutcome` result. `decision_invalid` is `ErrDecisionInvalid` (Go) or `DecisionValidationError` (Python). `experimental_disabled` is `ErrExperimentalFeatureDisabled` (Go) or a raised `ExperimentalFeatureDisabledError` (Python).
- `expect.input_schema_valid`: whether the case input passes the JSON Schemas: `start.questions`, and `end.results` with each `type` taken from the question with the same `key` and `subject`; or, for an outcome case, the outcome span attributes built from `outcome`. `duplicate_key_subject_invalid` is schema-valid because JSON Schema cannot express the `(key, subject)` uniqueness rule.
- `expect.complete`: whether the emitted span is a complete decision record. A span is complete when it has every required attribute of the wire contract, and it has `agento11y.decision.results` unless its status is `ERROR` or `agento11y.decision.answered_by` is `policy` or `cache`. Every case whose span is not complete, or has `error.type` `decision_invalid` or `decision_too_large`, expects the `decision_invalid` error; `generate_cases.py` checks this.
- `expect.span`: the one finished span, or `null` when no span is recorded. `attributes` is the exact attribute map, except `agento11y.sdk.name` (`sdk-go` or `sdk-python`), which every SDK span also carries. Boolean and integer attributes keep their OTel types. `{uuidv7}` stands for a generated lowercase UUIDv7. `links` lists each link with its span context and attributes.
- `expect.metrics.duration`: attributes that the `gen_ai.client.operation.duration` point must contain. Other identity attributes may also be present.
- `expect.metrics.answers`, `answer_probability`, `outcomes`: when present, the exact set of points of `agento11y.decision.answers` (with sum `value`), `agento11y.decision.answer.probability` (with `count`), and `agento11y.decision.outcomes` (with sum `value`). An empty list means no point.

A string value may be written as `{"$repeat": "x", "count": 3, "prefix": "a"}`, which means `"axxx"`. Expand it before use; it keeps large cases readable.

## Canonical JSON

`agento11y.decision.questions`, `agento11y.decision.results`, and `agento11y.decision.tags` are compact JSON (no spaces) with these rules:

- Question field order: `key, subject, type, role, options, levels, threshold, optional, condition, prompt`.
- Result field order: `key, subject, type, value, level, probability, distribution, skipped, skip_reason, refused, refusal, reasoning`.
- Empty fields are omitted. `role` is always written; it defaults to `primary`. `refusal` is written as `""` when `refused` is true under `metadata_only`.
- Distribution keys follow declared label order: options, levels, or `true` then `false`.
- Tag keys are sorted.
- Numbers use the shortest round-trip form of Go `encoding/json`: integers without a fraction (`2`, not `2.0`), and exponent form only below `1e-6` or from `1e21`, with a one-digit exponent where possible (`1e-7`).
- Strings are UTF-8. `<`, `>`, and `&` are not escaped. U+2028 and U+2029 are escaped as ` ` and ` `.

## Validation rules

The SDKs never throw from validation. They drop the invalid part, record what is still valid, and report `decision_invalid`.

| Item | Rule | When broken |
| --- | --- | --- |
| `id` | 1 to 128 characters from `!` to `~`. Empty means generate a UUIDv7. | Generated id; error. |
| `name` | 1 to 128 characters, `^[a-z0-9][a-z0-9_.:-]*$`. | Attribute omitted; error. |
| `provider` | Not blank. | Attribute omitted; error. |
| Questions | 1 to 32. Unique `(key, subject)`. Key `^[a-z0-9][a-z0-9_.-]{0,63}$`. Subject 1 to 128 characters. | Question dropped; error. |
| Labels | Choice `options` and score `levels`: 2 to 255 unique labels of 1 to 64 characters. No `options` on other types, no `levels` on other types. | Question dropped; error. |
| `threshold` | Predicates only, 0 to 1. | Question dropped; error. |
| `condition`, `outcome`, `reason_code`, `skip_reason` | 1 to 64 characters, `^[a-z0-9][a-z0-9_.:-]*$`. | Field dropped; error. |
| Tags | Keys and values trimmed, blank keys dropped, at most 32. | Extra tags dropped; error. |
| Results | Must match a valid question; one per `(key, subject)`. Predicate `value` is a boolean, choice `value` a declared option, score `level` an index into `levels` and `value` from 0 to the last index. `probability` and distribution values 0 to 1, distribution keys declared labels, sum from 0.98 to 1.02. Skipped and refused results carry no answer fields. | Result dropped; error. `error.type=decision_invalid` only if results were given and no valid result for the primary question remains, unless that question is `optional`. |

Any start error sets `error.type=decision_invalid` and status `ERROR`.

`answered_by` defaults to `model` when at least one valid result remains, and to `none` otherwise.
`model` and `fallback` need at least one valid result. Without one the SDK sets `error.type=decision_invalid`, status `ERROR`, and returns `decision_invalid`.
`policy` and `cache` may have no results; the span then carries only the outcome, if any.
Status is `ERROR` when `answered_by` is `none`.
`error.type` then comes from the call error (`timeout`, `canceled`, or the error classifier), or is `decision_incomplete` when no call error was set.
A call error followed by a fallback, policy, or cache answer leaves the status unset and sets no `error.type`.

## Size limits

- `agento11y.decision.input` is cut to 65536 UTF-8 bytes on a character boundary.
- `questions` and `results` must each fit in 32768 bytes. If one does not fit, the SDK drops every `prompt` (questions) or every `reasoning` and `refusal` text (results) from that attribute and sets `agento11y.decision.truncated=true`.
- If questions still do not fit, the SDK omits both `questions` and `results`. If only results do not fit, it omits `results`. Either way it sets `error.type=decision_too_large`, status `ERROR`, and returns `decision_invalid`.

## Content capture

`metadata_only` drops `input`, every `prompt`, every `reasoning`, and the `refusal` text.
`full_with_metadata_spans` does the same on the gRPC and HTTP generation-export protocols, because decisions have no export other than the span.
With the experimental OTel generation-export protocol, `full_with_metadata_spans` resolves to `full`, as it does for tool spans.
Labels, subjects, values, probabilities, and distributions are metadata in every mode.

## Metrics

| Instrument | Attributes |
| --- | --- |
| `agento11y.decision.answers` | `agento11y.decision.name`, `agento11y.decision.question.key`, `agento11y.decision.question.type`, `agento11y.decision.question.role`, `agento11y.decision.answer`, `agento11y.decision.answered_by` |
| `agento11y.decision.answer.probability` | The same without `agento11y.decision.answer`. Recorded only for results with `probability`. |
| `agento11y.decision.outcomes` | `agento11y.decision.name`, `agento11y.decision.outcome`, `agento11y.decision.reason_code` (empty when unset) |

`agento11y.decision.answer` is the choice label, `true` or `false`, or the score label at `level`.
Skipped results count as `_skipped` and refused results as `_refused`.
A label outside the first 32 declared labels counts as `_other`.
Subjects are never metric attributes.
`outcomes` counts the decision span when it has `agento11y.decision.outcome`, and every outcome span.
