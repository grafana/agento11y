"""openai-agents handler lifecycle and conversation-mapping tests."""

from __future__ import annotations

import asyncio
import json
from datetime import timedelta
from types import SimpleNamespace
from unittest.mock import Mock
from uuid import uuid4

import pytest
from agento11y import Client, ClientConfig, ContentCaptureMode, GenerationExportConfig, with_content_capture_mode
from agento11y.models import ExportGenerationResult, ExportGenerationsResponse
from agento11y_openai_agents import (
    Agento11yAsyncOpenAIAgentsHandler,
    Agento11yOpenAIAgentsHandler,
    Agento11yOpenAIAgentsRunHooks,
    create_agento11y_openai_agents_handler,
    with_agento11y_openai_agents_hooks,
)
from agents import (
    Agent,
    Model,
    ModelResponse,
    ModelSettings,
    OpenAIChatCompletionsModel,
    RunConfig,
    RunHooks,
    Runner,
    Usage,
)
from agents.run_context import AgentHookContext, RunContextWrapper
from agents.tool_context import ToolContext
from openai import AsyncOpenAI
from openai.types.chat import ChatCompletionChunk
from openai.types.responses import (
    Response,
    ResponseCompletedEvent,
    ResponseOutputMessage,
    ResponseOutputText,
    ResponseTextDeltaEvent,
)
from opentelemetry.sdk.metrics import MeterProvider
from opentelemetry.sdk.metrics.export import InMemoryMetricReader
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter


class _CapturingExporter:
    def __init__(self) -> None:
        self.requests = []

    def export_generations(self, request):
        self.requests.append(request)
        return ExportGenerationsResponse(
            results=[
                ExportGenerationResult(generation_id=generation.id, accepted=True) for generation in request.generations
            ]
        )

    def shutdown(self) -> None:
        return


def _new_client(exporter: _CapturingExporter, tracer=None) -> Client:
    return Client(
        ClientConfig(
            tracer=tracer,
            generation_export=GenerationExportConfig(batch_size=10, flush_interval=timedelta(seconds=60)),
            generation_exporter=exporter,
        )
    )


def _agent_hook_context(context: RunContextWrapper) -> AgentHookContext:
    hook_context = AgentHookContext(context=context.context, usage=context.usage)
    context._share_tool_state_with(hook_context)
    return hook_context


def test_agento11y_openai_agents_sync_lifecycle_sets_framework_metadata() -> None:
    exporter = _CapturingExporter()
    client = _new_client(exporter)

    try:
        run_id = uuid4()
        parent_run_id = uuid4()
        handler = Agento11yOpenAIAgentsHandler(client=client, provider_resolver="auto")

        handler.on_chat_model_start(
            {"name": "ChatModel"},
            [[{"type": "human", "content": "hello"}]],
            run_id=run_id,
            parent_run_id=parent_run_id,
            tags=["prod"],
            invocation_params={"model": "gpt-5", "retry_attempt": 2, "session_id": "session-invocation"},
            metadata={
                "conversation_id": "framework-conversation-42",
                "thread_id": "framework-thread-42",
                "event_id": "framework-event-42",
            },
        )
        handler.on_llm_end(
            {
                "generations": [[{"text": "world"}]],
                "llm_output": {
                    "model_name": "gpt-5",
                    "finish_reason": "stop",
                },
            },
            run_id=run_id,
        )

        client.flush()
        generation = exporter.requests[0].generations[0]
        assert generation.tags["agento11y.framework.name"] == "openai-agents"
        assert generation.tags["agento11y.framework.source"] == "handler"
        assert generation.tags["agento11y.framework.language"] == "python"
        assert generation.conversation_id == "framework-conversation-42"
        assert generation.metadata["agento11y.framework.run_id"] == str(run_id)
        assert generation.metadata["agento11y.framework.parent_run_id"] == str(parent_run_id)
        assert generation.metadata["agento11y.framework.thread_id"] == "framework-thread-42"
        assert generation.metadata["agento11y.framework.event_id"] == "framework-event-42"
        assert generation.metadata["agento11y.framework.run_type"] == "chat"
        assert generation.metadata["agento11y.framework.retry_attempt"] == 2
        assert generation.output[0].parts[0].text == "world"
    finally:
        client.shutdown()


def test_agento11y_openai_agents_keeps_thread_metadata_when_ids_are_split_across_payloads() -> None:
    exporter = _CapturingExporter()
    client = _new_client(exporter)

    try:
        run_id = uuid4()
        handler = Agento11yOpenAIAgentsHandler(client=client, provider_resolver="auto")

        handler.on_chat_model_start(
            {"name": "ChatModel"},
            [[{"type": "human", "content": "hello"}]],
            run_id=run_id,
            invocation_params={"model": "gpt-5"},
            metadata={
                "conversation_id": "framework-conversation-split-42",
                "event_id": "framework-event-split-42",
            },
            thread_id="framework-thread-split-42",
        )
        handler.on_llm_end(
            {
                "generations": [[{"text": "world"}]],
                "llm_output": {"model_name": "gpt-5"},
            },
            run_id=run_id,
        )

        client.flush()
        generation = exporter.requests[0].generations[0]
        assert generation.conversation_id == "framework-conversation-split-42"
        assert generation.metadata["agento11y.framework.thread_id"] == "framework-thread-split-42"
        assert generation.metadata["agento11y.framework.event_id"] == "framework-event-split-42"
    finally:
        client.shutdown()


def test_agento11y_openai_agents_fallback_conversation_is_deterministic() -> None:
    exporter = _CapturingExporter()
    client = _new_client(exporter)

    try:
        run_id = uuid4()
        handler = Agento11yOpenAIAgentsHandler(client=client)

        handler.on_llm_start(
            {"kwargs": {"model": "gpt-5"}},
            ["hello"],
            run_id=run_id,
            invocation_params={"model": "gpt-5"},
        )
        handler.on_llm_end({"generations": [[{"text": "ok"}]], "llm_output": {"model_name": "gpt-5"}}, run_id=run_id)

        client.flush()
        generation = exporter.requests[0].generations[0]
        assert generation.conversation_id == f"agento11y:framework:openai-agents:{run_id}"
    finally:
        client.shutdown()


def test_agento11y_openai_agents_stream_mode_uses_chunks_when_output_missing() -> None:
    exporter = _CapturingExporter()
    client = _new_client(exporter)

    try:
        run_id = uuid4()
        handler = Agento11yOpenAIAgentsHandler(client=client)

        handler.on_llm_start(
            {"kwargs": {"model": "claude-sonnet-4-5"}},
            ["stream this"],
            run_id=run_id,
            invocation_params={"stream": True, "model": "claude-sonnet-4-5"},
        )
        handler.on_llm_new_token("hello", run_id=run_id)
        handler.on_llm_new_token(" world", run_id=run_id)
        handler.on_llm_end({"llm_output": {"model_name": "claude-sonnet-4-5"}}, run_id=run_id)

        client.flush()
        generation = exporter.requests[0].generations[0]
        assert generation.mode.value == "STREAM"
        assert generation.model.provider == "anthropic"
        assert generation.output[0].parts[0].text == "hello world"
    finally:
        client.shutdown()


def test_agento11y_openai_agents_generation_span_tracks_active_parent_span_and_export_lineage() -> None:
    exporter = _CapturingExporter()
    span_exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    tracer = provider.get_tracer("agento11y-framework-test")
    client = _new_client(exporter, tracer=tracer)

    try:
        run_id = uuid4()
        with tracer.start_as_current_span("framework.request"):
            handler = Agento11yOpenAIAgentsHandler(client=client, provider_resolver="auto")
            handler.on_chat_model_start(
                {"name": "ChatModel"},
                [[{"type": "human", "content": "hello"}]],
                run_id=run_id,
                parent_run_id=uuid4(),
                invocation_params={"model": "gpt-5"},
                metadata={
                    "conversation_id": "framework-conversation-lineage-42",
                    "thread_id": "framework-thread-lineage-42",
                },
            )
            handler.on_llm_end(
                {"generations": [[{"text": "world"}]], "llm_output": {"model_name": "gpt-5", "finish_reason": "stop"}},
                run_id=run_id,
            )

        client.flush()
        generation = exporter.requests[0].generations[0]
        spans = span_exporter.get_finished_spans()
        parent_span = next(span for span in spans if span.name == "framework.request")
        generation_span = next(span for span in spans if span.attributes.get("gen_ai.operation.name") == "generateText")

        assert generation_span.parent is not None
        assert generation_span.parent.span_id == parent_span.context.span_id
        assert generation_span.context.trace_id == parent_span.context.trace_id
        assert generation.trace_id == generation_span.context.trace_id.to_bytes(16, "big").hex()
        assert generation.span_id == generation_span.context.span_id.to_bytes(8, "big").hex()
    finally:
        client.shutdown()
        provider.shutdown()


def test_agento11y_openai_agents_normalizes_extra_metadata() -> None:
    exporter = _CapturingExporter()
    client = _new_client(exporter)

    try:
        run_id = uuid4()
        handler = Agento11yOpenAIAgentsHandler(
            client=client,
            extra_metadata={
                "timestamp": "2026-02-20T00:00:00Z",
                "list": ["a", {"nested": True}, object()],
                "callable": lambda: "skip",
            },
        )

        handler.on_llm_start(
            {"kwargs": {"model": "gpt-5"}},
            ["hello"],
            run_id=run_id,
            invocation_params={"model": "gpt-5"},
        )
        handler.on_llm_end({"generations": [[{"text": "ok"}]], "llm_output": {"model_name": "gpt-5"}}, run_id=run_id)

        client.flush()
        generation = exporter.requests[0].generations[0]
        assert generation.metadata["timestamp"] == "2026-02-20T00:00:00Z"
        assert generation.metadata["list"] == ["a", {"nested": True}]
        assert "callable" not in generation.metadata
    finally:
        client.shutdown()


def test_agento11y_openai_agents_async_handler_records_generation() -> None:
    exporter = _CapturingExporter()
    client = _new_client(exporter)

    async def _run() -> None:
        run_id = uuid4()
        handler = Agento11yAsyncOpenAIAgentsHandler(client=client)
        await handler.on_llm_start({}, ["hello"], run_id=run_id, invocation_params={"model": "gpt-5"})
        await handler.on_llm_end({"generations": [[{"text": "world"}]]}, run_id=run_id)

    try:
        asyncio.run(_run())
        client.flush()
        generation = exporter.requests[0].generations[0]
        assert generation.tags["agento11y.framework.name"] == "openai-agents"
        assert generation.model.provider == "openai"
    finally:
        client.shutdown()


def test_agento11y_openai_agents_hook_helpers_append_handler() -> None:
    exporter = _CapturingExporter()
    client = _new_client(exporter)

    class _ExistingHooks:
        def __init__(self) -> None:
            self.started = 0
            self.ended = 0

        async def on_agent_start(self, _context, _agent) -> None:
            self.started += 1

        async def on_agent_end(self, _context, _agent, _output) -> None:
            self.ended += 1

    class _Context:
        def __init__(self) -> None:
            self.context = {"conversation_id": "helper-conversation-42", "thread_id": "helper-thread-42"}
            self.tool_input = {"arg": "value"}

    class _Agent:
        name = "helper-agent"
        model = "gpt-5"

    try:
        created = create_agento11y_openai_agents_handler(client=client)
        assert isinstance(created, Agento11yOpenAIAgentsHandler)

        existing = _ExistingHooks()
        run_options = with_agento11y_openai_agents_hooks(
            {"hooks": existing, "max_turns": 3},
            client=client,
            agent_name="openai-agent-helper",
        )

        assert run_options["max_turns"] == 3
        hooks = run_options["hooks"]
        assert isinstance(hooks, Agento11yOpenAIAgentsRunHooks)
        run_hooks_origin = getattr(RunHooks, "__origin__", None)
        assert run_hooks_origin is not None
        assert isinstance(hooks, run_hooks_origin)

        async def _run() -> None:
            context = _Context()
            agent = _Agent()
            await hooks.on_agent_start(context, agent)
            await hooks.on_llm_start(context, agent, None, [{"role": "user", "content": "hello"}])
            await hooks.on_llm_end(
                context,
                agent,
                {
                    "output": [{"role": "assistant", "content": "world"}],
                    "usage": {"input_tokens": 2, "output_tokens": 1, "total_tokens": 3},
                },
            )
            await hooks.on_agent_end(context, agent, {"content": "world"})

        asyncio.run(_run())
        client.flush()
        generation = exporter.requests[0].generations[0]
        assert generation.conversation_id == "helper-conversation-42"
        assert generation.metadata["agento11y.framework.thread_id"] == "helper-thread-42"
        assert existing.started == 1
        assert existing.ended == 1

        with pytest.raises(TypeError):
            with_agento11y_openai_agents_hooks({"hooks": [existing]}, client=client)
    finally:
        client.shutdown()


@pytest.mark.parametrize("payload", [None, {"conversation_id": "shared-conversation"}])
def test_distinct_callback_wrappers_share_lineage_and_keep_runs_separate(payload) -> None:
    exporter = _CapturingExporter()
    span_exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    client = _new_client(exporter, tracer=provider.get_tracer("wrapper-lineage-test"))
    hooks = with_agento11y_openai_agents_hooks(None, client=client)["hooks"]
    agent = SimpleNamespace(name="support", model="gpt-4o-mini")
    tool = SimpleNamespace(name="lookup_order")
    # Independent Runner.run calls may reuse the same application context.
    contexts = [RunContextWrapper(context=payload), RunContextWrapper(context=payload)]

    async def run() -> None:
        for context in contexts:
            await hooks.on_agent_start(_agent_hook_context(context), agent)
            await hooks.on_llm_start(context, agent, None, [{"role": "user", "content": "Order status?"}])
        for index, context in enumerate(contexts):
            await hooks.on_llm_end(
                context,
                agent,
                {"output": [{"content": "Shipped."}], "usage": {"input_tokens": 2, "output_tokens": 1}},
            )
            tool_context = ToolContext.from_agent_context(
                context,
                tool_name="lookup_order",
                tool_call_id=f"call-{index}",
                tool_arguments="{}",
            )
            await hooks.on_tool_start(tool_context, agent, tool)
            await hooks.on_tool_end(tool_context, agent, tool, "Shipped.")
            await hooks.on_agent_end(_agent_hook_context(context), agent, "Shipped.")

    try:
        asyncio.run(run())
        client.flush()
        generations = [generation for request in exporter.requests for generation in request.generations]
        spans = span_exporter.get_finished_spans()
        agent_spans = [span for span in spans if span.attributes.get("agento11y.framework.run_type") == "agent"]
        tool_spans = [span for span in spans if span.attributes.get("gen_ai.operation.name") == "execute_tool"]
        assert len(generations) == len(agent_spans) == len(tool_spans) == 2
        parent_ids = []
        for generation, agent_span in zip(generations, agent_spans, strict=True):
            parent_id = agent_span.attributes["agento11y.framework.run_id"]
            assert generation.metadata["agento11y.framework.parent_run_id"] == parent_id
            parent_ids.append(parent_id)
        assert parent_ids[0] != parent_ids[1]
        assert not hooks._agent_run_stacks
        assert not hooks._llm_run_stacks
        assert not hooks._tool_run_stacks
        assert not hooks._agent_runs_by_usage
        assert not hooks._tool_runs_by_usage
    finally:
        client.shutdown()
        provider.shutdown()


@pytest.mark.parametrize("end_order", [(0, 1), (1, 0)])
@pytest.mark.parametrize("active_llm", [False, True])
def test_overlapping_calls_of_same_tool_close_with_their_own_results(end_order, active_llm) -> None:
    exporter = _CapturingExporter()
    span_exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    client = _new_client(exporter, tracer=provider.get_tracer("overlapping-tools-test"))
    handler = Mock(wraps=Agento11yOpenAIAgentsHandler(client=client))
    hooks = Agento11yOpenAIAgentsRunHooks(agento11y_handler=handler)
    context = RunContextWrapper(context=None)
    agent = SimpleNamespace(name="support", model="gpt-4o-mini")
    tool = SimpleNamespace(name="lookup_order")
    tool_contexts = [
        ToolContext.from_agent_context(context, tool_call_id=f"call-{index}", tool_name=tool.name, tool_arguments="{}")
        for index in range(2)
    ]
    for index, tool_context in enumerate(tool_contexts):
        tool_context.tool_input = {"order": index}

    async def run() -> None:
        await hooks.on_agent_start(_agent_hook_context(context), agent)
        if active_llm:
            await hooks.on_llm_start(context, agent, None, [])
        for tool_context in tool_contexts:
            await hooks.on_tool_start(tool_context, agent, tool)
        for index in end_order:
            await hooks.on_tool_end(tool_contexts[index], agent, tool, f"result-{index}")
        if active_llm:
            await hooks.on_llm_end(context, agent, {"output": [{"content": "Done."}]})
        await hooks.on_agent_end(_agent_hook_context(context), agent, "Done.")

    try:
        with with_content_capture_mode(ContentCaptureMode.FULL):
            asyncio.run(run())
        starts = handler.on_tool_start.call_args_list
        assert starts[0].kwargs["run_id"] != starts[1].kwargs["run_id"]
        parent = handler.on_chat_model_start.call_args if active_llm else handler.on_chain_start.call_args
        assert all(start.kwargs["parent_run_id"] == parent.kwargs["run_id"] for start in starts)
        for end, index in zip(handler.on_tool_end.call_args_list, end_order, strict=True):
            assert end.kwargs["run_id"] == starts[index].kwargs["run_id"]
            assert end.args == (f"result-{index}",)
        tool_spans = [
            span
            for span in span_exporter.get_finished_spans()
            if span.attributes.get("gen_ai.operation.name") == "execute_tool"
        ]
        assert len(tool_spans) == 2
        assert {
            json.loads(span.attributes["gen_ai.tool.call.arguments"])["order"]: json.loads(
                span.attributes["gen_ai.tool.call.result"]
            )
            for span in tool_spans
        } == {0: "result-0", 1: "result-1"}
        assert not hooks._agent_run_stacks
        assert not hooks._llm_run_stacks
        assert not hooks._tool_run_stacks
    finally:
        client.shutdown()
        provider.shutdown()


@pytest.mark.parametrize("end_order", [(0, 1), (1, 0)])
def test_overlapping_nested_agents_sharing_usage_close_their_own_spans(end_order) -> None:
    exporter = _CapturingExporter()
    span_exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    client = _new_client(exporter, tracer=provider.get_tracer("overlapping-agents-test"))
    handler = Mock(wraps=Agento11yOpenAIAgentsHandler(client=client))
    hooks = Agento11yOpenAIAgentsRunHooks(agento11y_handler=handler)
    parent = SimpleNamespace(name="parent", model="gpt-4o-mini")
    # Agent tools share Usage with the outer run, even across distinct wrappers.
    context = RunContextWrapper(context=None)
    agents = [SimpleNamespace(name=f"child-{index}", model="gpt-4o-mini") for index in range(2)]
    contexts = [RunContextWrapper(context=None, usage=context.usage) for _ in agents]

    async def run() -> None:
        await hooks.on_agent_start(_agent_hook_context(context), parent)
        for child_context, agent in zip(contexts, agents, strict=True):
            await hooks.on_agent_start(_agent_hook_context(child_context), agent)
        # Both children are active when the first LLM callback arrives.
        for index in end_order:
            await hooks.on_llm_start(contexts[index], agents[index], None, [])
            await hooks.on_llm_end(contexts[index], agents[index], {"output": [{"content": f"result-{index}"}]})
            await hooks.on_agent_end(_agent_hook_context(contexts[index]), agents[index], f"result-{index}")
        await hooks.on_llm_start(context, parent, None, [])
        await hooks.on_llm_end(context, parent, {"output": [{"content": "Done."}]})
        await hooks.on_agent_end(_agent_hook_context(context), parent, "Done.")

    try:
        asyncio.run(run())
        client.flush()
        starts = {call.kwargs["run_name"]: call.kwargs["run_id"] for call in handler.on_chain_start.call_args_list}
        for end, index in zip(handler.on_chain_end.call_args_list[:2], end_order, strict=True):
            assert end.kwargs["run_id"] == starts[f"child-{index}"]
            assert end.args == ({"output": f"result-{index}"},)
        assert handler.on_chain_end.call_args.kwargs["run_id"] == starts["parent"]
        generations = [generation for request in exporter.requests for generation in request.generations]
        assert len(generations) == 3
        for generation, name in zip(generations, [f"child-{index}" for index in end_order] + ["parent"], strict=True):
            assert generation.metadata["agento11y.framework.parent_run_id"] == str(starts[name])
        agent_spans = [
            span
            for span in span_exporter.get_finished_spans()
            if span.attributes.get("agento11y.framework.run_type") == "agent"
        ]
        assert {span.attributes["agento11y.framework.run_id"] for span in agent_spans} == {
            str(run_id) for run_id in starts.values()
        }
        assert not hooks._agent_run_stacks
        assert not hooks._llm_run_stacks
    finally:
        client.shutdown()
        provider.shutdown()


@pytest.mark.parametrize("end_order", [(0, 1), (1, 0)])
@pytest.mark.parametrize("parent_tool", [False, True])
def test_parallel_runs_of_same_agent_tool_keep_their_own_lineage(end_order, parent_tool) -> None:
    exporter = _CapturingExporter()
    span_exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    client = _new_client(exporter, tracer=provider.get_tracer("parallel-agent-tools-test"))
    handler = Mock(wraps=Agento11yOpenAIAgentsHandler(client=client))
    hooks = Agento11yOpenAIAgentsRunHooks(agento11y_handler=handler)
    parent = SimpleNamespace(name="parent", model="gpt-4o-mini")
    agent = SimpleNamespace(name="child", model="gpt-4o-mini")
    tool = SimpleNamespace(name="child_tool", _is_agent_tool=True, _agent_instance=agent)
    inner_tool = SimpleNamespace(name="lookup")
    context = RunContextWrapper(context=None)
    tool_contexts = [
        ToolContext.from_agent_context(context, tool_call_id=f"call-{index}", tool_name=tool.name, tool_arguments="{}")
        for index in range(2)
    ]
    # Agent.as_tool copies these fields into a fresh wrapper for each nested run.
    # Usage is shared, but tool state is separate from the parent and sibling.
    contexts = [
        ToolContext(
            context=tool_context.context,
            usage=tool_context.usage,
            tool_call_id=tool_context.tool_call_id,
            tool_name=tool_context.tool_name,
            tool_arguments=tool_context.tool_arguments,
        )
        for tool_context in tool_contexts
    ]
    inner_contexts = [
        ToolContext.from_agent_context(child, tool_call_id="lookup", tool_name=inner_tool.name, tool_arguments="{}")
        for child in contexts
    ]

    async def run() -> None:
        await hooks.on_agent_start(_agent_hook_context(context), parent)
        if parent_tool:
            for tool_context in tool_contexts:
                await hooks.on_tool_start(tool_context, parent, tool)
        for child in contexts:
            await hooks.on_agent_start(_agent_hook_context(child), agent)
        # Both LLM calls overlap, and tool call IDs may repeat across nested runs.
        for child, inner_context in zip(contexts, inner_contexts, strict=True):
            await hooks.on_llm_start(child, agent, None, [])
            await hooks.on_tool_start(inner_context, agent, inner_tool)
        for index in end_order:
            await hooks.on_tool_end(inner_contexts[index], agent, inner_tool, f"lookup-{index}")
            await hooks.on_llm_end(contexts[index], agent, {"output": [{"content": f"result-{index}"}]})
            # A later LLM callback must still find this run after its sibling ends.
            await hooks.on_llm_start(contexts[index], agent, None, [])
            await hooks.on_llm_end(contexts[index], agent, {"output": [{"content": f"followup-{index}"}]})
            await hooks.on_agent_end(_agent_hook_context(contexts[index]), agent, f"result-{index}")
            if parent_tool:
                await hooks.on_tool_end(tool_contexts[index], parent, tool, f"result-{index}")
        await hooks.on_agent_end(_agent_hook_context(context), parent, "Done.")

    try:
        asyncio.run(run())
        client.flush()
        starts = handler.on_chain_start.call_args_list
        parent_id = starts[0].kwargs["run_id"]
        child_ids = [start.kwargs["run_id"] for start in starts[1:]]
        assert len(set(child_ids)) == 2
        tool_starts = handler.on_tool_start.call_args_list
        expected_parents = [start.kwargs["run_id"] for start in tool_starts[:2]] if parent_tool else [parent_id] * 2
        for start, expected_parent in zip(starts[1:], expected_parents, strict=True):
            assert start.kwargs["parent_run_id"] == expected_parent
        for end, index in zip(handler.on_chain_end.call_args_list[:2], end_order, strict=True):
            assert end.kwargs["run_id"] == child_ids[index]
            assert end.args == ({"output": f"result-{index}"},)
        llm_starts = handler.on_chat_model_start.call_args_list
        assert [start.kwargs["parent_run_id"] for start in llm_starts[:2]] == child_ids
        inner_starts = tool_starts[2:] if parent_tool else tool_starts
        for start, llm_start in zip(inner_starts, llm_starts[:2], strict=True):
            assert start.kwargs["parent_run_id"] == llm_start.kwargs["run_id"]
        inner_ends = [end for end in handler.on_tool_end.call_args_list if end.args[0].startswith("lookup-")]
        for end, index in zip(inner_ends, end_order, strict=True):
            assert end.kwargs["run_id"] == inner_starts[index].kwargs["run_id"]
        generations = [generation for request in exporter.requests for generation in request.generations]
        assert len(generations) == 4
        spans = {
            span.attributes["agento11y.framework.run_id"]: span
            for span in span_exporter.get_finished_spans()
            if "agento11y.framework.run_id" in span.attributes
        }
        assert len(spans) == 7  # Three agent spans and four LLM spans all closed.
        for index in range(2):
            child_span = spans[str(child_ids[index])]
            assert child_span.attributes["agento11y.framework.parent_run_id"] == str(expected_parents[index])
            for prefix in ("result", "followup"):
                generation = next(g for g in generations if g.output[0].parts[0].text == f"{prefix}-{index}")
                assert generation.metadata["agento11y.framework.parent_run_id"] == str(child_ids[index])
                llm_span = spans[generation.metadata["agento11y.framework.run_id"]]
                assert llm_span.attributes["agento11y.framework.parent_run_id"] == str(child_ids[index])
        assert not hooks._agent_run_stacks
        assert not hooks._llm_run_stacks
        assert not hooks._tool_run_stacks
        assert not hooks._agent_runs_by_usage
        assert not hooks._tool_runs_by_usage
    finally:
        client.shutdown()
        provider.shutdown()


@pytest.mark.parametrize("start_second_tool_early", [False, True])
def test_sibling_agent_tools_keep_their_parents_when_inner_tools_overlap(start_second_tool_early) -> None:
    handler = Mock()
    hooks = Agento11yOpenAIAgentsRunHooks(agento11y_handler=handler)
    context = RunContextWrapper(context=None)
    parent = SimpleNamespace(name="parent")
    agents = [SimpleNamespace(name=f"child-{index}") for index in range(2)]
    tools = [
        SimpleNamespace(name=f"child_tool_{index}", _is_agent_tool=True, _agent_instance=agent)
        for index, agent in enumerate(agents)
    ]
    tool_contexts = [
        ToolContext.from_agent_context(context, tool_call_id=f"call-{index}", tool_name=tool.name, tool_arguments="{}")
        for index, tool in enumerate(tools)
    ]
    contexts = [RunContextWrapper(context=None, usage=context.usage) for _ in agents]
    first, second = (1, 0) if start_second_tool_early else (0, 1)
    inner_tool = SimpleNamespace(name="lookup")
    inner_context = ToolContext.from_agent_context(
        contexts[first], tool_call_id="lookup", tool_name=inner_tool.name, tool_arguments="{}"
    )

    async def run() -> None:
        await hooks.on_agent_start(_agent_hook_context(context), parent)
        await hooks.on_tool_start(tool_contexts[0], parent, tools[0])
        if start_second_tool_early:
            await hooks.on_tool_start(tool_contexts[1], parent, tools[1])
        await hooks.on_agent_start(_agent_hook_context(contexts[first]), agents[first])
        await hooks.on_tool_start(inner_context, agents[first], inner_tool)
        if not start_second_tool_early:
            await hooks.on_tool_start(tool_contexts[1], parent, tools[1])
        # The sibling starts while its cousin's ordinary tool is still active.
        await hooks.on_agent_start(_agent_hook_context(contexts[second]), agents[second])
        await hooks.on_tool_end(inner_context, agents[first], inner_tool, "Found.")
        for index in (first, second):
            await hooks.on_agent_end(_agent_hook_context(contexts[index]), agents[index], "Done.")
            await hooks.on_tool_end(tool_contexts[index], parent, tools[index], "Done.")
        await hooks.on_agent_end(_agent_hook_context(context), parent, "Done.")

    asyncio.run(run())
    tool_starts = {call.kwargs["run_name"]: call.kwargs["run_id"] for call in handler.on_tool_start.call_args_list}
    agent_starts = {call.kwargs["run_name"]: call for call in handler.on_chain_start.call_args_list}
    for index in range(2):
        assert agent_starts[f"child-{index}"].kwargs["parent_run_id"] == tool_starts[f"child_tool_{index}"]
    inner_start = next(call for call in handler.on_tool_start.call_args_list if call.kwargs["run_name"] == "lookup")
    assert inner_start.kwargs["parent_run_id"] == agent_starts[f"child-{first}"].kwargs["run_id"]
    assert not hooks._agent_run_stacks
    assert not hooks._llm_run_stacks
    assert not hooks._tool_run_stacks
    assert not hooks._agent_runs_by_usage
    assert not hooks._tool_runs_by_usage


@pytest.mark.parametrize("tool_metadata", ["legacy", "marker_only", "instance_only", "ended"])
def test_nested_agent_falls_back_when_no_agent_tool_is_claimable(tool_metadata) -> None:
    handler = Mock()
    hooks = Agento11yOpenAIAgentsRunHooks(agento11y_handler=handler)
    context = RunContextWrapper(context=None)
    child_context = RunContextWrapper(context=None, usage=context.usage)
    parent = SimpleNamespace(name="parent")
    child = SimpleNamespace(name="child")
    tool = SimpleNamespace(name="child_tool")
    if tool_metadata in ("marker_only", "ended"):
        tool._is_agent_tool = True
    if tool_metadata in ("instance_only", "ended"):
        tool._agent_instance = child

    async def run() -> None:
        await hooks.on_agent_start(_agent_hook_context(context), parent)
        await hooks.on_tool_start(context, parent, tool)
        if tool_metadata == "ended":
            await hooks.on_tool_end(context, parent, tool, "Done.")
        assert not hooks._tool_runs_by_usage
        await hooks.on_agent_start(_agent_hook_context(child_context), child)
        await hooks.on_agent_end(_agent_hook_context(child_context), child, "Done.")
        if tool_metadata != "ended":
            await hooks.on_tool_end(context, parent, tool, "Done.")
        # Unmatched end callbacks must also be harmless.
        await hooks.on_tool_end(context, parent, tool, "Done.")
        await hooks.on_agent_end(_agent_hook_context(context), parent, "Done.")

    asyncio.run(run())
    starts = handler.on_chain_start.call_args_list
    assert starts[1].kwargs["parent_run_id"] == starts[0].kwargs["run_id"]
    assert not hooks._agent_run_stacks
    assert not hooks._tool_run_stacks
    assert not hooks._agent_runs_by_usage
    assert not hooks._tool_runs_by_usage


@pytest.mark.parametrize("shared_usage", [False, True])
def test_callbacks_without_tool_state_keep_legacy_correlation(shared_usage) -> None:
    handler = Mock()
    hooks = Agento11yOpenAIAgentsRunHooks(agento11y_handler=handler)
    context = SimpleNamespace(context=None)
    end_context = context
    if shared_usage:
        context.usage = object()
        end_context = SimpleNamespace(context=None, usage=context.usage)
    agent = SimpleNamespace(name="agent", model="gpt-4o-mini")
    tool = SimpleNamespace(name="lookup")

    async def run() -> None:
        await hooks.on_agent_start(context, agent)
        await hooks.on_llm_start(context, agent, None, [])
        await hooks.on_llm_end(end_context, agent, {"output": [{"content": "Done."}]})
        await hooks.on_tool_start(context, agent, tool)
        await hooks.on_tool_end(end_context, agent, tool, "Done.")
        await hooks.on_agent_end(end_context, agent, "Done.")

    asyncio.run(run())
    agent_id = handler.on_chain_start.call_args.kwargs["run_id"]
    assert handler.on_chain_end.call_args.kwargs["run_id"] == agent_id
    assert handler.on_chat_model_start.call_args.kwargs["parent_run_id"] == agent_id
    assert handler.on_llm_end.call_args.kwargs["run_id"] == handler.on_chat_model_start.call_args.kwargs["run_id"]
    assert handler.on_tool_start.call_args.kwargs["parent_run_id"] == agent_id
    assert handler.on_tool_end.call_args.kwargs["run_id"] == handler.on_tool_start.call_args.kwargs["run_id"]
    assert not hooks._agent_run_stacks
    assert not hooks._llm_run_stacks
    assert not hooks._tool_run_stacks
    assert not hooks._agent_runs_by_usage
    assert not hooks._tool_runs_by_usage


def test_agento11y_openai_agents_handler_explicitly_has_no_embedding_lifecycle() -> None:
    exporter = _CapturingExporter()
    client = _new_client(exporter)
    try:
        handler = Agento11yOpenAIAgentsHandler(client=client)
        assert not hasattr(handler, "on_embedding_start")
        assert not hasattr(handler, "on_embedding_end")
        assert not hasattr(handler, "on_embedding_error")
    finally:
        client.shutdown()


def test_tool_calls_and_results_map_to_parts_and_tool_spans_carry_call_ids() -> None:
    from agents.items import ModelResponse
    from agents.usage import Usage
    from openai.types.responses import ResponseFunctionToolCall, ResponseOutputMessage, ResponseOutputText

    exporter = _CapturingExporter()
    span_exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    client = _new_client(exporter, tracer=provider.get_tracer("tool-calls-test"))
    hooks = Agento11yOpenAIAgentsRunHooks(agento11y_handler=Agento11yOpenAIAgentsHandler(client=client))
    context = RunContextWrapper(context=None)
    agent = SimpleNamespace(name="weather", model="gpt-4o-mini")
    tools = [SimpleNamespace(name="get_weather"), SimpleNamespace(name="get_time")]
    calls = [
        ResponseFunctionToolCall(
            type="function_call", id=f"fc_{i}", call_id=f"call_{i}", name=tool.name, arguments='{"city":"Paris"}'
        )
        for i, tool in enumerate(tools)
    ]
    user = {"role": "user", "content": "Weather and time in Paris?"}
    first = ModelResponse(output=list(calls), usage=Usage(), response_id="resp_1")
    final_message = ResponseOutputMessage(
        type="message",
        id="msg_1",
        role="assistant",
        status="completed",
        content=[ResponseOutputText(type="output_text", text="Sunny, 14:05.", annotations=[])],
    )
    second = ModelResponse(output=[final_message], usage=Usage(), response_id="resp_2")
    results = [
        {"type": "function_call_output", "call_id": "call_0", "output": "Sunny"},
        {"type": "function_call_output", "call_id": "call_1", "output": "14:05"},
    ]

    async def run() -> None:
        await hooks.on_agent_start(_agent_hook_context(context), agent)
        await hooks.on_llm_start(context, agent, "Use the tools.", [user])
        await hooks.on_llm_end(context, agent, first)
        for call, tool, result in zip(calls, tools, results, strict=True):
            tool_context = ToolContext.from_agent_context(
                context, tool_call_id=call.call_id, tool_name=tool.name, tool_arguments=call.arguments
            )
            await hooks.on_tool_start(tool_context, agent, tool)
            await hooks.on_tool_end(tool_context, agent, tool, result["output"])
        history = [user, *(call.model_dump() for call in calls), *results]
        await hooks.on_llm_start(context, agent, "Use the tools.", history)
        await hooks.on_llm_end(context, agent, second)
        await hooks.on_agent_end(_agent_hook_context(context), agent, "Sunny, 14:05.")

    try:
        with with_content_capture_mode(ContentCaptureMode.FULL):
            asyncio.run(run())
        client.flush()
        generations = [generation for request in exporter.requests for generation in request.generations]
        assert len(generations) == 2

        first_gen, second_gen = generations
        assert first_gen.system_prompt == "Use the tools."
        output_calls = [part.tool_call for message in first_gen.output for part in message.parts if part.tool_call]
        assert [(call.id, call.name, json.loads(call.input_json)) for call in output_calls] == [
            ("call_0", "get_weather", {"city": "Paris"}),
            ("call_1", "get_time", {"city": "Paris"}),
        ]

        input_calls = [part.tool_call.id for message in second_gen.input for part in message.parts if part.tool_call]
        input_results = [
            (part.tool_result.tool_call_id, part.tool_result.name, part.tool_result.content)
            for message in second_gen.input
            for part in message.parts
            if part.tool_result
        ]
        assert input_calls == ["call_0", "call_1"]
        assert input_results == [("call_0", "get_weather", "Sunny"), ("call_1", "get_time", "14:05")]
        assert [part.text for message in second_gen.output for part in message.parts] == ["Sunny, 14:05."]

        tool_spans = [
            span
            for span in span_exporter.get_finished_spans()
            if span.attributes.get("gen_ai.operation.name") == "execute_tool"
        ]
        assert sorted(span.attributes.get("gen_ai.tool.call.id") for span in tool_spans) == ["call_0", "call_1"]
    finally:
        client.shutdown()
        provider.shutdown()


def test_function_call_without_name_is_dropped_instead_of_failing_generation() -> None:
    exporter = _CapturingExporter()
    client = _new_client(exporter)
    hooks = Agento11yOpenAIAgentsRunHooks(agento11y_handler=Agento11yOpenAIAgentsHandler(client=client))
    context = RunContextWrapper(context=None)
    agent = SimpleNamespace(name="weather", model="gpt-4o-mini")
    output = [
        {"type": "function_call", "call_id": "call_0", "name": "", "arguments": "{}"},
        {"type": "function_call", "call_id": "call_1", "name": "get_time", "arguments": "{}"},
    ]

    async def run() -> None:
        await hooks.on_agent_start(_agent_hook_context(context), agent)
        await hooks.on_llm_start(context, agent, None, [{"role": "user", "content": "time?"}])
        await hooks.on_llm_end(context, agent, {"output": output})
        await hooks.on_agent_end(_agent_hook_context(context), agent, "")

    try:
        with with_content_capture_mode(ContentCaptureMode.FULL):
            asyncio.run(run())
        client.flush()
        generation = exporter.requests[0].generations[0]
        names = [part.tool_call.name for message in generation.output for part in message.parts if part.tool_call]
        assert names == ["get_time"]
    finally:
        client.shutdown()


class _FakeModelObject:
    """Stands in for an openai-agents `Model` such as `LitellmModel`, whose str() is its repr."""

    def __init__(self, model: str) -> None:
        self.model = model


@pytest.mark.parametrize(
    ("model", "response", "expected_model", "expected_provider"),
    [
        (_FakeModelObject("anthropic/claude-haiku-5-5"), {}, "claude-haiku-5-5", "anthropic"),
        (_FakeModelObject("claude-haiku-5-5"), {}, "claude-haiku-5-5", "anthropic"),
        (_FakeModelObject("openai/gpt-4o-mini"), {}, "gpt-4o-mini", "openai"),
        (
            _FakeModelObject("anthropic/claude-haiku-5-5"),
            {"model": "claude-haiku-5-5-20261001"},
            "claude-haiku-5-5-20261001",
            "anthropic",
        ),
        ("anthropic/claude-haiku-5-5", {}, "claude-haiku-5-5", "anthropic"),
        ("gpt-4o-mini", {}, "gpt-4o-mini", "openai"),
        # An unknown prefix is part of the model id, not a provider.
        (_FakeModelObject("meta-llama/Llama-3.1-8B"), {}, "meta-llama/Llama-3.1-8B", "custom"),
        # Multi-vendor serving platforms keep the whole id and are not attributed to the vendor.
        (_FakeModelObject("azure/gpt-4o"), {}, "azure/gpt-4o", "custom"),
        (_FakeModelObject("vertex_ai/claude-sonnet-4-5"), {}, "vertex_ai/claude-sonnet-4-5", "custom"),
        ("vertex_ai/gemini-2.5-pro", {}, "vertex_ai/gemini-2.5-pro", "custom"),
        (
            _FakeModelObject("huggingface/meta-llama/Llama-3.1-8B"),
            {},
            "huggingface/meta-llama/Llama-3.1-8B",
            "custom",
        ),
    ],
)
def test_model_objects_and_provider_prefixes_resolve_model_and_provider(
    model, response, expected_model, expected_provider
) -> None:
    exporter = _CapturingExporter()
    client = _new_client(exporter)
    handler = Agento11yOpenAIAgentsHandler(client=client)
    hooks = Agento11yOpenAIAgentsRunHooks(agento11y_handler=handler)
    context = SimpleNamespace(context={"conversation_id": "conv-model"})
    agent = SimpleNamespace(name="assistant", model=model)

    async def run() -> None:
        await hooks.on_agent_start(context, agent)
        await hooks.on_llm_start(context, agent, None, ["hi"])
        await hooks.on_llm_end(context, agent, {"output": [{"content": "Hello."}], **response})
        await hooks.on_agent_end(context, agent, "Hello.")

    asyncio.run(run())
    client.flush()
    client.shutdown()

    generation = exporter.requests[0].generations[0]
    assert generation.model.provider == expected_provider
    assert generation.response_model == expected_model
    if not response:
        assert generation.model.name == expected_model


def test_model_response_usage_details_map_cache_and_reasoning_tokens() -> None:
    from openai.types.responses.response_usage import InputTokensDetails, OutputTokensDetails

    exporter = _CapturingExporter()
    client = _new_client(exporter)
    hooks = Agento11yOpenAIAgentsRunHooks(agento11y_handler=Agento11yOpenAIAgentsHandler(client=client))
    context = SimpleNamespace(context={"conversation_id": "conv-usage"})
    agent = SimpleNamespace(name="assistant", model="gpt-5")
    usage = Usage(
        requests=1,
        input_tokens=100,
        output_tokens=20,
        total_tokens=120,
        input_tokens_details=InputTokensDetails(cached_tokens=30, cache_write_tokens=10),
        output_tokens_details=OutputTokensDetails(reasoning_tokens=5),
    )
    response = ModelResponse(output=[], usage=usage, response_id="resp_usage")

    async def run() -> None:
        await hooks.on_agent_start(context, agent)
        await hooks.on_llm_start(context, agent, None, ["hi"])
        await hooks.on_llm_end(context, agent, response)
        await hooks.on_agent_end(context, agent, "")

    asyncio.run(run())
    client.flush()
    client.shutdown()

    generation = exporter.requests[0].generations[0]
    assert generation.usage.input_tokens == 100
    assert generation.usage.cache_read_input_tokens == 30
    assert generation.usage.cache_write_input_tokens == 10
    assert generation.usage.reasoning_tokens == 5


class _StreamingFakeModel(Model):
    def __init__(self) -> None:
        self.stream_calls = 0
        self.sync_calls = 0

    @staticmethod
    def _output() -> list:
        return [
            ResponseOutputMessage.model_construct(
                id="msg_1",
                type="message",
                role="assistant",
                status="completed",
                content=[ResponseOutputText.model_construct(type="output_text", text="Red, blue.", annotations=[])],
            )
        ]

    async def get_response(self, *args, **kwargs) -> ModelResponse:
        self.sync_calls += 1
        return ModelResponse(output=self._output(), usage=Usage(), response_id="resp_1")

    async def stream_response(self, *args, **kwargs):
        self.stream_calls += 1
        for index, delta in enumerate(("Red", ", blue.")):
            await asyncio.sleep(0.01)
            yield ResponseTextDeltaEvent.model_construct(
                type="response.output_text.delta",
                delta=delta,
                item_id="msg_1",
                output_index=0,
                content_index=0,
                sequence_number=index,
            )
        yield ResponseCompletedEvent.model_construct(
            type="response.completed",
            sequence_number=2,
            response=Response.model_construct(id="resp_1", output=self._output(), usage=None),
        )


def _ttft_count(reader: InMemoryMetricReader) -> int:
    data = reader.get_metrics_data()
    return sum(
        point.count
        for resource in (data.resource_metrics if data else [])
        for scope in resource.scope_metrics
        for metric in scope.metrics
        if metric.name == "gen_ai.client.time_to_first_token"
        for point in metric.data.data_points
    )


@pytest.mark.parametrize("streamed", [True, False])
def test_runner_run_streamed_records_stream_mode_and_ttft(streamed) -> None:
    exporter = _CapturingExporter()
    reader = InMemoryMetricReader()
    client = Client(
        ClientConfig(
            meter_provider=MeterProvider(metric_readers=[reader]),
            generation_export=GenerationExportConfig(batch_size=10, flush_interval=timedelta(seconds=60)),
            generation_exporter=exporter,
        )
    )
    model = _StreamingFakeModel()
    agent = Agent(name="assistant", instructions="Answer briefly.", model=model)
    run_config = RunConfig(tracing_disabled=True)
    options = with_agento11y_openai_agents_hooks(None, client=client)

    async def run() -> object:
        if not streamed:
            return await Runner.run(agent, "colors?", run_config=run_config, **options)
        result = Runner.run_streamed(agent, "colors?", run_config=run_config, **options)
        async for _ in result.stream_events():
            pass
        return result

    try:
        result = asyncio.run(run())
        assert result.final_output == "Red, blue."
        assert (model.stream_calls, model.sync_calls) == ((1, 0) if streamed else (0, 1))
        client.flush()
        generation = exporter.requests[0].generations[0]
        assert generation.mode.value == ("STREAM" if streamed else "SYNC")
        assert _ttft_count(reader) == (1 if streamed else 0)
        assert not options["hooks"]._streamed_llm_runs
    finally:
        client.shutdown()


@pytest.mark.parametrize(
    ("agent_model", "run_options", "response", "expected_model"),
    [
        (None, {"run_config": SimpleNamespace(model="gpt-4o-mini")}, {}, "gpt-4o-mini"),
        ("gpt-4o", {"run_config": SimpleNamespace(model="gpt-4o-mini")}, {}, "gpt-4o-mini"),
        (None, {"run_config": SimpleNamespace(model=_FakeModelObject("openai/gpt-4o-mini"))}, {}, "gpt-4o-mini"),
        (None, {"run_config": SimpleNamespace(model=None)}, {}, "gpt-4.1-mini"),
        (None, {}, {}, "gpt-4.1-mini"),
        (None, {}, {"model": "gpt-4o-mini-2024-07-18"}, "gpt-4o-mini-2024-07-18"),
    ],
)
def test_agent_without_model_records_run_config_or_default_model(
    monkeypatch, agent_model, run_options, response, expected_model
) -> None:
    monkeypatch.setenv("OPENAI_DEFAULT_MODEL", "gpt-4.1-mini")
    exporter = _CapturingExporter()
    client = _new_client(exporter)
    hooks = with_agento11y_openai_agents_hooks(run_options, client=client)["hooks"]
    context = SimpleNamespace(context={"conversation_id": "conv-default-model"})
    agent = SimpleNamespace(name="assistant", model=agent_model)

    async def run() -> None:
        await hooks.on_agent_start(context, agent)
        await hooks.on_llm_start(context, agent, None, ["hi"])
        await hooks.on_llm_end(context, agent, {"output": [{"content": "Hello."}], **response})
        await hooks.on_agent_end(context, agent, "Hello.")

    asyncio.run(run())
    client.flush()
    client.shutdown()

    generation = exporter.requests[0].generations[0]
    assert generation.model.provider == "openai"
    assert generation.response_model == expected_model
    if not response:
        assert generation.model.name == expected_model


def test_run_config_model_with_serving_prefix_keeps_custom_provider() -> None:
    exporter = _CapturingExporter()
    client = _new_client(exporter)
    run_options = {"run_config": SimpleNamespace(model="azure/gpt-4o")}
    hooks = with_agento11y_openai_agents_hooks(run_options, client=client)["hooks"]
    context = SimpleNamespace(context={"conversation_id": "conv-azure"})
    agent = SimpleNamespace(name="assistant", model=None)

    async def run() -> None:
        await hooks.on_agent_start(context, agent)
        await hooks.on_llm_start(context, agent, None, ["hi"])
        await hooks.on_llm_end(context, agent, {"output": [{"content": "Hello."}]})
        await hooks.on_agent_end(context, agent, "Hello.")

    asyncio.run(run())
    client.flush()
    client.shutdown()

    generation = exporter.requests[0].generations[0]
    assert generation.model.provider == "custom"
    assert generation.model.name == "azure/gpt-4o"


class _FakeModelProvider:
    def __init__(self, model: Model) -> None:
        self.model = model
        self.requested: list[str | None] = []

    def get_model(self, model_name: str | None) -> Model:
        self.requested.append(model_name)
        return self.model


def test_run_config_passed_to_runner_is_recorded_per_run() -> None:
    # Hooks created without a RunConfig and reused across runs must record each run's own
    # RunConfig model, including run_sync and run_streamed, not a snapshot or the SDK default.
    exporter = _CapturingExporter()
    client = _new_client(exporter)
    provider = _FakeModelProvider(_StreamingFakeModel())
    hooks = with_agento11y_openai_agents_hooks(None, client=client)["hooks"]
    agent = Agent(name="assistant", instructions="Be brief.")

    def config(name: str) -> RunConfig:
        return RunConfig(model=name, model_provider=provider, tracing_disabled=True)

    try:

        async def run_async() -> None:
            await Runner.run(agent, "hi", hooks=hooks, run_config=config("gpt-4o-mini"))
            streamed = Runner.run_streamed(agent, "hi", hooks=hooks, run_config=config("gpt-4o"))
            async for _ in streamed.stream_events():
                pass

        asyncio.run(run_async())
        Runner.run_sync(agent, "hi", hooks=hooks, run_config=config("gpt-4.1-nano"))
        client.flush()

        generations = [g for request in exporter.requests for g in request.generations]
        assert [(g.model.name, g.model.provider, g.mode.value) for g in generations] == [
            ("gpt-4o-mini", "openai", "SYNC"),
            ("gpt-4o", "openai", "STREAM"),
            ("gpt-4.1-nano", "openai", "SYNC"),
        ]
        assert provider.requested == ["gpt-4o-mini", "gpt-4o", "gpt-4.1-nano"]
    finally:
        client.shutdown()


def _weather_tools() -> list:
    from agents import function_tool

    @function_tool
    def get_weather(city: str) -> str:
        """Get the current weather for a city."""
        return f"Sunny in {city}"

    @function_tool
    def get_time(city: str) -> str:
        """Get the local time in a city."""
        return f"14:05 in {city}"

    return [get_weather, get_time]


class _ToolCallingFakeModel(Model):
    """Returns two function calls, then a final message (Responses API items)."""

    def __init__(self) -> None:
        self.calls = 0

    async def get_response(self, *args, **kwargs) -> ModelResponse:
        from openai.types.responses import ResponseFunctionToolCall

        self.calls += 1
        if self.calls == 1:
            output = [
                ResponseFunctionToolCall(
                    type="function_call", id=f"fc_{i}", call_id=f"call_{i}", name=name, arguments='{"city":"Paris"}'
                )
                for i, name in enumerate(("get_weather", "get_time"))
            ]
        else:
            output = _StreamingFakeModel._output()
        return ModelResponse(output=output, usage=Usage(), response_id=f"resp_{self.calls}")

    def stream_response(self, *args, **kwargs):  # pragma: no cover - not used
        raise NotImplementedError


class _FakeChatCompletions:
    def __init__(self) -> None:
        self.calls = 0

    async def create(self, **kwargs):
        from openai.types.chat import ChatCompletion

        self.calls += 1
        if self.calls == 1:
            message = {
                "role": "assistant",
                "content": None,
                "tool_calls": [
                    {"id": f"call_{i}", "type": "function", "function": {"name": name, "arguments": '{"city":"Paris"}'}}
                    for i, name in enumerate(("get_weather", "get_time"))
                ],
            }
            finish_reason = "tool_calls"
        else:
            message = {"role": "assistant", "content": "Red, blue."}
            finish_reason = "stop"
        return ChatCompletion.model_validate(
            {
                "id": f"chatcmpl_{self.calls}",
                "object": "chat.completion",
                "created": 0,
                "model": "gpt-4o-mini",
                "choices": [{"index": 0, "message": message, "finish_reason": finish_reason}],
            }
        )


def _chat_completions_model() -> Model:
    from agents import OpenAIChatCompletionsModel

    fake_client = SimpleNamespace(
        chat=SimpleNamespace(completions=_FakeChatCompletions()), base_url="https://api.openai.com/v1"
    )
    return OpenAIChatCompletionsModel(model="gpt-4o-mini", openai_client=fake_client)


@pytest.mark.parametrize("model_factory", [_ToolCallingFakeModel, _chat_completions_model], ids=["responses", "chat"])
def test_generations_record_agent_tool_definitions_and_stop_reason(model_factory) -> None:
    exporter = _CapturingExporter()
    client = _new_client(exporter)
    agent = Agent(name="assistant", instructions="Use the tools.", model=model_factory(), tools=_weather_tools())
    options = with_agento11y_openai_agents_hooks(None, client=client)

    try:
        result = asyncio.run(
            Runner.run(agent, "Weather in Paris?", run_config=RunConfig(tracing_disabled=True), **options)
        )
        assert result.final_output == "Red, blue."
        client.flush()
        generations = [g for request in exporter.requests for g in request.generations]
        assert [g.stop_reason for g in generations] == ["tool_calls", "stop"]
        for generation in generations:
            assert [(t.name, t.type) for t in generation.tools] == [
                ("get_weather", "function"),
                ("get_time", "function"),
            ]
            assert generation.tools[0].description == "Get the current weather for a city."
            schema = json.loads(generation.tools[0].input_schema_json)
            assert schema["properties"]["city"]["type"] == "string"
            assert schema["required"] == ["city"]
    finally:
        client.shutdown()


def test_hosted_tools_record_their_api_tool_kind_as_type() -> None:
    from agento11y_openai_agents import _tool_definitions
    from agents import FileSearchTool, WebSearchTool

    agent = Agent(name="assistant", tools=[WebSearchTool(), FileSearchTool(vector_store_ids=["vs_1"])])
    definitions = _tool_definitions(agent)
    assert [(d.name, d.type, d.input_schema_json) for d in definitions] == [
        ("web_search", "web_search", b""),
        ("file_search", "file_search", b""),
    ]


def _chat_chunk(delta: dict, *, finish_reason: str | None = None, usage: dict | None = None) -> ChatCompletionChunk:
    return ChatCompletionChunk.model_validate(
        {
            "id": "chatcmpl_1",
            "object": "chat.completion.chunk",
            "created": 0,
            "model": "gpt-4o-mini",
            "choices": [{"index": 0, "delta": delta, "finish_reason": finish_reason}] if delta is not None else [],
            "usage": usage,
        }
    )


@pytest.mark.parametrize("include_usage", [True, None])
def test_run_streamed_chat_completions_records_usage_from_final_chunk(include_usage) -> None:
    # OpenAIChatCompletionsModel only asks for stream usage (stream_options.include_usage) from
    # api.openai.com by default; other OpenAI-compatible endpoints need ModelSettings(include_usage=True).
    openai_client = AsyncOpenAI(api_key="test", base_url="http://localhost:1/v1")
    sent: dict = {}

    async def create(**kwargs):
        sent.update(kwargs)
        wants_usage = isinstance(kwargs.get("stream_options"), dict) and kwargs["stream_options"].get("include_usage")

        async def chunks():
            yield _chat_chunk({"role": "assistant", "content": "Four."})
            yield _chat_chunk({}, finish_reason="stop")
            if wants_usage:
                yield _chat_chunk(None, usage={"prompt_tokens": 24, "completion_tokens": 7, "total_tokens": 31})

        return chunks()

    openai_client.chat.completions.create = create  # type: ignore[method-assign]
    exporter = _CapturingExporter()
    client = _new_client(exporter)
    agent = Agent(
        name="assistant",
        instructions="Answer briefly.",
        model=OpenAIChatCompletionsModel("gpt-4o-mini", openai_client),
        model_settings=ModelSettings(include_usage=include_usage),
    )
    options = with_agento11y_openai_agents_hooks(None, client=client)

    async def run() -> None:
        result = Runner.run_streamed(agent, "2+2?", run_config=RunConfig(tracing_disabled=True), **options)
        async for _ in result.stream_events():
            pass

    try:
        asyncio.run(run())
        client.flush()
        generation = exporter.requests[0].generations[0]
        assert generation.mode.value == "STREAM"
        assert sent["stream"] is True
        if include_usage:
            assert sent["stream_options"] == {"include_usage": True}
            assert (generation.usage.input_tokens, generation.usage.output_tokens) == (24, 7)
        else:
            assert not isinstance(sent.get("stream_options"), dict)
            assert (generation.usage.input_tokens, generation.usage.output_tokens) == (0, 0)
    finally:
        client.shutdown()
