package transcript

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
}

type ReadHint struct {
	TurnID         string
	UserPrompt     string
	UserPromptHash string
}

type line struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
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
			if matchesHintUserMessage(hintPrompt, hintPromptHash, prompt) {
				hintInteractionID = interactionID
				matched = Snapshot{}
				matchedOK = false
			}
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
			ok = true
			if matchesHintPromptCandidate(hintPrompt, hintPromptHash, hintInteractionID, candidate) {
				matched = candidate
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
			ok = true
		} else {
			return Snapshot{}, false, nil
		}
	}
	if !ok {
		return Snapshot{}, false, nil
	}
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

	r := bufio.NewReaderSize(f, 64*1024)
	var read int64
	for {
		line, consumed, tooLong, err := readLine(r, maxLineBytes)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		// An oversized line still counts against the budget.
		read += consumed
		if read > maxTranscriptBytes {
			return fmt.Errorf("copilot transcript byte budget exceeded")
		}
		if tooLong {
			continue
		}
		if err := visit(line); err != nil {
			return err
		}
	}
}

// readLine returns the next line without its trailing newline, and the bytes
// consumed including the newline. A line longer than max is discarded as it
// streams past, never buffered, and reported through tooLong, so one oversized
// line costs itself and nothing after it. bufio.Scanner cannot do this: its
// ErrTooLong is terminal and abandons the rest of the file. io.EOF is returned
// only when nothing remains; an unterminated final line is still returned.
func readLine(r *bufio.Reader, max int) (line []byte, consumed int64, tooLong bool, err error) {
	var buf []byte
	for {
		chunk, rerr := r.ReadSlice('\n')
		consumed += int64(len(chunk))
		if !tooLong {
			if len(buf)+len(chunk) > max {
				tooLong = true
				buf = nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		if rerr == nil {
			break
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			if consumed == 0 {
				return nil, 0, false, io.EOF
			}
			break
		}
		return nil, consumed, tooLong, rerr
	}
	line = bytes.TrimSuffix(buf, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	return line, consumed, tooLong, nil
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
