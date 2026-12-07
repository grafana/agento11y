# Validates the JSON payload of GenAI content attributes against the semconv
# JSON schemas. The schemas ship with the semconv-genai registry
# (model/gen-ai/*.json) and are loaded into rego data by weaver's `--advice-data`
# flag, keyed by the schema file's stem (e.g. gen-ai-input-messages.json ->
# data["gen-ai-input-messages"]), so this policy references them as data
# documents rather than inlining them.

package live_check_advice

import rego.v1

# Content attribute name -> advice-data key (the schema file's stem).
_genai_content_schema_keys := {
	"gen_ai.input.messages":      "gen-ai-input-messages",
	"gen_ai.output.messages":     "gen-ai-output-messages",
	"gen_ai.system_instructions": "gen-ai-system-instructions",
	"gen_ai.tool.definitions":    "gen-ai-tool-definitions",
	"gen_ai.retrieval.documents": "gen-ai-retrieval-documents",
	"gen_ai.prompt.variables":    "gen-ai-prompt-variables",
	"gen_ai.tool.call.arguments": "gen-ai-tool-call-arguments",
	"gen_ai.tool.call.result":    "gen-ai-tool-call-result",
	"gen_ai.memory.records":      "gen-ai-memory-records",
}

# Before semantic-conventions-genai v0.1.0, these content attributes may be
# JSON strings. The tool call and memory attributes are left out: there an
# object is only expected, and a plain-text tool result is conformant. From
# v0.1.0 on, genai_content_not_structured reports every string value instead.
_genai_string_content_keys := {
	"gen_ai.input.messages",
	"gen_ai.output.messages",
	"gen_ai.system_instructions",
	"gen_ai.tool.definitions",
	"gen_ai.retrieval.documents",
}

_string_content_checked(attr_name) if {
	not data["weavertest-registry"].structured_content
	_genai_string_content_keys[attr_name]
}

deny contains result if {
	input.sample.attribute
	attr_name := input.sample.attribute.name
	attr_value := input.sample.attribute.value
	is_string(attr_value)
	_string_content_checked(attr_name)

	key := _genai_content_schema_keys[attr_name]
	data[key]
	not json.is_valid(attr_value)

	result := {
		"id":    "genai_content_schema",
		"level": "violation",
		"context": {
			"attribute": attr_name,
			"errors":    ["invalid JSON"],
		},
		"message": sprintf("Attribute '%v' value is not valid JSON", [attr_name]),
	}
}

deny contains result if {
	input.sample.attribute
	attr_name := input.sample.attribute.name
	attr_value := input.sample.attribute.value
	is_string(attr_value)
	json.is_valid(attr_value)
	_string_content_checked(attr_name)

	key := _genai_content_schema_keys[attr_name]
	# Undefined (so the rule skips this attribute) when the schema isn't loaded
	# for the pinned semconv version yet — e.g. forward-looking attributes like
	# `gen_ai.tool.definitions` before upstream ships the schema.
	schema := data[key]

	parsed := json.unmarshal(attr_value)

	[matched, errors] := json.match_schema(parsed, schema)
	not matched

	# PolicyFinding format per
	# https://github.com/open-telemetry/weaver/blob/main/crates/weaver_live_check/README.md#policyfinding
	# (id / level / context / message; signal_* omitted because the sample
	# is attribute-level and weaver doesn't surface the parent span here).
	result := {
		"id":    "genai_content_schema",
		"level": "violation",
		"context": {
			"attribute": attr_name,
			"errors":    errors,
		},
		"message": sprintf(
			"Attribute '%v' value does not conform to the GenAI schema: %v",
			[attr_name, errors],
		),
	}
}

# Structured values arrive as JSON values, not strings, so they are matched
# against the schema directly. Weaver's OTLP receiver turns a kvlist into null
# and drops kvlist items from an array. Null is skipped. An array is still
# checked. The content schemas set no minimum length, so an array that lost
# items fails only where the original fails too, for example an array where
# the schema wants an object.
deny contains result if {
	input.sample.attribute
	attr_name := input.sample.attribute.name
	attr_value := input.sample.attribute.value
	attr_value != null
	not is_string(attr_value)

	key := _genai_content_schema_keys[attr_name]
	schema := data[key]

	[matched, errors] := json.match_schema(attr_value, schema)
	not matched

	result := {
		"id":    "genai_content_schema",
		"level": "violation",
		"context": {
			"attribute": attr_name,
			"errors":    errors,
		},
		"message": sprintf(
			"Attribute '%v' value does not conform to the GenAI schema: %v",
			[attr_name, errors],
		),
	}
}

# From semantic-conventions-genai v0.1.0, content attributes must be structured
# values. Setup writes the flag from the registry manifest's schema_url.
deny contains result if {
	data["weavertest-registry"].structured_content
	input.sample.attribute
	attr_name := input.sample.attribute.name
	is_string(input.sample.attribute.value)
	_genai_content_schema_keys[attr_name]

	result := {
		"id":    "genai_content_not_structured",
		"level": "violation",
		"context": {"attribute": attr_name},
		"message": sprintf("Attribute '%v' must be a structured value, not a JSON string", [attr_name]),
	}
}
