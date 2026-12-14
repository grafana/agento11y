package com.grafana.agento11y.sdk;

import io.opentelemetry.api.trace.Span;
import io.opentelemetry.api.trace.StatusCode;
import io.opentelemetry.context.Context;
import io.opentelemetry.context.Scope;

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

    private final Agento11yClient client;
    private final AgentRunStart seed;
    private final Span span;

    private final Object lock = new Object();
    private boolean ended;
    private Throwable callError;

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

    /** Ends the run span. Safe to call multiple times. */
    public void end() {
        Throwable error;
        synchronized (lock) {
            if (ended) {
                return;
            }
            ended = true;
            error = callError;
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
