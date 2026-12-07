using System.ClientModel.Primitives;
using System.Text;
using System.Text.Json;
using Grafana.Agento11y;
using OpenAI.Chat;
using OpenAI.Responses;
using Xunit;

namespace Grafana.Agento11y.OpenAI.Tests;

public sealed class RawJsonSecretRedactionTests
{
    [Fact]
    public async Task ChatCompletions_UnicodeEscapedToolJson_IsRedactedOnExport()
    {
        var grafana = OpenAIRawJsonSecrets.GrafanaCloudToken();
        var projectKey = OpenAIRawJsonSecrets.OpenAiProjectKey();
        var bearer = OpenAIRawJsonSecrets.BearerToken();
        var payload = OpenAIRawJsonSecrets.ToolPayload(grafana, projectKey, bearer);
        var response = ModelReaderWriter.Read<ChatCompletion>(BinaryData.FromString(ChatCompletionJson(payload)))!;
        var messages = new List<ChatMessage>
        {
            new UserChatMessage("lookup"),
            new AssistantChatMessage(
            [
                ChatToolCall.CreateFunctionToolCall("call_prev", "lookup", BinaryData.FromString(payload)),
            ]),
            new ToolChatMessage("call_prev", payload),
        };

        var generation = OpenAIGenerationMapper.ChatCompletionsFromRequestResponse(
            "gpt-5",
            messages,
            null,
            response
        );
        var exported = await ExportAsync(generation);
        OpenAIRawJsonSecrets.AssertGenerationRedacted(exported, grafana, projectKey, bearer);
    }

    [Fact]
    public async Task ChatCompletionsStream_UnicodeEscapedArguments_AreRedactedOnExport()
    {
        var grafana = OpenAIRawJsonSecrets.GrafanaCloudToken();
        var projectKey = OpenAIRawJsonSecrets.OpenAiProjectKey();
        var bearer = OpenAIRawJsonSecrets.BearerToken();
        var payload = OpenAIRawJsonSecrets.ToolPayload(grafana, projectKey, bearer);
        var summary = new OpenAIChatCompletionsStreamSummary();
        summary.Updates.Add(ModelReaderWriter.Read<StreamingChatCompletionUpdate>(
            BinaryData.FromString(ChatStreamJson(payload))
        )!);

        var generation = OpenAIGenerationMapper.ChatCompletionsFromStream(
            "gpt-5",
            [new UserChatMessage("lookup")],
            null,
            summary
        );
        var exported = await ExportAsync(generation);
        OpenAIRawJsonSecrets.AssertGenerationRedacted(exported, grafana, projectKey, bearer);
    }

    [Fact]
    public async Task Responses_UnicodeEscapedToolJson_IsRedactedOnExport()
    {
        var grafana = OpenAIRawJsonSecrets.GrafanaCloudToken();
        var projectKey = OpenAIRawJsonSecrets.OpenAiProjectKey();
        var bearer = OpenAIRawJsonSecrets.BearerToken();
        var payload = OpenAIRawJsonSecrets.ToolPayload(grafana, projectKey, bearer);
        var arguments = JsonSerializer.Serialize(payload);
        var response = ModelReaderWriter.Read<ResponseResult>(BinaryData.FromString(ResponseJson(arguments)))!;
        var input = new List<ResponseItem>
        {
            ResponseItem.CreateUserMessageItem("lookup"),
            ResponseItem.CreateFunctionCallOutputItem("call_prev", payload),
        };

        var generation = OpenAIGenerationMapper.ResponsesFromRequestResponse(
            "gpt-5",
            input,
            null,
            response
        );
        var exported = await ExportAsync(generation);
        OpenAIRawJsonSecrets.AssertGenerationRedacted(exported, grafana, projectKey, bearer);
    }

    [Fact]
    public async Task ResponsesStream_OutputItem_UnicodeEscapedArguments_AreRedactedOnExport()
    {
        var grafana = OpenAIRawJsonSecrets.GrafanaCloudToken();
        var projectKey = OpenAIRawJsonSecrets.OpenAiProjectKey();
        var bearer = OpenAIRawJsonSecrets.BearerToken();
        var payload = OpenAIRawJsonSecrets.ToolPayload(grafana, projectKey, bearer);
        var arguments = JsonSerializer.Serialize(payload);
        var summary = new OpenAIResponsesStreamSummary();
        summary.Events.Add(ModelReaderWriter.Read<StreamingResponseUpdate>(
            BinaryData.FromString(ResponseItemDoneJson(arguments))
        )!);

        var generation = OpenAIGenerationMapper.ResponsesFromStream(
            "gpt-5",
            [ResponseItem.CreateUserMessageItem("lookup")],
            null,
            summary
        );
        var exported = await ExportAsync(generation);
        OpenAIRawJsonSecrets.AssertGenerationRedacted(exported, grafana, projectKey, bearer);
    }

    private static async Task<Generation> ExportAsync(Generation mapped)
    {
        var config = new Agento11yClientConfig
        {
            GenerationSanitizer = SecretRedactionSanitizer.Create(),
            GenerationExport = new GenerationExportConfig
            {
                Protocol = GenerationExportProtocol.None,
                BatchSize = 10,
                QueueSize = 10,
                FlushInterval = TimeSpan.FromHours(1),
            },
        };
        await using var client = new Agento11yClient(config);
        var recorder = client.StartGeneration(new GenerationStart
        {
            Id = "gen-openai-raw",
            Model = new ModelRef { Provider = "openai", Name = "gpt-5" },
        });
        recorder.SetResult(mapped);
        recorder.End();
        return recorder.LastGeneration!;
    }

    private static string ChatCompletionJson(string payload)
    {
        var arguments = JsonSerializer.Serialize(payload);
        return "{"
            + "\"id\":\"chatcmpl_raw\","
            + "\"object\":\"chat.completion\","
            + "\"created\":1,"
            + "\"model\":\"gpt-5\","
            + "\"choices\":[{\"index\":0,\"finish_reason\":\"tool_calls\",\"message\":{\"role\":\"assistant\",\"content\":null,\"tool_calls\":[{"
            + "\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":" + arguments + "}"
            + "}]}}],"
            + "\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}"
            + "}";
    }

    private static string ChatStreamJson(string payload)
    {
        var arguments = JsonSerializer.Serialize(payload);
        return "{"
            + "\"id\":\"chatcmpl_raw\","
            + "\"object\":\"chat.completion.chunk\","
            + "\"created\":1,"
            + "\"model\":\"gpt-5\","
            + "\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{"
            + "\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":" + arguments + "}"
            + "}]}}]"
            + "}";
    }

    private static string ResponseJson(string arguments)
    {
        return "{"
            + "\"id\":\"resp_raw\","
            + "\"created_at\":1,"
            + "\"model\":\"gpt-5\","
            + "\"object\":\"response\","
            + "\"output\":["
            + "{\"id\":\"fc_1\",\"type\":\"function_call\",\"status\":\"completed\",\"call_id\":\"call_1\",\"name\":\"lookup\",\"arguments\":" + arguments + "},"
            + "{\"id\":\"fco_1\",\"type\":\"function_call_output\",\"call_id\":\"call_1\",\"output\":" + arguments + "}"
            + "],"
            + "\"parallel_tool_calls\":false,"
            + "\"tool_choice\":\"auto\","
            + "\"tools\":[],"
            + "\"status\":\"completed\","
            + "\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}"
            + "}";
    }

    private static string ResponseItemDoneJson(string arguments)
    {
        return "{"
            + "\"type\":\"response.output_item.done\","
            + "\"output_index\":0,"
            + "\"sequence_number\":1,"
            + "\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"status\":\"completed\",\"call_id\":\"call_1\",\"name\":\"lookup\",\"arguments\":" + arguments + "}"
            + "}";
    }
}

internal static class OpenAIRawJsonSecrets
{
    public static string GrafanaCloudToken() => "glc_" + new string('a', 26);

    public static string OpenAiProjectKey() => "sk-proj-" + new string('b', 40);

    public static string BearerToken() => new string('c', 30);

    public static string EscapeFirst(string value)
    {
        return "\\u" + ((int)value[0]).ToString("x4") + value[1..];
    }

    public static string ToolPayload(string grafana, string projectKey, string bearer)
    {
        var marker = projectKey.IndexOf('b', StringComparison.Ordinal);
        var escapedProject = projectKey[..marker] + EscapeFirst(projectKey[marker..]);
        return "{"
            + Field("note", EscapeFirst(grafana)) + ","
            + Field("query", escapedProject) + ","
            + Field("header", "Bearer " + EscapeFirst(bearer)) + ","
            + Field("plain", grafana)
            + "}";
    }

    public static void AssertGenerationRedacted(Generation generation, string grafana, string projectKey, string bearer)
    {
        var payloads = new List<byte[]>();
        foreach (var message in generation.Input.Concat(generation.Output))
        {
            foreach (var part in message.Parts)
            {
                if (part.ToolCall?.InputJson is { Length: > 0 })
                {
                    payloads.Add(part.ToolCall.InputJson);
                }

                if (part.ToolResult?.ContentJson is { Length: > 0 })
                {
                    payloads.Add(part.ToolResult.ContentJson);
                }

                if (!string.IsNullOrEmpty(part.ToolResult?.Content))
                {
                    Assert.DoesNotContain(grafana, part.ToolResult.Content, StringComparison.Ordinal);
                    Assert.DoesNotContain(projectKey, part.ToolResult.Content, StringComparison.Ordinal);
                    Assert.DoesNotContain(bearer, part.ToolResult.Content, StringComparison.Ordinal);
                    if (part.ToolResult.Content.StartsWith('{'))
                    {
                        payloads.Add(Encoding.UTF8.GetBytes(part.ToolResult.Content));
                    }
                }
            }
        }

        Assert.NotEmpty(payloads);
        foreach (var payload in payloads)
        {
            var text = Encoding.UTF8.GetString(payload);
            using var document = JsonDocument.Parse(text);
            var decoded = new StringBuilder();
            Collect(document.RootElement, decoded);
            var decodedText = decoded.ToString();
            Assert.DoesNotContain(grafana, decodedText, StringComparison.Ordinal);
            Assert.DoesNotContain(grafana, text, StringComparison.Ordinal);
            Assert.Contains("[REDACTED:grafana-cloud-token]", text, StringComparison.Ordinal);
            if (document.RootElement.ValueKind != JsonValueKind.Object)
            {
                continue;
            }

            Assert.DoesNotContain(projectKey, decodedText, StringComparison.Ordinal);
            Assert.DoesNotContain(bearer, decodedText, StringComparison.Ordinal);
            Assert.DoesNotContain(projectKey, text, StringComparison.Ordinal);
            Assert.DoesNotContain(bearer, text, StringComparison.Ordinal);
            Assert.Contains("[REDACTED:openai-project-key]", text, StringComparison.Ordinal);
            Assert.Contains("[REDACTED:bearer-token]", text, StringComparison.Ordinal);
        }
    }

    private static string Field(string key, string rawValue)
    {
        return JsonSerializer.Serialize(key) + ":\"" + rawValue + "\"";
    }

    private static void Collect(JsonElement element, StringBuilder decoded)
    {
        switch (element.ValueKind)
        {
            case JsonValueKind.Object:
                foreach (var property in element.EnumerateObject())
                {
                    Collect(property.Value, decoded);
                    decoded.Append('\n');
                }
                break;
            case JsonValueKind.Array:
                foreach (var item in element.EnumerateArray())
                {
                    Collect(item, decoded);
                }
                break;
            case JsonValueKind.String:
                decoded.Append(element.GetString());
                break;
        }
    }
}
