# GenAI span-name, kind, and operation-specific attribute rules that the
# registry cannot express. Expected attributes come from coverage-model.json.

package live_check_advice

import rego.v1

# Memory operations share gen_ai.memory.client rather than a span type derived
# from the operation name.
_memory_ops := {
	"search_memory",
	"create_memory",
	"update_memory",
	"upsert_memory",
	"delete_memory",
	"create_memory_store",
	"delete_memory_store",
}

_inference_ops := {"chat", "generate_content", "text_completion"}

# ─── Span name format (violation) ───────────────────────────────────────────

_span_name_keyed_attr["chat"]              := "gen_ai.request.model"
_span_name_keyed_attr["generate_content"]  := "gen_ai.request.model"
_span_name_keyed_attr["text_completion"]   := "gen_ai.request.model"
_span_name_keyed_attr["embeddings"]        := "gen_ai.request.model"
_span_name_keyed_attr["execute_tool"]      := "gen_ai.tool.name"
_span_name_keyed_attr["invoke_agent"]      := "gen_ai.agent.name"
_span_name_keyed_attr["create_agent"]      := "gen_ai.agent.name"
_span_name_keyed_attr["invoke_runner"]     := "gen_ai.agent.name"
_span_name_keyed_attr["realtime_inference"] := "gen_ai.request.model"
_span_name_keyed_attr["retrieval"]         := "gen_ai.data_source.id"
_span_name_keyed_attr["plan"]              := "gen_ai.agent.name"

# From v0.1.0, workflows use the agent span type and its name rule.
_span_name_keyed_attr["invoke_workflow"] := "gen_ai.workflow.name" if {
	data["coverage-model"].spans["gen_ai.invoke_workflow.internal"]
}

_span_name_keyed_attr["invoke_workflow"] := "gen_ai.agent.name" if {
	not data["coverage-model"].spans["gen_ai.invoke_workflow.internal"]
}

_operation_only_span_names := {"fetch_response", "user_speech"} | _memory_ops

_operation_only_span(_, op) if {
	op in _operation_only_span_names
}

# v0.1.0 names an in-process retrieval span `{gen_ai.operation.name}`.
_operation_only_span(span, "retrieval") if {
	span.kind == "internal"
	data["coverage-model"].spans["gen_ai.retrieval"]
}

# Span name SHOULD be `{op}` (when the keyed attribute is absent) or
# `{op} {value}` (when present). Mirrors the "SHOULD append when known"
# guidance in semconv.
#
# Avoid `%v ` patterns in sprintf: weaver 0.22.1's OPA-based sprintf
# consumes a single space character immediately following any verb (`%v`,
# `%s`, `%d`) — interpreting it as Go's space-flag — so `%v %v` produces
# `<a><b>` instead of `<a> <b>`. We use `concat` for the literal-space
# joins below.
deny contains _span_finding(
	"genai_span_name_format",
	"violation",
	input.sample.span,
	{
		"operation":     op,
		"keyed_attr":    keyed_attr,
		"expected_form": concat("", [op, " or '", op, " <", keyed_attr, ">'"]),
	},
	concat("", [
		op, " span name should be '",
		op, "' or '",
		op, " <value of ", keyed_attr, ">', got '",
		input.sample.span.name, "'",
	]),
) if {
	input.sample.span
	op := _attr_value(input.sample.span, "gen_ai.operation.name")
	keyed_attr := _span_name_keyed_attr[op]
	not _operation_only_span(input.sample.span, op)
	not _valid_op_and_attr_span_name(input.sample.span, op, keyed_attr)
}

deny contains _span_finding(
	"genai_span_name_format",
	"violation",
	input.sample.span,
	{"operation": op, "expected_form": op},
	sprintf("%v span name should be '%v', got '%v'", [op, op, input.sample.span.name]),
) if {
	input.sample.span
	op := _attr_value(input.sample.span, "gen_ai.operation.name")
	_operation_only_span(input.sample.span, op)
	input.sample.span.name != op
}

# ─── Per-operation expected attributes (violation) ──────────────────────────

# Candidate span types by operation and span kind, v0.1.0 name first, so one
# policy checks registries from before and after the v0.1.0 renames. "*"
# matches every span kind.
_inference_span_types := ["gen_ai.client.inference", "gen_ai.inference.client"]

_named_span_type_candidates := {
	"chat": {"*": _inference_span_types},
	"generate_content": {"*": _inference_span_types},
	"text_completion": {"*": _inference_span_types},
	"embeddings": {"client": ["gen_ai.client.embeddings", "gen_ai.embeddings.client"]},
	"invoke_agent": {
		"client": ["gen_ai.client.invoke_agent", "gen_ai.invoke_agent.client"],
		"internal": ["gen_ai.invoke_agent.internal"],
	},
	"invoke_runner": {"internal": ["gen_ai.invoke_agent.internal"]},
	"invoke_workflow": {"internal": ["gen_ai.invoke_workflow.internal", "gen_ai.invoke_agent.internal"]},
	"execute_tool": {"internal": ["gen_ai.execute_tool", "gen_ai.execute_tool.internal"]},
	"retrieval": {
		"client": ["gen_ai.retrieval.client"],
		"internal": ["gen_ai.retrieval"],
	},
}

_span_type_candidates := object.union(
	_named_span_type_candidates,
	{op: {"*": ["gen_ai.memory.client"]} | some op in _memory_ops},
)

_kind_candidates(op, kind) := _span_type_candidates[op][kind]

_kind_candidates(op, _) := _span_type_candidates[op]["*"]

_matching_span_type(op, kind) := span_type if {
	present := [candidate |
		some candidate in _kind_candidates(op, kind)
		data["coverage-model"].spans[candidate]
	]
	span_type := present[0]
}

# Operations outside the table use the span type `gen_ai.{op}.{kind}`.
_matching_span_type(op, kind) := span_type if {
	not _span_type_candidates[op]
	span_type := sprintf("gen_ai.%v.%v", [op, kind])
	data["coverage-model"].spans[span_type]
}

# These recommended attributes have no value unless the request, response, or
# provider supplies one; absence is conformant even after a successful call.
_conditionally_available_recommended := {
	"gen_ai.request.temperature",
	"gen_ai.request.max_tokens",
	"gen_ai.request.top_p",
	"gen_ai.request.stop_sequences",
	"gen_ai.request.presence_penalty",
	"gen_ai.request.frequency_penalty",
	"gen_ai.request.encoding_formats",
	"gen_ai.usage.cache_creation.input_tokens",
	"gen_ai.usage.cache_read.input_tokens",
	"gen_ai.tool.description",
}

_level_expected(level, _) if {
	level == "required"
}

_level_expected(level, attr) if {
	level == "recommended"
	not _conditionally_available_recommended[attr]
}

_internal_client_span(op, kind) if {
	kind == "internal"
	op in _inference_ops
}

_internal_client_span(op, kind) if {
	kind == "internal"
	op in _memory_ops
}

# The newer tool convention recommends an agent name, but a standalone tool may
# have no agent identity. Do not change expectations for the older registry.
_unavailable_tool_agent(op, attr, level) if {
	level == "recommended"
	op == "execute_tool"
	attr == "gen_ai.agent.name"
	count(data["coverage-model"].tool_execution_kinds) > 0
}

_expected_for_op(op, kind) := expected if {
	data["coverage-model"].spans
	not _internal_client_span(op, kind)
	attrs := data["coverage-model"].spans[_matching_span_type(op, kind)].attributes
	expected := { attr |
		some attr, level in attrs
		_level_expected(level, attr)
		not _unavailable_tool_agent(op, attr, level)
	}
}

# In-process inference and memory calls follow the client attribute contract
# except for the remote endpoint address, which does not exist in process.
_expected_for_op(op, "internal") := expected if {
	_internal_client_span(op, "internal")
	attrs := data["coverage-model"].spans[_matching_span_type(op, "internal")].attributes
	registry_expected := { attr |
		some attr, level in attrs
		_level_expected(level, attr)
	}
	expected := registry_expected - {"server.address"}
}

_response_attributes_unavailable_on_failure(op) := {
	"gen_ai.response.finish_reasons",
	"gen_ai.response.id",
	"gen_ai.response.model",
	"gen_ai.usage.input_tokens",
	"gen_ai.usage.output_tokens",
} if {
	op != "fetch_response"
}

# A fetch requires the requested response ID even when no response arrives.
_response_attributes_unavailable_on_failure("fetch_response") := {
	"gen_ai.response.finish_reasons",
	"gen_ai.response.model",
	"gen_ai.response.status",
}

_expected_for_span(span, op) := expected if {
	span.status.code == "error"
	expected := _expected_for_op(op, span.kind) - _response_attributes_unavailable_on_failure(op)
}

_expected_for_span(span, op) := expected if {
	span.status.code != "error"
	# A successful fetch can return before generation has finished.
	unavailable := {attr |
		op == "fetch_response"
		_attr_value(span, "gen_ai.response.status") in {"queued", "in_progress"}
		attr := "gen_ai.response.finish_reasons"
	}
	expected := _expected_for_op(op, span.kind) - unavailable
}

# Per expected attribute, one violation if missing.
deny contains _span_finding(
	"genai_expected_attribute_missing",
	"violation",
	input.sample.span,
	{
		"operation":         op,
		"missing_attribute": attr_name,
	},
	sprintf(
		"Span '%v' (operation '%v') is missing expected attribute '%v'",
		[input.sample.span.name, op, attr_name],
	),
) if {
	input.sample.span
	op := _attr_value(input.sample.span, "gen_ai.operation.name")
	expected := _expected_for_span(input.sample.span, op)
	some attr_name in expected
	not _has_attr(input.sample.span, attr_name)
}

# ─── Per-operation span kind (violation) ────────────────────────────────────
#
# Declared kinds come from the coverage model: the kinds of the candidate span
# types it holds. Inference and memory client conventions additionally allow
# INTERNAL for same-process calls.
_expected_kinds_for_op[op] := {"client", "internal"} if {
	some op in _inference_ops
}

_expected_kinds_for_op[op] := {"client", "internal"} if {
	some op in _memory_ops
}

_expected_kinds_for_op[op] := kinds if {
	some op, by_kind in _named_span_type_candidates
	not op in _inference_ops
	kinds := { span_def.kind |
		some candidates in by_kind
		some span_type in candidates
		span_def := data["coverage-model"].spans[span_type]
	}
	count(kinds) > 0
}

_expected_kinds_for_op[op] := kinds if {
	some op in data["coverage-model"].enums["gen_ai.operation.name"]
	not _span_type_candidates[op]
	kinds := { span_def.kind |
		some span_type, span_def in data["coverage-model"].spans
		startswith(span_type, sprintf("gen_ai.%v.", [op]))
	}
	count(kinds) > 0
}

deny contains _span_finding(
	"genai_span_kind_unexpected",
	"violation",
	input.sample.span,
	{
		"operation": op,
		"kind":      input.sample.span.kind,
	},
	sprintf(
		"Span '%v' (operation '%v') has kind '%v'; semconv expects one of %v",
		[input.sample.span.name, op, input.sample.span.kind, expected_list],
	),
) if {
	input.sample.span
	op := _attr_value(input.sample.span, "gen_ai.operation.name")
	expected_kinds := _expected_kinds_for_op[op]
	not expected_kinds[input.sample.span.kind]

	# Keep the comprehension in the body to avoid Weaver's OPA scheduling error.
	expected_list := sort([kind | some kind in expected_kinds])
}

# ─── Helpers ────────────────────────────────────────────────────────────────

# Span attributes arrive as `[{"name": ..., "value": ..., "type": ...}]`.

# True when the span has an attribute named `name`.
_has_attr(span, name) if {
	some attr in span.attributes
	attr.name == name
}

# Returns the value of the named attribute. Undefined (rule body fails) when
# the attribute isn't present — callers must guard with `_has_attr` first if
# they need to distinguish "absent" from "set to a falsy value".
_attr_value(span, name) := value if {
	some attr in span.attributes
	attr.name == name
	value := attr.value
}

# A valid span name is either exactly `{op}` (when the keyed attribute is
# absent) or `{op} {value}` (when present).
_valid_op_and_attr_span_name(span, op, attr_key) if {
	span.name == op
	not _has_attr(span, attr_key)
}

# Exported spans have no execution-kind discriminator. Accept the union of standard
# tool forms, including the generic name even when skill attributes are present.
_valid_op_and_attr_span_name(span, "execute_tool", "gen_ai.tool.name") if {
	count(data["coverage-model"].tool_execution_kinds) > 0
	_valid_skill_process_span_name(span)
}

_tool_span_name(span, suffix) := name if {
	tool := _attr_value(span, "gen_ai.tool.name")
	is_string(tool)
	name := concat(" ", array.concat(["execute_tool", tool], suffix))
}

_valid_skill_process_span_name(span) if {
	skill := _attr_value(span, "gen_ai.skill.name")
	is_string(skill)
	span.name == _tool_span_name(span, [skill])
}

_valid_skill_process_span_name(span) if {
	skill := _attr_value(span, "gen_ai.skill.name")
	resource := _attr_value(span, "gen_ai.skill.resource.name")
	is_string(skill)
	is_string(resource)
	span.name == _tool_span_name(span, [skill, resource])
}

_valid_skill_process_span_name(span) if {
	not _has_attr(span, "gen_ai.skill.name")
	resource := _attr_value(span, "gen_ai.skill.resource.name")
	is_string(resource)
	span.name == _tool_span_name(span, [resource])
}

_valid_skill_process_span_name(span) if {
	not _has_attr(span, "gen_ai.skill.resource.name")
	executable := _attr_value(span, "process.executable.name")
	is_string(executable)
	span.name == _tool_span_name(span, [executable])
}

_valid_op_and_attr_span_name(span, op, attr_key) if {
	value := _attr_value(span, attr_key)
	# concat requires strings; let the registry report a non-string keyed attribute.
	is_string(value)
	# concat (not sprintf): see the note above the deny rule. sprintf("%v %v", ...)
	# silently produces "<a><b>" with no space, so every span with a `{op} {value}`
	# name would be reported as a violation.
	span.name == concat(" ", [op, value])
}

# PolicyFinding format per
# https://github.com/open-telemetry/weaver/blob/main/crates/weaver_live_check/README.md#policyfinding
_span_finding(id, level, span, context, message) := {
	"id":          id,
	"level":       level,
	"signal_type": "span",
	"signal_name": span.name,
	"context":     context,
	"message":     message,
}
