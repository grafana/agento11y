package transcript

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

const (
	maxLineBytes       = 1024 * 1024
	maxTranscriptBytes = 32 * 1024 * 1024
)

type Snapshot struct {
	SessionID       string
	CopilotVersion  string
	Model           string
	ReasoningEffort string
	NativeTurnID    string
	InteractionID   string
	RequestID       string
	MessageID       string
	AssistantText   string
	InputTokens     *int64
	OutputTokens    *int64
	UserPrompt      string
	// Usage totals every session.usage_record in the turn's window (from its
	// user.message to the next one). It is nil when the turn has none.
	Usage *Usage
}

// Usage is the token usage Copilot reports in session.usage_record events,
// summed over the model calls of one turn. Values are passed through as
// reported: Copilot's InputTokens already includes the cache read and write
// tokens, so it is not adjusted here.
type Usage struct {
	InputTokens      *int64
	OutputTokens     *int64
	CacheReadTokens  *int64
	CacheWriteTokens *int64
	ReasoningTokens  *int64
}

func (u *Usage) add(d usageData) {
	u.InputTokens = addTokens(u.InputTokens, d.InputTokens)
	u.OutputTokens = addTokens(u.OutputTokens, d.OutputTokens)
	u.CacheReadTokens = addTokens(u.CacheReadTokens, d.CacheReadTokens)
	u.CacheWriteTokens = addTokens(u.CacheWriteTokens, d.CacheWriteTokens)
	u.ReasoningTokens = addTokens(u.ReasoningTokens, d.ReasoningTokens)
}

// addTokens adds v to total, keeping total nil while no record has reported
// the field so an absent count stays distinct from zero.
func addTokens(total, v *int64) *int64 {
	if v == nil {
		return total
	}
	sum := *v
	if total != nil {
		sum += *total
	}
	return &sum
}

type ReadHint struct {
	TurnID         string
	UserPrompt     string
	UserPromptHash string
}

type line struct {
	ID   string          `json:"id"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

type usageData struct {
	InputTokens      *int64 `json:"inputTokens"`
	OutputTokens     *int64 `json:"outputTokens"`
	CacheReadTokens  *int64 `json:"cacheReadTokens"`
	CacheWriteTokens *int64 `json:"cacheWriteTokens"`
	ReasoningTokens  *int64 `json:"reasoningTokens"`
}

type usageRecordData struct {
	Usage usageData `json:"usage"`
}

type sessionStartData struct {
	SessionID      string `json:"sessionId"`
	CopilotVersion string `json:"copilotVersion"`
}

type sessionModelChangeData struct {
	NewModel          string `json:"newModel"`
	ReasoningEffort   string `json:"reasoningEffort"`
	PreviousReasoning string `json:"previousReasoningEffort"`
}

type userMessageData struct {
	Content       string `json:"content"`
	InteractionID string `json:"interactionId"`
}

type assistantMessageData struct {
	MessageID     string `json:"messageId"`
	Model         string `json:"model"`
	Content       string `json:"content"`
	InteractionID string `json:"interactionId"`
	TurnID        string `json:"turnId"`
	RequestID     string `json:"requestId"`
	InputTokens   *int64 `json:"inputTokens"`
	OutputTokens  *int64 `json:"outputTokens"`
}

func ReadLatestAssistantTurn(path string) (Snapshot, bool, error) {
	return ReadAssistantTurn(path, ReadHint{})
}

func ReadAssistantTurn(path string, hint ReadHint) (Snapshot, bool, error) {
	return readTranscriptSnapshot(path, hint)
}

func readTranscriptSnapshot(path string, hint ReadHint) (Snapshot, bool, error) {
	if strings.TrimSpace(path) == "" {
		return Snapshot{}, false, nil
	}

	var (
		snap                Snapshot
		ok                  bool
		modelByInteraction  = map[string]string{}
		promptByInteraction = map[string]string{}
		// lastUserPrompt tracks the most recent user.message content so an
		// assistant.message can be associated with its prompt even when the
		// transcript carries no interactionId. The Copilot CLI emits
		// interactionId on every message; VS Code's copilot-chat transcript
		// does not, so without this fallback the prompt-hint match (and thus
		// assistant-text recovery) fails for VS Code sessions.
		lastUserPrompt    string
		lastModel         string
		lastReasoning     string
		copilotVersion    string
		sessionID         string
		hintPrompt        = strings.TrimSpace(hint.UserPrompt)
		hintPromptHash    = strings.TrimSpace(hint.UserPromptHash)
		hintInteractionID string
		matched           Snapshot
		matchedOK         bool
		// window numbers each user.message; usage_record events belong to the
		// window they fall in. Reading the whole file on every call keeps the
		// totals idempotent across hook retries, and seenUsage drops an event
		// that appears twice.
		window        int
		usageByWindow = map[int]*Usage{}
		seenUsage     = map[string]bool{}
		snapWindow    int
		matchedWindow int
	)

	err := scanJSONLines(path, func(raw []byte) error {
		var item line
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil
		}
		switch item.Type {
		case "session.start":
			var data sessionStartData
			if err := json.Unmarshal(item.Data, &data); err != nil {
				return nil
			}
			sessionID = strings.TrimSpace(data.SessionID)
			copilotVersion = strings.TrimSpace(data.CopilotVersion)
		case "session.model_change":
			var data sessionModelChangeData
			if err := json.Unmarshal(item.Data, &data); err != nil {
				return nil
			}
			if model := strings.TrimSpace(data.NewModel); model != "" {
				lastModel = model
			}
			if reasoning := strings.TrimSpace(data.ReasoningEffort); reasoning != "" {
				lastReasoning = reasoning
			}
		case "user.message":
			var data userMessageData
			if err := json.Unmarshal(item.Data, &data); err != nil {
				return nil
			}
			prompt := strings.TrimSpace(data.Content)
			interactionID := strings.TrimSpace(data.InteractionID)
			if interactionID != "" {
				promptByInteraction[interactionID] = prompt
			}
			lastUserPrompt = prompt
			window++
			if matchesHintUserMessage(hintPrompt, hintPromptHash, prompt) {
				hintInteractionID = interactionID
				matched = Snapshot{}
				matchedOK = false
			}
		case "session.usage_record":
			var data usageRecordData
			if err := json.Unmarshal(item.Data, &data); err != nil {
				return nil
			}
			if id := strings.TrimSpace(item.ID); id != "" {
				if seenUsage[id] {
					return nil
				}
				seenUsage[id] = true
			}
			if usageByWindow[window] == nil {
				usageByWindow[window] = &Usage{}
			}
			usageByWindow[window].add(data.Usage)
		case "assistant.message":
			var data assistantMessageData
			if err := json.Unmarshal(item.Data, &data); err != nil {
				return nil
			}
			interactionID := strings.TrimSpace(data.InteractionID)
			if interactionID != "" && strings.TrimSpace(data.Model) != "" {
				modelByInteraction[interactionID] = strings.TrimSpace(data.Model)
			}
			candidate := Snapshot{
				SessionID:       sessionID,
				CopilotVersion:  copilotVersion,
				Model:           firstNonEmpty(strings.TrimSpace(data.Model), modelByInteraction[interactionID], lastModel),
				ReasoningEffort: lastReasoning,
				NativeTurnID:    strings.TrimSpace(data.TurnID),
				InteractionID:   interactionID,
				RequestID:       strings.TrimSpace(data.RequestID),
				MessageID:       strings.TrimSpace(data.MessageID),
				AssistantText:   strings.TrimSpace(data.Content),
				InputTokens:     data.InputTokens,
				OutputTokens:    data.OutputTokens,
				UserPrompt:      firstNonEmpty(promptByInteraction[interactionID], lastUserPrompt),
			}
			snap = candidate
			snapWindow = window
			ok = true
			if matchesHintPromptCandidate(hintPrompt, hintPromptHash, hintInteractionID, candidate) {
				matched = candidate
				matchedWindow = window
				matchedOK = true
			}
		}
		return nil
	})
	if err != nil {
		return Snapshot{}, false, err
	}
	if hintPrompt != "" || hintPromptHash != "" {
		if matchedOK {
			snap = matched
			snapWindow = matchedWindow
			ok = true
		} else {
			return Snapshot{}, false, nil
		}
	}
	if !ok {
		return Snapshot{}, false, nil
	}
	snap.Usage = usageByWindow[snapWindow]
	if snap.Model == "" {
		snap.Model = lastModel
	}
	if snap.ReasoningEffort == "" {
		snap.ReasoningEffort = lastReasoning
	}
	if snap.CopilotVersion == "" {
		snap.CopilotVersion = copilotVersion
	}
	if snap.SessionID == "" {
		snap.SessionID = sessionID
	}
	return snap, true, nil
}

func scanJSONLines(path string, visit func(raw []byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	var read int64
	for scanner.Scan() {
		read += int64(len(scanner.Bytes())) + 1
		if read > maxTranscriptBytes {
			return fmt.Errorf("copilot transcript byte budget exceeded")
		}
		if err := visit(scanner.Bytes()); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func PromptHash(prompt string) string {
	trimmed := strings.TrimSpace(prompt)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])
}

func matchesHintUserMessage(hintPrompt, hintPromptHash, prompt string) bool {
	prompt = strings.TrimSpace(prompt)
	if strings.TrimSpace(hintPrompt) != "" && prompt == strings.TrimSpace(hintPrompt) {
		return true
	}
	return strings.TrimSpace(hintPromptHash) != "" && PromptHash(prompt) == strings.TrimSpace(hintPromptHash)
}

func matchesHintPromptCandidate(hintPrompt, hintPromptHash, hintInteractionID string, candidate Snapshot) bool {
	if strings.TrimSpace(hintPrompt) == "" && strings.TrimSpace(hintPromptHash) == "" {
		return false
	}
	if strings.TrimSpace(hintInteractionID) != "" {
		return strings.TrimSpace(candidate.InteractionID) == strings.TrimSpace(hintInteractionID)
	}
	return matchesHintUserMessage(hintPrompt, hintPromptHash, candidate.UserPrompt)
}
