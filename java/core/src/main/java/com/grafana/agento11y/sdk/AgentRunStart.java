package com.grafana.agento11y.sdk;

import java.time.Instant;

/**
 * Seed fields for an agent run span.
 *
 * <p>An agent run is the work an agent does for one input: from its first model call to its final
 * answer, with the tool calls between. Blank fields are read from the context, then from the client
 * configuration, like a generation.</p>
 */
public final class AgentRunStart {
    private String agentName = "";
    private String agentVersion = "";
    private String conversationId = "";
    private Instant startedAt;

    public String getAgentName() {
        return agentName;
    }

    public AgentRunStart setAgentName(String agentName) {
        this.agentName = agentName == null ? "" : agentName;
        return this;
    }

    public String getAgentVersion() {
        return agentVersion;
    }

    public AgentRunStart setAgentVersion(String agentVersion) {
        this.agentVersion = agentVersion == null ? "" : agentVersion;
        return this;
    }

    public String getConversationId() {
        return conversationId;
    }

    public AgentRunStart setConversationId(String conversationId) {
        this.conversationId = conversationId == null ? "" : conversationId;
        return this;
    }

    public Instant getStartedAt() {
        return startedAt;
    }

    public AgentRunStart setStartedAt(Instant startedAt) {
        this.startedAt = startedAt;
        return this;
    }

    AgentRunStart copy() {
        return new AgentRunStart()
                .setAgentName(agentName)
                .setAgentVersion(agentVersion)
                .setConversationId(conversationId)
                .setStartedAt(startedAt);
    }
}
