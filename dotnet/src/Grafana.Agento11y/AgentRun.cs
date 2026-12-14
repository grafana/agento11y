using System.Diagnostics;

namespace Grafana.Agento11y;

/// <summary>
/// Seed fields for an agent run span.
/// </summary>
/// <remarks>
/// An agent run is the work an agent does for one input: from its first model call to its final
/// answer, with the tool calls between. Blank fields are read from the context, then from the
/// client configuration, like a generation.
/// </remarks>
public sealed class AgentRunStart
{
    public string AgentName { get; set; } = string.Empty;
    public string AgentVersion { get; set; } = string.Empty;
    public string ConversationId { get; set; } = string.Empty;
    public DateTimeOffset? StartedAt { get; set; }
}

public sealed partial class Agento11yClient
{
    internal const string AgentRunOperationName = "invoke_agent";
    internal const string SpanAttrRecord = "agento11y.record";

    /// <summary>
    /// Starts an <c>invoke_agent</c> span for one agent run.
    /// </summary>
    /// <remarks>
    /// Until <see cref="AgentRunRecorder.End"/>, the run span is <see cref="Activity.Current"/> and
    /// the run's agent name, agent version, and conversation ID are in the context, so generations
    /// and tool executions started in between are children of the run and inherit its identity. The
    /// span carries no provider, model, or content: Agent Observability does not store it as a
    /// generation, and records the run's duration as
    /// <c>agento11y_agent_invocation_duration_seconds</c>. The span sets
    /// <c>agento11y.record=true</c>, so Grafana Cloud forwards it to Agent Observability.
    /// </remarks>
    public AgentRunRecorder StartAgentRun(AgentRunStart? start = null)
    {
        EnsureNotShutdown();

        var agentName = FirstNonBlank(start?.AgentName, Agento11yContext.AgentNameFromContext(), _config.AgentName);
        var agentVersion = FirstNonBlank(start?.AgentVersion, Agento11yContext.AgentVersionFromContext(), _config.AgentVersion);
        var conversationId = FirstNonBlank(start?.ConversationId, Agento11yContext.ConversationIdFromContext());
        var startedAt = start?.StartedAt is { } explicitStart ? InternalUtils.Utc(explicitStart) : _config.UtcNow!();

        var tags = new List<KeyValuePair<string, object?>>
        {
            new(SpanAttrOperationName, AgentRunOperationName),
            new(SpanAttrRecord, "true"),
            new(SpanAttrSdkName, SdkName),
        };
        if (agentName.Length > 0)
        {
            tags.Add(new(SpanAttrAgentName, agentName));
        }
        if (agentVersion.Length > 0)
        {
            tags.Add(new(SpanAttrAgentVersion, agentVersion));
        }
        if (conversationId.Length > 0)
        {
            tags.Add(new(SpanAttrConversationId, conversationId));
        }

        var activity = _activitySource.StartActivity(
            agentName.Length > 0 ? $"{AgentRunOperationName} {agentName}" : AgentRunOperationName,
            ActivityKind.Internal,
            default(ActivityContext),
            tags: tags,
            links: null,
            startedAt
        );
        if (activity != null)
        {
            ApplyClientTagAttributes(activity);
        }

        var scopes = new List<IDisposable>();
        if (agentName.Length > 0)
        {
            scopes.Add(Agento11yContext.WithAgentName(agentName));
        }
        if (agentVersion.Length > 0)
        {
            scopes.Add(Agento11yContext.WithAgentVersion(agentVersion));
        }
        if (conversationId.Length > 0)
        {
            scopes.Add(Agento11yContext.WithConversationId(conversationId));
        }
        return new AgentRunRecorder(this, activity, scopes);
    }

    private static string FirstNonBlank(params string?[] values)
    {
        foreach (var value in values)
        {
            if (!string.IsNullOrWhiteSpace(value))
            {
                return value!.Trim();
            }
        }
        return string.Empty;
    }
}

/// <summary>
/// Recorder for one agent run. Only the error's category reaches the span; the message does not.
/// </summary>
public sealed class AgentRunRecorder : IDisposable
{
    // The error message is never recorded: it can carry the user's input or the model's answer.
    internal const string ErrorType = "agent_run_error";
    // The time, in seconds, a run was paused waiting for a person. Agent Observability leaves it out
    // of the run's active duration.
    internal const string SpanAttrPausedDuration = "agento11y.agent_run.paused_duration";

    private readonly Agento11yClient _client;
    private readonly Activity? _activity;
    private readonly List<IDisposable> _scopes;

#if NET10_0_OR_GREATER
    private readonly Lock _gate = new();
#else
    private readonly object _gate = new();
#endif

    private bool _ended;
    private Exception? _callError;
    private TimeSpan _pausedDuration;

    internal AgentRunRecorder(Agento11yClient client, Activity? activity, List<IDisposable> scopes)
    {
        _client = client;
        _activity = activity;
        _scopes = scopes;
    }

    /// <summary>Records that the run failed.</summary>
    public void SetCallError(Exception error)
    {
        if (error == null)
        {
            return;
        }

        lock (_gate)
        {
            _callError = error;
        }
    }

    /// <summary>
    /// Records how long the run was paused waiting for a person, such as for a tool approval.
    /// </summary>
    /// <remarks>
    /// The span keeps the run's real start and end, and
    /// <c>agento11y_agent_invocation_duration_seconds</c> the whole run;
    /// <c>agento11y_agent_invocation_active_duration_seconds</c> leaves the pause out, so it is the
    /// time the agent worked. A later call replaces the earlier value; zero or less records nothing.
    /// </remarks>
    public void SetPausedDuration(TimeSpan duration)
    {
        lock (_gate)
        {
            _pausedDuration = duration;
        }
    }

    /// <summary>
    /// Ends the run span and restores the context. Safe to call multiple times.
    /// </summary>
    public void End()
    {
        Exception? callError;
        TimeSpan pausedDuration;
        lock (_gate)
        {
            if (_ended)
            {
                return;
            }

            _ended = true;
            callError = _callError;
            pausedDuration = _pausedDuration;
        }

        if (_activity != null)
        {
            if (pausedDuration > TimeSpan.Zero)
            {
                _activity.SetTag(SpanAttrPausedDuration, pausedDuration.TotalSeconds);
            }
            if (callError != null)
            {
                var category = Agento11yClient.ErrorCategoryFromException(callError, true);
                _activity.SetTag(Agento11yClient.SpanAttrErrorType, ErrorType);
                _activity.SetTag(Agento11yClient.SpanAttrErrorCategory, category);
                _activity.SetStatus(ActivityStatusCode.Error, category);
            }
            else
            {
                _activity.SetStatus(ActivityStatusCode.Ok);
            }

            _activity.SetEndTime(_client._config.UtcNow!().UtcDateTime);
            _activity.Stop();
        }

        for (var i = _scopes.Count - 1; i >= 0; i--)
        {
            _scopes[i].Dispose();
        }
    }

    public void Dispose()
    {
        End();
    }
}
