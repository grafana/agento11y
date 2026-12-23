using System.ClientModel.Primitives;
using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using OpenAI.Responses;
using Xunit;

namespace Grafana.Agento11y.OpenAI.Tests;

public sealed class JsonUnicodeRedactionTests
{
    [Fact]
    public void ResponsesMapper_UnicodeEscapedToolJsonIsRedactedBeforeExport()
    {
        var token = "glc_" + new string('a', 24);
        var escaped = Payload(token).ToJsonString().Replace(token, "\\u0067" + token[1..], StringComparison.Ordinal);
        Assert.DoesNotContain(token, escaped);

        var input = new List<ResponseItem>
        {
            ResponseItem.CreateUserMessageItem("look this up"),
            ResponseItem.CreateFunctionCallOutputItem("call-prior", escaped),
        };
        var response = ModelReaderWriter.Read<ResponseResult>(BinaryData.FromString(
            """
            {
              "id": "resp_unicode",
              "created_at": 1,
              "model": "gpt-5",
              "object": "response",
              "output": [
                {
                  "id": "fc_1",
                  "type": "function_call",
                  "call_id": "call-now",
                  "name": "lookup",
                  "arguments":
            """
            + JsonSerializer.Serialize(escaped)
            + """
                }
              ],
              "status": "completed"
            }
            """
        ))!;

        var generation = OpenAIGenerationMapper.ResponsesFromRequestResponse(
            "gpt-5",
            input,
            new CreateResponseOptions(),
            response
        );

        AssertCopies(generation, Payload(token));
        var sanitized = SecretRedactionSanitizer.Create()(generation);
        AssertCopies(sanitized, Payload("[REDACTED:grafana-cloud-token]"));
    }

    private static JsonObject Payload(string value) => new()
    {
        ["note"] = value,
        ["status"] = "ready",
        ["extra"] = new JsonArray(value, "keep", 42, false, null),
        ["nested"] = new JsonObject { ["value"] = "prefix " + value + " suffix", ["label"] = "café" },
    };

    private static void AssertCopies(Generation generation, JsonObject expected)
    {
        var call = generation.Output.SelectMany(message => message.Parts).Single(part => part.ToolCall != null).ToolCall!;
        var prior = generation.Input.SelectMany(message => message.Parts).Single(part => part.ToolResult != null).ToolResult!;
        Assert.Multiple(
            () => AssertPayload("ToolCall.InputJson", Encoding.UTF8.GetString(call.InputJson), expected),
            () => AssertPayload("ToolResult.Content", prior.Content, expected),
            () => AssertPayload("ToolResult.ContentJson", Encoding.UTF8.GetString(prior.ContentJson), expected)
        );
    }

    private static void AssertPayload(string field, string raw, JsonObject expected)
    {
        var actual = JsonNode.Parse(raw);
        // A provider can wrap the tool document in a JSON string.
        while (actual is JsonValue wrapper && wrapper.TryGetValue<string>(out var inner))
        {
            actual = JsonNode.Parse(inner);
        }

        Assert.True(JsonNode.DeepEquals(expected, actual), $"{field}: expected {expected.ToJsonString()}, got {actual?.ToJsonString()}");
    }
}
