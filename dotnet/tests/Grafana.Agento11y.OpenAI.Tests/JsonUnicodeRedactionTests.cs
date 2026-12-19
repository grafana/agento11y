using System.ClientModel.Primitives;
using System.Text;
using System.Text.Json;
using OpenAI.Responses;
using Xunit;

namespace Grafana.Agento11y.OpenAI.Tests;

public sealed class JsonUnicodeRedactionTests
{
    [Fact]
    public void ResponsesMapper_UnicodeEscapedToolJsonIsRedactedBeforeExport()
    {
        var token = "glc_" + new string('a', 24);
        var escaped = EscapeToken(
            JsonSerializer.Serialize(new Dictionary<string, object>
            {
                ["note"] = token,
                ["extra"] = new object[] { token },
                ["nested"] = new Dictionary<string, object> { ["value"] = token },
            }),
            token
        );
        using (var check = JsonDocument.Parse(escaped))
        {
            Assert.Contains(token, Walk(check.RootElement));
        }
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

        var call = generation.Output.SelectMany(message => message.Parts).First(part => part.ToolCall != null).ToolCall!;
        var prior = generation.Input.SelectMany(message => message.Parts).First(part => part.ToolResult != null).ToolResult!;
        Assert.Contains(token, Walk(JsonDocument.Parse(Encoding.UTF8.GetString(call.InputJson)).RootElement));
        Assert.Contains(token, Walk(JsonDocument.Parse(prior.Content).RootElement));

        var sanitized = SecretRedactionSanitizer.Create()(generation);
        var redactedCall = sanitized.Output.SelectMany(message => message.Parts).First(part => part.ToolCall != null).ToolCall!;
        var redactedPrior = sanitized.Input.SelectMany(message => message.Parts).First(part => part.ToolResult != null).ToolResult!;
        AssertRedacted(redactedCall.InputJson, token);
        AssertRedacted(redactedPrior.Content, token);
        AssertRedacted(redactedPrior.ContentJson, token);
    }

    private static string EscapeToken(string jsonText, string token)
    {
        var text = jsonText;
        var start = 0;
        while (start < text.Length)
        {
            var at = text.IndexOf(token, start, StringComparison.Ordinal);
            if (at < 0)
            {
                break;
            }

            text = text[..at] + "\\u" + ((int)text[at]).ToString("x4") + text[(at + 1)..];
            start = at + 6;
        }

        return text;
    }

    private static void AssertRedacted(byte[] raw, string token)
    {
        AssertRedacted(Encoding.UTF8.GetString(raw), token);
    }

    private static void AssertRedacted(string raw, string token)
    {
        using var parsed = JsonDocument.Parse(raw);
        Assert.DoesNotContain(Walk(parsed.RootElement), decoded => decoded.Contains(token, StringComparison.Ordinal));
        Assert.Contains("[REDACTED:", raw);
    }

    private static List<string> Walk(JsonElement element)
    {
        var found = new List<string>();
        Walk(element, found);
        return found;
    }

    private static void Walk(JsonElement element, List<string> found)
    {
        switch (element.ValueKind)
        {
            case JsonValueKind.String:
                found.Add(element.GetString() ?? "");
                break;
            case JsonValueKind.Array:
                foreach (var entry in element.EnumerateArray())
                {
                    Walk(entry, found);
                }
                break;
            case JsonValueKind.Object:
                foreach (var entry in element.EnumerateObject())
                {
                    Walk(entry.Value, found);
                }
                break;
        }
    }
}
