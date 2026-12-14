package com.grafana.agento11y.sdk;

import io.opentelemetry.api.trace.Span;
import io.opentelemetry.api.trace.StatusCode;
import io.opentelemetry.context.Context;
import io.opentelemetry.context.Scope;
import java.time.Duration;

/**
 * Recorder for one agent run.
 *
 * <p>Make the run current with {@link #makeCurrent()} so the run's generations and tool executions
 * are its children and inherit its agent name, agent version, and conversation ID. Only the error's
 * category reaches the span; the message does not.</p>
 */
public final class AgentRunRecorder implements AutoCloseable {
    static final String OPERATION_NAME = "invoke_agent";
    // The error message is never recorded: it can carry the user's input or the model's answer.
    static final String ERROR_TYPE = "agent_run_error";
    // The time, in seconds, a run was paused waiting for a person. Agent Observability leaves it out
    // of the run's active duration.
    static final String SPAN_ATTR_PAUSED_DURATION = "agento11y.agent_run.paused_duration";

    private final Agento11yClient client;
    private final AgentRunStart seed;
    private final Span span;

    private final Object lock = new Object();
    private boolean ended;
    private Throwable callError;
    private Duration pausedDuration = Duration.ZERO;

    AgentRunRecorder(Agento11yClient client, AgentRunStart seed, Span span) {
        this.client = client;
        this.seed = seed;
        this.span = span;
    }

    /**
     * Makes the run span current, with the run's identity in the context.
     *
     * <p>Close the returned {@link Scope} before ending the run, in try-with-resources.</p>
     */
    public Scope makeCurrent() {
        Context context = Agento11yContext.withAgentRunIdentity(
                Context.current().with(span), seed.getAgentName(), seed.getAgentVersion(), seed.getConversationId());
        return context.makeCurrent();
    }

    /** Records that the run failed. */
    public void setCallError(Throwable error) {
        if (error == null) {
            return;
        }
        synchronized (lock) {
            this.callError = error;
        }
    }

    /**
     * Records how long the run was paused waiting for a person, such as for a tool approval.
     *
     * <p>The span keeps the run's real start and end, and
     * {@code agento11y_agent_invocation_duration_seconds} the whole run;
     * {@code agento11y_agent_invocation_active_duration_seconds} leaves the pause out, so it is the time
     * the agent worked. A later call replaces the earlier value; a null, zero, or negative duration
     * records nothing.</p>
     */
    public void setPausedDuration(Duration duration) {
        synchronized (lock) {
            this.pausedDuration = duration == null ? Duration.ZERO : duration;
        }
    }

    /** Ends the run span. Safe to call multiple times. */
    public void end() {
        Throwable error;
        Duration paused;
        synchronized (lock) {
            if (ended) {
                return;
            }
            ended = true;
            error = callError;
            paused = pausedDuration;
        }
        if (!paused.isNegative() && !paused.isZero()) {
            span.setAttribute(SPAN_ATTR_PAUSED_DURATION, paused.toNanos() / 1e9);
        }
        if (error != null) {
            String category = Agento11yClient.errorCategoryFromThrowable(error, true);
            span.setAttribute(Agento11yClient.SPAN_ATTR_ERROR_TYPE, ERROR_TYPE);
            span.setAttribute(Agento11yClient.SPAN_ATTR_ERROR_CATEGORY, category);
            span.setStatus(StatusCode.ERROR, category);
        } else {
            span.setStatus(StatusCode.OK);
        }
        span.end(client.now());
    }

    @Override
    public void close() {
        end();
    }
}
