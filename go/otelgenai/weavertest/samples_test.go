package weavertest

import (
	"maps"
	"regexp"
	"strings"
	"testing"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

func TestSampleFromSpanKvlist(t *testing.T) {
	str := func(value string) *commonpb.AnyValue {
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}
	}
	kvlist := func(pairs ...*commonpb.KeyValue) *commonpb.AnyValue {
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{Values: pairs}}}
	}
	kv := func(key string, value *commonpb.AnyValue) *commonpb.KeyValue {
		return &commonpb.KeyValue{Key: key, Value: value}
	}
	array := func(values ...*commonpb.AnyValue) *commonpb.AnyValue {
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: values}}}
	}
	messages := func(message *commonpb.AnyValue) *commonpb.KeyValue {
		return kv("gen_ai.input.messages", array(message))
	}

	for _, test := range []struct {
		name    string
		attr    *commonpb.KeyValue
		want    string
		wantErr string
	}{
		{
			name: "array of kvlists",
			attr: messages(kvlist(
				kv("role", str("user")),
				kv("parts", &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{
					Values: []*commonpb.AnyValue{kvlist(kv("type", str("text")), kv("content", str("hi")))},
				}}}),
			)),
			want: `[{"role":"user","parts":[{"type":"text","content":"hi"}]}]`,
		},
		{
			name: "nested empty value",
			attr: messages(kvlist(kv("role", str("user")), kv("name", &commonpb.AnyValue{}))),
			want: `[{"role":"user","name":null}]`,
		},
		{
			name:    "duplicate key",
			attr:    messages(kvlist(kv("role", str("user")), kv("role", str("assistant")))),
			wantErr: `attribute "gen_ai.input.messages": at [0]: duplicate kvlist key "role"`,
		},
		{
			name: "nested duplicate key",
			attr: messages(kvlist(kv("parts", array(
				kvlist(kv("type", str("text"))),
				kvlist(kv("type", str("text")), kv("type", str("text"))),
			)))),
			wantErr: `attribute "gen_ai.input.messages": at [0].parts[1]: duplicate kvlist key "type"`,
		},
		{
			name:    "empty attribute",
			attr:    kv("gen_ai.input.messages", &commonpb.AnyValue{}),
			wantErr: `attribute "gen_ai.input.messages": attribute has no value`,
		},
		{
			name:    "kvlist on a typed attribute",
			attr:    kv("gen_ai.request.model", kvlist(kv("a", str("b")))),
			wantErr: `attribute "gen_ai.request.model": kvlist values are supported only for structured content attributes`,
		},
		{
			name:    "array of kvlists on a typed attribute",
			attr:    kv("gen_ai.response.finish_reasons", array(str("stop"), kvlist(kv("a", str("b"))))),
			wantErr: `attribute "gen_ai.response.finish_reasons": at [1]: kvlist values are supported only for structured content attributes`,
		},
		{
			name:    "empty element of a typed array",
			attr:    kv("gen_ai.response.finish_reasons", array(str("stop"), &commonpb.AnyValue{})),
			wantErr: `attribute "gen_ai.response.finish_reasons": at [1]: value is empty`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			sample, err := SampleFromSpan(&tracepb.Span{Name: "chat", Attributes: []*commonpb.KeyValue{test.attr}})
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("SampleFromSpan error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := string(sample.Span.Attributes[0].Value); got != test.want {
				t.Fatalf("value = %s, want %s", got, test.want)
			}
		})
	}
}

// structuredAttributes must name the keys the content policy checks.
func TestStructuredAttributesMatchContentPolicy(t *testing.T) {
	policy, err := inputs.ReadFile("policies/genai_content_validation.rego")
	if err != nil {
		t.Fatal(err)
	}
	table := regexp.MustCompile(`(?s)_genai_content_schema_keys := \{(.*?)\n\}`).FindSubmatch(policy)
	if table == nil {
		t.Fatal("_genai_content_schema_keys not found in genai_content_validation.rego")
	}
	policyKeys := map[string]bool{}
	for _, match := range regexp.MustCompile(`"(gen_ai\.[a-z_.]+)":`).FindAllSubmatch(table[1], -1) {
		policyKeys[string(match[1])] = true
	}
	if !maps.Equal(policyKeys, structuredAttributes) {
		t.Fatalf("policy keys = %v, structuredAttributes = %v", policyKeys, structuredAttributes)
	}
}
