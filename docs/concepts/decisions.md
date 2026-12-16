# Decisions (experimental)

A decision model answers one or more structured questions about an input. The Go and Python SDKs record each decision call as one OpenTelemetry span plus low-cardinality metrics. Agent Observability shows decisions next to the conversation or trace they belong to, and also when there is no conversation.

Decisions are experimental. The span shape, the API, and the metric names can change in any release.

## Before you start

- **Backend requirement.** The Agent Observability backend must support decision spans before you send them. An older backend reports decision spans as rejected spans, and a rejected span can cause other spans in the same export to be dropped.
- **Experimental opt-in.** Set `AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=true`. In Go you can instead set `Config.EnableExperimentalFeatures` to `agento11y.BoolPtr(true)`. Decisions do not need the experimental OTel generation export protocol.
- **Providers.** The SDK does not create OpenTelemetry providers. Register a tracer provider and a meter provider before you create the client, and shut them down after the client. Refer to [OpenTelemetry setup](./otel-setup.md#provider-setup).

Without the opt-in, Go `StartDecision` returns a no-op recorder whose `Err()` wraps `ErrExperimentalFeatureDisabled`, and Python `start_decision` raises `ExperimentalFeatureDisabledError`.

## Answer types

| Type | Answer | Example |
| --- | --- | --- |
| `predicate` | `true` or `false`, with p(true) | "Should the agent act now?" |
| `choice` | One label from 2 to 255 declared options, with a probability per option | "now, later, or never" |
| `score` | A level on a declared scale of 2 to 255 levels, with an expected value | "Rate the answer from 1 to 5" |

A decision has 1 to 32 questions. Each question has a role:

- `primary` (default): the answer drives the decision. The first primary question is the headline answer. If no question is primary, the first question is the headline.
- `shadow`: asked for comparison only, for example a new question you evaluate before you rely on it.
- `auxiliary`: supporting evidence.

A question can be `optional` (it may have no answer without being an error, also when it is the primary question) and can name a `condition` under which it is asked. Use `subject` to ask the same question about several candidates; the pair `(key, subject)` must be unique.

## Go quick start

```go
ctx, rec := client.StartDecision(ctx, agento11y.DecisionStart{
    Name:          "agent.followup_gate",
    Version:       "v3",
    CorrelationID: work.ID,
    Provider:      "example-decider",
    Model:         "decider-1",
    Input:         prompt, // content
    Questions: []agento11y.DecisionQuestion{
        {Key: "verdict", Type: agento11y.DecisionChoice, Options: []string{"now", "later", "never"}},
        {Key: "act", Type: agento11y.DecisionPredicate, Role: agento11y.DecisionRoleShadow},
        {Key: "basis", Type: agento11y.DecisionPredicate, Role: agento11y.DecisionRoleAuxiliary,
            Optional: true, Condition: "context_present"},
    },
})
defer rec.End()

answer, err := decider.Decide(ctx, prompt)
if err != nil {
    rec.SetCallError(err)
    return err
}
rec.SetResult(agento11y.DecisionEnd{
    Results: []agento11y.DecisionResult{
        {Key: "verdict", Choice: answer.Verdict, Probability: &answer.VerdictP},
        {Key: "act", Bool: &answer.Act, Probability: &answer.ActP},
        {Key: "basis", Skipped: true, SkipReason: "condition_false"},
    },
    Outcome: answer.Verdict,
})
```

Set the field that matches the question type: `Bool` for a predicate, `Choice` for a choice, and `Level` (with an optional expected value in `Score`) for a score. `rec.ID()` returns the decision id; the SDK generates a UUIDv7 unless you set `ID`.

A runnable program is in [`examples/getting-started/go-decisions/`](../../examples/getting-started/go-decisions/).

## Python quick start

```python
from agento11y import DecisionEnd, DecisionQuestion, DecisionResult, DecisionStart

start = DecisionStart(
    name="agent.followup_gate",
    provider="example-decider",
    model="decider-1",
    correlation_id=work.id,
    input=prompt,  # content
    questions=[
        DecisionQuestion.choice("verdict", ["now", "later", "never"]),
        DecisionQuestion.predicate("act", role="shadow"),
        DecisionQuestion.predicate("basis", role="auxiliary", optional=True, condition="context_present"),
    ],
)
with client.start_decision(start) as rec:
    answer = decider.decide(prompt)
    rec.set_result(
        DecisionEnd(
            results=[
                DecisionResult.choice("verdict", answer.verdict, probability=answer.verdict_p),
                DecisionResult.predicate("act", answer.act, probability=answer.act_p),
                DecisionResult(key="basis", skipped=True, skip_reason="condition_false"),
            ],
            outcome=answer.verdict,
        )
    )
```

The context manager makes the decision span current, records an exception as the call error, and ends the span. Without the context manager, call `rec.end()` yourself. `DecisionQuestion.score("quality", 5)` declares the levels `"1"` to `"5"`.

## Scores

A score result has a zero-based `level` (the most likely level) and an optional `value` (the expected zero-based level index). `probability` is the probability of `level`.

```go
{Key: "quality", Level: new(3), Score: new(2.6), Probability: new(0.48)}
```

For the levels `1` to `5`, this result means "most likely 4, expected 3.6 on the 1-based scale".

## Fallback and policy answers

`DecisionEnd.AnsweredBy` (`answered_by` in Python) says what produced the final answers:

| Value | Meaning |
| --- | --- |
| `model` | The decision model answered. The default when a valid result exists. Needs at least one valid result. |
| `fallback` | Another model answered because the decision model failed or timed out. Needs at least one valid result. |
| `policy` | Application code decided without asking a model. Results are optional; the span can carry only `Outcome`. |
| `cache` | A cached answer was reused. Results are optional. |
| `none` | Nothing answered. The default when no valid result exists. The span status is `ERROR`. |

Call the fallback model with the context that `StartDecision` returns (or inside the Python `with` block), so its generation span is a child of the decision span. Set `ReasonCode`, for example `timeout_fallback`, and `ResponseModel` to the fallback model. A fallback, policy, or cache answer leaves the span status unset, even after `SetCallError`.

When a policy rule changes the model's answer, keep `answered_by=model`, record the model's results, set `Outcome` to the final decision, and set `ReasonCode` to the rule.

If nothing answered, the span gets status `ERROR` and an `error.type` from the call error: `timeout`, `canceled`, or the SDK error category such as `rate_limit` or `server_error`. The error message never becomes an attribute. `answered_by=none` without a call error, and `End` without a result or a call error, record `error.type=decision_incomplete`. These are failed decisions, not validation errors, so `Err()` returns nil (`rec.error` is `None` in Python).

## Linking later work and outcomes

Keep the decision id and span context with the work the decision starts. When the work starts, also in another trace, link it to the decision:

```go
ctx, span := tracer.Start(ctx, "agent.run",
    trace.WithLinks(agento11y.DecisionLink(decisionID, decisionSpanContext)))
```

```python
with tracer.start_as_current_span("agent.run", links=[decision_link(decision_id, decision_span_context)]):
    ...
```

When the outcome is known later, record it:

```go
err := client.RecordDecisionOutcome(ctx, agento11y.DecisionOutcome{
    DecisionID: decisionID, Name: "agent.followup_gate", Outcome: "acted",
    CorrelationID: work.ID, DecisionSpan: decisionSpanContext,
})
```

```python
error = client.record_decision_outcome(
    DecisionOutcome(decision_id=decision_id, name="agent.followup_gate", outcome="acted", decision_span=span_context)
)
```

The SDK records a zero-duration `decision_outcome {name}` span with a link to the decision span when the span context is valid. A decision can have several outcomes. `RecordDecisionOutcome` returns an error, and records nothing, only when the outcome is invalid or decisions are not enabled. Python returns the `DecisionValidationError` instead of raising it.

## Validation

Recording a decision never fails your request. When start input is invalid, the SDK drops the invalid part, still records the span with `error.type=decision_invalid`, and returns an error that wraps `ErrDecisionInvalid` from `Err()` (`DecisionValidationError` from `rec.error` in Python) after `End`. When a result is invalid, the SDK drops that result and returns the error. It also sets `error.type=decision_invalid` and status `ERROR` in two cases, and returns an error for both:

- Results were given, but no valid result for the primary question remains. An optional primary question may stay unanswered.
- `answered_by` is `model` or `fallback`, and no valid result remains. A successful decision span without results is not a complete decision record.

Limits:

- `Name`, `Outcome`, `ReasonCode`, `Condition`, and `SkipReason` match `^[a-z0-9][a-z0-9_.:-]*$`. `Name` has at most 128 characters; the others at most 64.
- Question keys match `^[a-z0-9][a-z0-9_.-]{0,63}$`. Labels have 1 to 64 characters.
- Probabilities are from 0 to 1. A distribution uses declared labels (`"true"` and `"false"` for predicates) and sums to 0.98 to 1.02.
- `Input` is cut to 64 KiB. If the questions or results JSON exceeds 32 KiB, the SDK drops prompts and reasoning and sets `agento11y.decision.truncated=true`. If the metadata alone is too large, the span gets `error.type=decision_too_large`.

## Content capture

A decision uses its own `ContentCapture` (`content_capture` in Python) first. When that is `default`, it uses the mode of the parent generation in the context (Python also reads `with_content_capture_mode(...)`), then the resolver and the client setting. Tool executions use the same order.

| Capture mode | Decision span |
| --- | --- |
| `full`, `no_tool_content` | Input, prompts, reasoning, refusal text, and the call error event are included. |
| `metadata_only` | Input, every prompt, every reasoning, the refusal text, and the call error event are dropped. A refused answer keeps `"refused": true` and `"refusal": ""`. |
| `full_with_metadata_spans` | Same as `metadata_only`, because decisions have no export other than the span. With the experimental OTel generation export protocol, this mode resolves to `full`, as it does for tool spans. |

Question keys, types, roles, subjects, option and level labels, values, probabilities, and distributions are **metadata**. They are sent in every mode, stored, and used as metric attributes. Never put user content or identifiers in labels or subjects.

## Metrics

| Instrument | Kind | Attributes |
| --- | --- | --- |
| `gen_ai.client.operation.duration` | histogram, `s` | `gen_ai.operation.name=decision`, provider, request model, agent name, `error.type`, `agento11y.decision.name`, `agento11y.decision.answered_by` |
| `gen_ai.client.token.usage` | histogram, `{token}` | The standard attributes and `gen_ai.token.type`. Recorded only when usage is set. |
| `agento11y.decision.answers` | counter, `{answer}` | `agento11y.decision.name`, `agento11y.decision.question.key`, `.question.type`, `.question.role`, `agento11y.decision.answer`, `agento11y.decision.answered_by` |
| `agento11y.decision.answer.probability` | histogram, `1` | The same without `agento11y.decision.answer` |
| `agento11y.decision.outcomes` | counter, `{outcome}` | `agento11y.decision.name`, `agento11y.decision.outcome`, `agento11y.decision.reason_code` |

Every decision metric, the decision span, and the outcome span also carry the client tags as `agento11y.tag.<key>` attributes. In Go, tags added to the context with `WithTag` or `WithTags` are included too, as for generations. Tags become metric attributes, so keep their values low-cardinality. The per-decision `Tags` field is sent only on the span, as `agento11y.decision.tags`, and is not a metric attribute.

`agento11y.decision.answer` is the choice label, `true` or `false`, or the score label. Skipped answers count as `_skipped`, refused answers as `_refused`, and labels outside the first 32 declared labels as `_other`. Subjects are never metric attributes.

With the default OTLP to Prometheus translation, these PromQL queries show the answer mix and the share of fallback answers:

```promql
sum by (agento11y_decision_answer) (
  rate(agento11y_decision_answers_total{agento11y_decision_name="agent.followup_gate", agento11y_decision_question_key="verdict"}[5m])
)

sum(rate(gen_ai_client_operation_duration_seconds_count{gen_ai_operation_name="decision", agento11y_decision_answered_by="fallback"}[5m]))
/
sum(rate(gen_ai_client_operation_duration_seconds_count{gen_ai_operation_name="decision"}[5m]))
```

## Emitting decision spans without the SDK

Any OpenTelemetry code can emit the same span. This example uses only `opentelemetry-api`:

```python
import json
import uuid

from opentelemetry import trace

tracer = trace.get_tracer("my-app")
questions = [{"key": "verdict", "type": "choice", "role": "primary", "options": ["now", "later", "never"]}]

with tracer.start_as_current_span(
    "decision decider-1",
    kind=trace.SpanKind.CLIENT,
    attributes={
        "gen_ai.operation.name": "decision",
        "agento11y.record": "true",
        "agento11y.decision.id": str(uuid.uuid4()),
        "agento11y.decision.name": "agent.followup_gate",
        "agento11y.decision.questions": json.dumps(questions, separators=(",", ":")),
        "gen_ai.provider.name": "example-decider",
        "gen_ai.request.model": "decider-1",
    },
) as span:
    results = [{"key": "verdict", "type": "choice", "value": "later", "probability": 0.71}]
    span.set_attribute("agento11y.decision.answered_by", "model")
    span.set_attribute("agento11y.decision.results", json.dumps(results, separators=(",", ":")))
```

`agento11y.record=true` on the span is required for Grafana Cloud to forward it to Agent Observability. Also set `agento11y.decision.id`: outcome spans and links refer to the decision by this id.

## Span reference

The decision span is a `CLIENT` span named `decision {gen_ai.request.model}`, or `decision {agento11y.decision.name}` when there is no model. It starts when the decision starts, including any fallback, and ends when the application has the final answers.

| Attribute | Required | Content | Meaning |
| --- | --- | --- | --- |
| `gen_ai.operation.name` | yes | no | Always `decision`. |
| `agento11y.record` | yes | no | Always `true`. |
| `agento11y.decision.id` | yes | no | 1 to 128 printable ASCII characters. The SDK generates a UUIDv7 when the caller sets none. |
| `agento11y.decision.name` | yes | no | Low-cardinality logical name. |
| `agento11y.decision.version` | no | no | Version of the decision definition. |
| `agento11y.decision.correlation_id` | no | no | Joins the decision to later work and outcomes. |
| `agento11y.decision.answered_by` | yes | no | `model`, `fallback`, `policy`, `cache`, or `none`. |
| `agento11y.decision.outcome` | no | no | Final application decision, when known at span end. |
| `agento11y.decision.reason_code` | no | no | Low-cardinality reason. |
| `agento11y.decision.questions` | yes | `prompt` | JSON array; [schema](../../schemas/decision-questions.v1.json). |
| `agento11y.decision.results` | yes, unless status is `ERROR` or `answered_by` is `policy` or `cache` | `reasoning`, `refusal` | JSON array; [schema](../../schemas/decision-results.v1.json). |
| `agento11y.decision.input` | no | yes | Input text, at most 64 KiB. |
| `agento11y.decision.truncated` | no | no | `true` when the SDK cut or dropped content. |
| `agento11y.decision.tags` | no | no | JSON object of up to 32 string pairs. |
| `gen_ai.provider.name` | yes | no | Decision provider. |
| `gen_ai.request.model`, `gen_ai.response.model`, `gen_ai.response.id` | no | no | For a fallback answer, `gen_ai.response.model` is the fallback model. |
| `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens` | no | no | Token usage. |
| `gen_ai.conversation.id`, `gen_ai.agent.name`, `gen_ai.agent.version` | no | no | Conversation and agent identity. |
| `error.type` | when status is `ERROR` | no | For example `timeout`, `decision_invalid`, `decision_incomplete`. |

Work started by a decision links to it with the link attributes `agento11y.link.type=decided_by` and `agento11y.decision.id`. The outcome span is an `INTERNAL` span named `decision_outcome {agento11y.decision.name}` with `agento11y.record=true`, `agento11y.decision.outcome_of` (the decision id), `agento11y.decision.name`, `agento11y.decision.outcome`, and optionally `agento11y.decision.reason_code`, `agento11y.decision.correlation_id`, and `agento11y.decision.outcome.value`. Its [schema](../../schemas/decision-outcome-attributes.v1.json) lists the attributes. It links to the decision span with `agento11y.link.type=outcome_of`.

The shared [conformance cases](../../conformance/decisions/README.md) define the exact JSON encoding and every validation rule. The Go and Python SDKs produce identical attribute strings for each case.
