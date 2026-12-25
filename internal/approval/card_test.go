package approval

import (
	"strings"
	"testing"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// goldenCardItem: the canonical WP-10 card fixture.
func goldenCardItem() Item {
	return Item{
		ID: "forge-run-t1",
		Request: domain.ApprovalRequest{
			RunID:          "forge-run-t1",
			TaskID:         "t1",
			BaseURL:        "http://host.docker.internal:8095/forge-run-t1/",
			Summary:        "all mandatory criteria hold",
			Brief:          "Лендинг для кафе «Пар»\nОдностраничник: hero, меню, форма брони, контакты.\nТёплая палитра, крупные фото.",
			ScreenshotPath: "qa/00_landing_full.png",
			QAPassed:       2,
			QATotal:        2,
			CostRubles:     4.2,
			Attempts:       9,
		},
	}
}

// TestRenderCardGolden pins the exact phone card layout (WP-10 DoD).
func TestRenderCardGolden(t *testing.T) {
	want := "🛠 Лендинг для кафе «Пар»\n" +
		"\n" +
		"Лендинг для кафе «Пар» Одностраничник: hero, меню, форма брони, контакты. Тёплая палитра, крупные фото.\n" +
		"\n" +
		"QA: 2/2 ✓ · все проверки пройдены\n" +
		"💸 4,20 ₽ · попыток: 9\n" +
		"\n" +
		"👁 Превью: http://crl-ws-25:8095/forge-run-t1/\n" +
		"📋 Очередь: http://crl-ws-25:8091/approvals\n" +
		"\n" +
		"run: forge-run-t1"

	got := RenderCard(goldenCardItem(), "http://crl-ws-25:8095/", "http://crl-ws-25:8091/approvals")
	if got != want {
		t.Errorf("card mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

// Legacy rows (no brief/QA counters) must still render a usable card.
func TestRenderCardLegacyRow(t *testing.T) {
	it := Item{ID: "forge-run-old", Request: domain.ApprovalRequest{
		RunID:   "forge-run-old",
		TaskID:  "old",
		BaseURL: "http://localhost:8095/forge-run-old/",
		Summary: "all mandatory criteria hold",
	}}
	got := RenderCard(it, "http://crl-ws-25:8095/", "http://crl-ws-25:8091/approvals")
	for _, want := range []string{
		"🛠 forge-run-old",                 // brief-less rows anchor on the run id
		"QA: all mandatory criteria hold", // summary passthrough, no counters
		"👁 Превью: http://crl-ws-25:8095/forge-run-old/",
		"📋 Очередь: http://crl-ws-25:8091/approvals",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("legacy card missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "💸") || strings.Contains(got, "попыток") {
		t.Errorf("legacy card must not invent cost/attempts:\n%s", got)
	}
}

// Failed QA shows ✗ and appends the verdict summary tail.
func TestRenderCardQAFailVerdict(t *testing.T) {
	it := goldenCardItem()
	it.Request.QAPassed = 1
	got := RenderCard(it, "", "")
	if !strings.Contains(got, "QA: 1/2 ✗") {
		t.Errorf("fail verdict missing:\n%s", got)
	}
	if !strings.Contains(got, "all mandatory criteria hold") {
		t.Errorf("fail summary tail missing:\n%s", got)
	}
}

// Title budget: first brief line, ~70 chars; body budget ~200 chars.
func TestRenderCardTruncation(t *testing.T) {
	it := goldenCardItem()
	it.Request.Brief = strings.Repeat("я", 100) + "\n" + strings.Repeat("б", 300)
	got := RenderCard(it, "", "")
	lines := strings.Split(got, "\n")
	title := strings.TrimPrefix(lines[0], "🛠 ")
	if n := len([]rune(title)); n != CardTitleMaxLen {
		t.Errorf("title runes=%d, want %d (title=%q)", n, CardTitleMaxLen, title)
	}
	if !strings.HasSuffix(title, "…") {
		t.Errorf("title must end with ellipsis: %q", title)
	}
	body := lines[2]
	if n := len([]rune(body)); n != CardBodyMaxLen {
		t.Errorf("body runes=%d, want %d", n, CardBodyMaxLen)
	}
}

func TestTrimCaption(t *testing.T) {
	long := strings.Repeat("ы", 2000)
	got := TrimCaption(long)
	if n := len([]rune(got)); n != CaptionMaxLen {
		t.Errorf("caption runes=%d, want %d", n, CaptionMaxLen)
	}
	if !strings.HasSuffix(got, "…") {
		t.Error("trimmed caption must end with ellipsis")
	}
	if short := "короткая карточка"; TrimCaption(short) != short {
		t.Error("short caption must pass through untouched")
	}
}

func TestPublicizeURL(t *testing.T) {
	cases := []struct{ raw, base, want string }{
		{"http://host.docker.internal:8095/forge-run-t1/", "http://crl-ws-25:8095/", "http://crl-ws-25:8095/forge-run-t1/"},
		{"http://localhost:8095/r/", "", "http://crl-ws-25:8095/r/"}, // default public host
		{"http://crl-ws-25:8095/r/", "http://crl-ws-25:8095/", "http://crl-ws-25:8095/r/"},
		{"", "http://crl-ws-25:8095/", ""},
		{"not a url", "http://crl-ws-25:8095/", "not a url"},
	}
	for _, c := range cases {
		if got := PublicizeURL(c.raw, c.base); got != c.want {
			t.Errorf("PublicizeURL(%q, %q) = %q, want %q", c.raw, c.base, got, c.want)
		}
	}
}
