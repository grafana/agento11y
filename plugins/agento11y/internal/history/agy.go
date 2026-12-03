package history

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/agy/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
)

// agyImporter reads the CLI transcript once per historical conversation.
// Chunk files, the short transcript and IDE stores contain overlapping data.
type agyImporter struct{}

func init() {
	Register(AgentSpec{ID: AgentAgy, DisplayName: "Google Antigravity CLI"}, func() Importer { return agyImporter{} })
}
func (agyImporter) Roots() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return []string{filepath.Join(home, ".gemini", "antigravity-cli", "brain")}
}
func agySession(path string) string {
	return filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(path))))
}

// Match accepts <uuid>/.system_generated/logs/transcript_full.jsonl under any
// root, so discovery honours overridden roots. The CLI keeps archived copies
// under archive/brain, which would duplicate live conversations.
func (agyImporter) Match(path string) bool {
	logs := filepath.Dir(path)
	generated := filepath.Dir(logs)
	session := filepath.Dir(generated)
	if filepath.Base(path) != "transcript_full.jsonl" || filepath.Base(logs) != "logs" || filepath.Base(generated) != ".system_generated" {
		return false
	}
	if _, err := uuid.Parse(filepath.Base(session)); err != nil {
		return false
	}
	parent := filepath.Dir(session)
	return filepath.Base(parent) != "brain" || filepath.Base(filepath.Dir(parent)) != "archive"
}
func (agyImporter) Preview(ctx context.Context, path string) (SessionPreview, bool, error) {
	if err := ctx.Err(); err != nil {
		return SessionPreview{}, false, err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return SessionPreview{}, false, err
	}
	w, err := ReadPreviewWindows(path, PreviewByteBudget)
	if err != nil {
		return SessionPreview{}, false, err
	}
	id := agySession(path)
	pv := SessionPreview{Agent: AgentAgy, SessionID: id, Title: id, SourcePath: path, SizeBytes: w.Size, LastActivityAt: w.ModTime}
	count := 0
	for _, line := range w.HeadLines() {
		var header struct {
			Type    string    `json:"type"`
			Created time.Time `json:"created_at"`
			Model   string    `json:"model"`
		}
		if json.Unmarshal(line, &header) != nil {
			continue
		}
		if pv.StartedAt.IsZero() {
			pv.StartedAt = header.Created
		}
		if header.Type == "PLANNER_RESPONSE" && strings.TrimSpace(header.Model) != "" && !header.Created.IsZero() {
			count++
		}
	}
	pv.TurnCount, pv.ApproxTurns = w.EstimateTotal(count)
	return pv, !w.Whole || count > 0, nil
}

type agyCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

func (agyImporter) Turns(ctx context.Context, p SessionPreview) iter.Seq2[HistoricalGeneration, error] {
	return func(yield func(HistoricalGeneration, error) bool) {
		f, err := os.Open(p.SourcePath)
		if err != nil {
			yield(HistoricalGeneration{}, err)
			return
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		var pending *HistoricalGeneration
		var prompt string
		for sc.Scan() {
			if err := ctx.Err(); err != nil {
				yield(HistoricalGeneration{}, err)
				return
			}
			if len(bytes.TrimSpace(sc.Bytes())) == 0 {
				continue
			}
			var s transcript.Step[agyCall]
			if err := json.Unmarshal(sc.Bytes(), &s); err != nil {
				// A torn last line must not lose the complete step before it.
				if pending == nil || yield(*pending, nil) {
					yield(HistoricalGeneration{}, err)
				}
				return
			}
			if pending != nil && (!s.Created.Before(pending.Gen.StartedAt) || s.Type == "PLANNER_RESPONSE" || s.Type == "USER_INPUT") {
				// The user's next message says nothing about when the
				// previous step ended, which can be hours earlier.
				if s.Type != "USER_INPUT" && s.Created.After(pending.Gen.StartedAt) {
					pending.Gen.CompletedAt = s.Created
				}
				if !yield(*pending, nil) {
					return
				}
				pending = nil
			}
			switch s.Type {
			case "USER_INPUT":
				prompt = ""
				if body, ok := strings.CutPrefix(s.Content, "<USER_REQUEST>\n"); ok {
					if text, _, ok := strings.Cut(body, "\n</USER_REQUEST>"); ok {
						prompt = text
					}
				}
			case "PLANNER_RESPONSE":
				if strings.TrimSpace(s.Model) == "" || s.Created.IsZero() {
					continue
				}
				// Live capture uses the same generation ID, so a turn sent both
				// ways is one generation.
				ref := SourceRef{Agent: AgentAgy, SessionID: p.SessionID, SourcePath: p.SourcePath, TurnIndex: s.Index, TurnID: strconv.Itoa(s.Index), TurnIDStable: true, SharedGenerationID: transcript.GenerationID(p.SessionID, s.Index)}
				model := s.ModelRef()
				gen := agento11y.Generation{
					ID: ref.GenerationID(), ConversationID: p.SessionID, AgentName: string(AgentAgy),
					Model: model, ResponseModel: model.Name, Usage: s.Usage(), Mode: agento11y.GenerationModeSync,
					OperationName: "generateText", StartedAt: s.Created, CompletedAt: s.Created,
				}
				if prompt != "" {
					gen.Input = []agento11y.Message{agento11y.UserTextMessage(prompt)}
					prompt = ""
				}
				var parts []agento11y.Part
				if s.Content != "" {
					parts = append(parts, agento11y.TextPart(s.Content))
				}
				for i, c := range s.Calls {
					if strings.TrimSpace(c.Name) == "" {
						continue // a nameless call fails validation and drops the turn
					}
					parts = append(parts, agento11y.ToolCallPart(agento11y.ToolCall{ID: fmt.Sprintf("%s-tool-%d", gen.ID, i+1), Name: c.Name, InputJSON: c.Args}))
				}
				if len(parts) > 0 {
					gen.Output = []agento11y.Message{{Role: agento11y.RoleAssistant, Parts: parts}}
				}
				pending = &HistoricalGeneration{Source: ref, Gen: gen, Quality: QualityReport{ApproxCompletedAt: true, ApproxUsage: !hasTokenUsage(gen.Usage)}}
			}
		}
		if err := sc.Err(); err != nil {
			yield(HistoricalGeneration{}, err)
			return
		}
		if pending != nil {
			yield(*pending, nil)
		}
	}
}

// AgyLiveDestination uses the same endpoint and tenant identity as backfill.
func AgyLiveDestination() string { return (Target{}).destination() }
func agyLiveSteps(id string, t Target) (map[int]bool, error) {
	r, _, err := fragmentstore.ReadJSON[transcript.LiveReceipts](transcript.StatePath(id))
	if err != nil || r == nil {
		return nil, err
	}
	return r.Exported[t.destination()], nil
}
