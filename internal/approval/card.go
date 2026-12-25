// Approval card rendering (WP-10). Pure functions only — the same code
// renders the Telegram message text and the sendPhoto caption, and unit
// tests pin the exact layout (golden text).
package approval

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// Card layout budgets (Telegram limits in mind: caption <= 1024 chars).
const (
	CardTitleMaxLen   = 70
	CardBodyMaxLen    = 200
	CaptionMaxLen     = 1024
	defaultPublicHost = "crl-ws-25"
)

// RenderCard builds the human-readable approval message for one queue item.
// publicBase (e.g. "http://crl-ws-25:8095/") rewrites the deploy URL host so
// links open from a phone; queueURL links to the web approval queue.
// Empty inputs fall back to defaults — legacy rows stay readable.
func RenderCard(it Item, publicBase, queueURL string) string {
	req := it.Request

	title := cardTitle(req.Brief)
	if title == "" {
		title = req.RunID // legacy rows without brief: keep the old anchor
	}

	var b strings.Builder
	b.WriteString("🛠 " + title + "\n")

	if body := cardBody(req.Brief, title); body != "" {
		b.WriteString("\n" + body + "\n")
	}

	// QA verdict line — Russian, with check counts when available.
	b.WriteString("\n" + qaLine(req) + "\n")
	meta := metaLine(req)
	if meta != "" {
		b.WriteString(meta + "\n")
	}

	if preview := PublicizeURL(req.BaseURL, publicBase); preview != "" {
		b.WriteString("\n👁 Превью: " + preview + "\n")
	}
	if queueURL != "" {
		b.WriteString("📋 Очередь: " + queueURL + "\n")
	}
	if title != req.RunID && req.RunID != "" {
		b.WriteString("\nrun: " + req.RunID)
	}
	return strings.TrimRight(b.String(), "\n")
}

// qaLine: "QA: 2/2 ✓ · все проверки пройдены" (or ✗ + summary tail for fails).
func qaLine(req domain.ApprovalRequest) string {
	if req.QATotal > 0 {
		mark := "✗"
		word := "проверок не пройдено"
		if req.QAPassed == req.QATotal {
			mark = "✓"
			word = "все проверки пройдены"
		}
		line := fmt.Sprintf("QA: %d/%d %s · %s", req.QAPassed, req.QATotal, mark, word)
		if req.QAPassed != req.QATotal && strings.TrimSpace(req.Summary) != "" {
			line += ": " + truncate(strings.TrimSpace(req.Summary), 120)
		}
		return line
	}
	// Legacy row without counters: the raw summary is all we have.
	if s := strings.TrimSpace(req.Summary); s != "" {
		return "QA: " + s
	}
	return "QA: —"
}

// metaLine: "💸 4,20 ₽ · попыток: 9" (parts omitted when unknown).
func metaLine(req domain.ApprovalRequest) string {
	var parts []string
	if req.CostRubles > 0 {
		parts = append(parts, fmt.Sprintf("💸 %s ₽", rubles(req.CostRubles)))
	}
	if req.Attempts > 0 {
		parts = append(parts, fmt.Sprintf("попыток: %d", req.Attempts))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

// rubles formats a cost the RU way: 4.2 -> "4,20".
func rubles(v float64) string {
	return strings.Replace(fmt.Sprintf("%.2f", v), ".", ",", 1)
}

// cardTitle: first non-empty line of the brief, truncated to CardTitleMaxLen.
func cardTitle(brief string) string {
	for _, line := range strings.Split(brief, "\n") {
		if l := collapseSpace(line); l != "" {
			return truncate(l, CardTitleMaxLen)
		}
	}
	return ""
}

// cardBody: brief excerpt (~CardBodyMaxLen), skipped when it would only
// repeat the title (short single-line briefs).
func cardBody(brief, title string) string {
	flat := collapseSpace(strings.ReplaceAll(brief, "\n", " "))
	if flat == "" || flat == title {
		return ""
	}
	return truncate(flat, CardBodyMaxLen)
}

// truncate cuts to max runes, adding an ellipsis when something was dropped.
func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 1 {
		return "…"
	}
	return strings.TrimRight(string(r[:max-1]), " ,;:.") + "…"
}

// collapseSpace squeezes runs of whitespace into single spaces, trimmed.
func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// TrimCaption clamps text to Telegram's 1024-char caption limit on a rune
// boundary (marker "…" kept inside the budget).
func TrimCaption(s string) string {
	return truncate(s, CaptionMaxLen)
}

// PublicizeURL rewrites the host of a deploy URL to the public base
// (WP-10): http://host.docker.internal:8095/<run>/ ->
// http://crl-ws-25:8095/<run>/. Returns raw when inputs are unusable.
func PublicizeURL(raw, publicBase string) string {
	if raw == "" {
		return ""
	}
	if strings.TrimSpace(publicBase) == "" {
		publicBase = "http://" + defaultPublicHost + ":8095/"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	pb, err := url.Parse(strings.TrimSpace(publicBase))
	if err != nil || pb.Host == "" {
		return raw
	}
	if u.Host == pb.Host && u.Scheme == pb.Scheme {
		return raw
	}
	u.Scheme = pb.Scheme
	u.Host = pb.Host
	return u.String()
}
