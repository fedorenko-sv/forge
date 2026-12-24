package qa

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/llm"
)

// judgeSystemPrompt starts with the FORGE_STAGE:judge marker — llm.MockChat
// and cmd/mockllm key their canned fixtures off it (frozen WP-2 contract).
//
// Prompt location note: docs/PLAN.md names `prompts/judge.md`, but go:embed
// cannot cross out of the owning package tree, so — exactly like WP-3's
// stage prompts under internal/activities/prompts — the judge prompt lives
// under internal/qa/prompts (rationale in docs/wps/wp-6-notes.md).
//
//go:embed prompts/judge.md
var judgeSystemPrompt string

// SystemPrompt exposes the embedded judge prompt (marker test).
func SystemPrompt() string { return judgeSystemPrompt }

// JudgeModelName is a config fallback marker when Deps.Cfg has no judge
// model configured; the activity passes cfg.JudgeModel in practice.
const JudgeModelName = "mock-model-vision"

// JudgeDeps wires the judge turn.
type JudgeDeps struct {
	Chat llm.Chat
	// Model is the vision-capable judge model (cfg.JudgeModel).
	Model string
	// WorkspaceRoot resolves evidence FileRefs (rel_path) to on-disk image
	// paths for the ImageRef parts; bytes only ever travel to the provider,
	// never through Temporal (B1).
	WorkspaceRoot string
}

// Ask runs one structured judge turn: criteria + machine observations +
// screenshots (as ImageRef paths) in, domain.QAVerdict out. llm.Structured's
// repair loop handles schema-broken replies (R2); retries belong to the
// workflow. The returned verdict is the MODEL's view — callers must feed it
// through Reconcile before trusting Pass.
func Ask(ctx context.Context, d JudgeDeps, in domain.QAInput, ev *Evidence) (domain.QAVerdict, llm.Usage, error) {
	if d.Chat == nil {
		return domain.QAVerdict{}, llm.Usage{}, fmt.Errorf("qa judge: nil Chat")
	}
	model := d.Model
	if model == "" {
		model = JudgeModelName
	}
	userPrompt, err := userPrompt(in, ev)
	if err != nil {
		return domain.QAVerdict{}, llm.Usage{}, err
	}

	msg := llm.Message{Role: llm.RoleUser, Content: userPrompt}
	for _, s := range ev.Screenshots {
		msg.Images = append(msg.Images, llm.ImageRef{
			Path: filepath.Join(d.WorkspaceRoot, filepath.FromSlash(s.RelPath)),
		})
	}

	var out domain.QAVerdict
	usage, err := llm.Structured(ctx, d.Chat, llm.Request{
		Model: model,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: judgeSystemPrompt},
			msg,
		},
		StageHint: "judge",
	}, &out)
	if err != nil {
		return domain.QAVerdict{}, usage, fmt.Errorf("qa judge: %w", err)
	}
	return out, usage, nil
}

// userPrompt renders the evidence packet for the judge. Deterministic:
// observations come in criterion order, JSON-marshalled (stable bytes).
func userPrompt(in domain.QAInput, ev *Evidence) (string, error) {
	packet := struct {
		BaseURL       string        `json:"base_url"`
		Criteria      []criteriaRow `json:"criteria"`
		Observations  []Observation `json:"observations"`
		ConsoleErrors []string      `json:"console_errors"`
		Screenshots   []string      `json:"screenshots"`
	}{BaseURL: in.BaseURL, ConsoleErrors: ev.ConsoleErrors}
	for _, c := range in.Criteria {
		packet.Criteria = append(packet.Criteria, criteriaRow{ID: c.ID, Text: c.Text, Mandatory: c.Mandatory})
	}
	packet.Observations = ev.Observations
	for _, s := range ev.Screenshots {
		packet.Screenshots = append(packet.Screenshots, s.RelPath)
	}
	body, err := json.MarshalIndent(packet, "", "  ")
	if err != nil {
		return "", fmt.Errorf("qa judge: encode evidence: %w", err)
	}
	var b strings.Builder
	b.WriteString("Критерии приёмки и доказательства авто-обхода (JSON ниже). ")
	b.WriteString("Скриншоты приложены к этому сообщению в том же порядке, что и screenshots[].\n\n")
	b.Write(body)
	b.WriteString("\n\nВынеси вердикт по каждому criterion_id.")
	return b.String(), nil
}

type criteriaRow struct {
	ID        string `json:"id"`
	Text      string `json:"text"`
	Mandatory bool   `json:"mandatory"`
}

// ---------------------------------------------------------------------------
// Payload budget guard (B1): QAReport flies through Temporal — soft 64 KiB.
// ---------------------------------------------------------------------------

// FitBudget trims the report's free-text fields until its JSON form fits
// budget bytes (FileRefs are never dropped — they are the evidence index).
// Returns the number of bytes saved; a report that still exceeds the budget
// after all trims is reported as an error (guards against pathological
// provider output; the activity then fails loudly instead of poisoning the
// workflow history).
func FitBudget(rep *domain.QAReport, budget int) (int, error) {
	size := payloadSize(rep)
	if size <= budget {
		return 0, nil
	}
	orig := size
	for _, noteCap := range []int{600, 200, 60} {
		for i := range rep.Verdict.Checks {
			rep.Verdict.Checks[i].Note = clip(rep.Verdict.Checks[i].Note, noteCap)
		}
		size = payloadSize(rep)
		if size <= budget {
			return orig - size, nil
		}
	}
	rep.Verdict.Summary = clip(rep.Verdict.Summary, 400)
	for len(rep.ConsoleErrors) > 0 {
		size = payloadSize(rep)
		if size <= budget {
			return orig - size, nil
		}
		rep.ConsoleErrors = rep.ConsoleErrors[:len(rep.ConsoleErrors)-1]
	}
	rep.Verdict.Summary = clip(rep.Verdict.Summary, 120)
	for i := range rep.Verdict.Checks {
		rep.Verdict.Checks[i].Note = clip(rep.Verdict.Checks[i].Note, 40)
	}
	size = payloadSize(rep)
	if size > budget {
		return orig - size, fmt.Errorf("qa report still %d bytes over budget %d after trims", size-budget, budget)
	}
	return orig - size, nil
}

func payloadSize(rep *domain.QAReport) int {
	b, err := json.Marshal(rep)
	if err != nil {
		return 1 << 30 // unreachable for the plain-data report; forces trims
	}
	return len(b)
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
