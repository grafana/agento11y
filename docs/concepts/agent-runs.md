# Agent runs

An agent run is the work an agent does for one input: from its first model call to its final answer, with the tool calls between. All five SDKs can record a run as one OpenTelemetry `invoke_agent` span. Agent Observability uses the span to measure how long the agent takes to answer.

Without the span, the backend sees only the individual model calls and tool executions. Nothing tells it where a run starts and ends, so it cannot show agent latency. Model-call latency and conversation duration answer different questions: a conversation can include time a person spends reading or typing between runs.

## What Agent Observability does with the span

- It records the span's duration in the histogram `agento11y_agent_invocation_duration_seconds`, labeled with `gen_ai_agent_name`, and the same duration minus any [paused time](#paused-time) in `agento11y_agent_invocation_active_duration_seconds`. The backend writes the histogram to your stack's own Prometheus, next to `agento11y_generation_cost_usd_total`.
- It does not store the span as a generation. The span names no provider or model and carries no content, so it adds nothing to conversations, token counts, or cost.
- Nested runs, for example a sub-agent that a tool starts, each add a sample under their own agent name. Filter by the root agent to see end-to-end time.

The span sets `agento11y.record=true`, so Grafana Cloud forwards it to Agent Observability. Register a tracer provider before you create the client, as for the other SDK spans; without one the span is not recorded. Refer to [OpenTelemetry setup](./otel-setup.md#provider-setup).

With the experimental OTel generation export protocol (Go and Python), the run span uses the tracer provider of the generation spans (`Config.TracerProvider`, `tracer_provider` in Python), not the companion tracer. The generation spans are the export to Agent Observability in that mode, so the run reaches the same stack as its generations.

Agent Observability measures only the runs it receives, so a run span that sampling drops is missing from the histogram. If the run's tracer provider samples every span while your own provider uses a parent-based sampler, every span you start under the run is recorded too, because its parent is sampled. To keep your own sampling for those spans, start them from a context in which the run span is not the current span, and pass the run context only to the SDK's generation calls.

## Go

```go
ctx, run := client.StartAgentRun(ctx, agento11y.AgentRunStart{
    AgentName:      "support-agent",
    AgentVersion:   "1.4.0",
    ConversationID: conversationID,
})
defer run.End()

answer, err := agent.Answer(ctx, question) // model calls and tool executions use ctx
if err != nil {
    run.SetCallError(err)
    return err
}
```

## Python

```python
from agento11y import AgentRunStart

with client.start_agent_run(AgentRunStart(agent_name="support-agent", conversation_id=conversation_id)):
    answer = agent.answer(question)
```

An exception raised in the `with` block marks the run failed. Without the context manager, the run span is not current, so call `rec.end()` yourself and start the run's model calls with explicit identity.

## JS/TS

```typescript
const answer = await client.startAgentRun(
  { agentName: 'support-agent', conversationId },
  async () => agent.answer(question),
);
```

The callback form needs an OpenTelemetry context manager, such as the one `NodeTracerProvider.register()` installs, so the run stays active across `await`.

## Java

```java
String answer = client.withAgentRun(
        new AgentRunStart().setAgentName("support-agent").setConversationId(conversationId),
        run -> agent.answer(question));
```

With `startAgentRun`, open `run.makeCurrent()` in try-with-resources and close it before `run.end()`.

## .NET

```csharp
using (var run = client.StartAgentRun(new AgentRunStart { AgentName = "support-agent", ConversationId = conversationId }))
{
    answer = await agent.AnswerAsync(question);
}
```

Until `End` or `Dispose`, the run is `Activity.Current` and its identity is in `Agento11yContext`.

## Paused time

A run can stop and wait for a person, for example for a tool approval or for an answer to a question. That wait is not time the agent worked, so a long approval would make the run look slow. Record the total wait before you end the run:

| SDK | Call |
| --- | --- |
| Go | `run.SetPausedDuration(d)` with a `time.Duration` |
| Python | `rec.set_paused_duration(d)` with a `timedelta` or seconds |
| JS/TS | `run.setPausedDurationMs(ms)` |
| Java | `run.setPausedDuration(duration)` with a `java.time.Duration` |
| .NET | `run.SetPausedDuration(timeSpan)` |

The span keeps the run's real start and end, so traces show the whole run, and `agento11y_agent_invocation_duration_seconds` keeps the wall-clock time. The SDK adds `agento11y.agent_run.paused_duration` in seconds, and Agent Observability records the duration without it in `agento11y_agent_invocation_active_duration_seconds`: the time the agent worked. A later call replaces the earlier value. Zero or less records nothing.

A run that ends in another process than the one it started in, such as a durable chat turn, can be recorded at the end: pass the run's real start as `StartedAt` (`started_at`, `startedAt`), set the paused time, and end the run.

## Identity

Each start field is optional. A blank field is read from the context (for example `WithAgentName` or `with_agent_name`), then from the client configuration, like a generation. The conversation ID has no client default.

Inside the run, generations and tool executions are children of the run span. When they set no agent name, agent version, or conversation ID, they inherit the run's.

## Errors

Record a failed run with `SetCallError` (`set_call_error` in Python, `setCallError` in JS and Java). The span gets status `ERROR`, `error.type=agent_run_error`, and `error.category` from the same rules as generations, such as `timeout` or `rate_limit`. The error message is never recorded, because it can carry the user's input or the model's answer.

## Span reference

The span is an `INTERNAL` span named `invoke_agent {gen_ai.agent.name}`, or `invoke_agent` without an agent name. It starts when the run starts and ends when `End` is called.

| Attribute | Required | Meaning |
| --- | --- | --- |
| `gen_ai.operation.name` | yes | Always `invoke_agent`. |
| `agento11y.record` | yes | Always `true`. |
| `agento11y.sdk.name` | yes | The SDK that recorded the span, such as `sdk-go`. |
| `gen_ai.agent.name` | no | The agent. Without it, the backend uses the resource `service.name`. |
| `gen_ai.agent.version` | no | The agent version. |
| `gen_ai.conversation.id` | no | The conversation the run belongs to. |
| `agento11y.tag.<key>` | no | Client tags, and in Go also context tags. |
| `agento11y.agent_run.paused_duration` | no | Seconds the run waited for a person. Agent Observability leaves it out of the active duration. |
| `error.type`, `error.category` | when status is `ERROR` | `agent_run_error` and the error category. |

The span never carries `gen_ai.provider.name`, `gen_ai.request.model`, messages, token usage, or the conversation title. The shared [conformance cases](../../conformance/agent-runs/README.md) define the exact attributes for every SDK.
