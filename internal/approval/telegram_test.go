package approval

import (
	"context"
	"strings"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/fedorenko-sv/forge/internal/registry"
)

// ---- fake transport -------------------------------------------------------

type fakeNotifier struct {
	sent    []string   // SendMessage texts
	sentTo  []int64    // chat ids of sends
	edits   []string   // EditMessageText texts
	answers []string   // AnswerCallbackQuery alert texts
	buttons [][]string // inline button callback_data rows per send
}

func (f *fakeNotifier) SendMessage(_ context.Context, p *bot.SendMessageParams) (*models.Message, error) {
	f.sent = append(f.sent, p.Text)
	f.sentTo = append(f.sentTo, p.ChatID.(int64))
	if m, ok := p.ReplyMarkup.(*models.InlineKeyboardMarkup); ok {
		var row []string
		for _, r := range m.InlineKeyboard {
			for _, b := range r {
				row = append(row, b.CallbackData)
			}
		}
		f.buttons = append(f.buttons, row)
	} else {
		f.buttons = append(f.buttons, nil)
	}
	return &models.Message{ID: 100 + len(f.sent)}, nil
}

func (f *fakeNotifier) EditMessageText(_ context.Context, p *bot.EditMessageTextParams) (*models.Message, error) {
	f.edits = append(f.edits, p.Text)
	return &models.Message{}, nil
}

func (f *fakeNotifier) AnswerCallbackQuery(_ context.Context, p *bot.AnswerCallbackQueryParams) (bool, error) {
	f.answers = append(f.answers, p.Text)
	return true, nil
}

func (f *fakeNotifier) lastSend(t *testing.T) string {
	t.Helper()
	if len(f.sent) == 0 {
		t.Fatal("no message sent")
	}
	return f.sent[len(f.sent)-1]
}

func (f *fakeNotifier) anySendContains(sub string) bool {
	for _, s := range f.sent {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// ---- fixtures ---------------------------------------------------------------

const opChat int64 = 42

func cb(data string, msgID int) *models.CallbackQuery {
	return &models.CallbackQuery{
		ID:   "cq-1",
		From: models.User{ID: opChat, Username: "op"},
		Message: models.MaybeInaccessibleMessage{
			Type:    models.MaybeInaccessibleMessageTypeMessage,
			Message: &models.Message{ID: msgID, Chat: models.Chat{ID: opChat}},
		},
		Data: data,
	}
}

func msg(chatID int64, text string) *models.Message {
	return &models.Message{
		ID:   7,
		Chat: models.Chat{ID: chatID},
		From: &models.User{ID: chatID, Username: "op"},
		Text: text,
	}
}

// newTestFlow: allowed chat 42, RegistryQueue over registry.Mem with one
// pending request "forge-run-tg".
func newTestFlow(t *testing.T) (*TelegramFlow, *fakeNotifier, *mockSender, string) {
	t.Helper()
	ctx := context.Background()
	q := NewRegistryQueue(registry.NewMem())
	id, err := q.Enqueue(ctx, req("forge-run-tg", "task-tg"))
	if err != nil {
		t.Fatal(err)
	}
	s := &mockSender{}
	api := &fakeNotifier{}
	flow := NewTelegramFlow(NewService(q, s, discardLogger()), api, []int64{opChat}, discardLogger())
	return flow, api, s, id
}

// ---- tests ----------------------------------------------------------------

func TestTelegramApproveButtonDecidesOnce(t *testing.T) {
	ctx := context.Background()
	flow, api, sender, id := newTestFlow(t)

	flow.HandleCallbackQuery(ctx, cb(CallbackApprovePrefix+id, 7))

	if sender.calls() != 1 {
		t.Fatalf("signals=%d want 1", sender.calls())
	}
	sig := sender.last(t)
	if sig.RunID != "forge-run-tg" || !sig.Decision.Approved {
		t.Errorf("signal=%+v", sig)
	}
	if sig.Decision.DecidedBy != "telegram:@op" {
		t.Errorf("decided_by=%q, want attribution to the tg user", sig.Decision.DecidedBy)
	}
	if len(api.edits) != 1 {
		t.Errorf("approval message must be edited once, edits=%v", api.edits)
	}
	if !api.anySendContains("Решение отправлено") {
		t.Errorf("no confirmation, sent=%v", api.sent)
	}
}

func TestTelegramDoubleTapDoesNotResignal(t *testing.T) {
	// Web+tg race / eager double tap (R8): second press must be a no-op.
	ctx := context.Background()
	flow, api, sender, id := newTestFlow(t)

	flow.HandleCallbackQuery(ctx, cb(CallbackApprovePrefix+id, 7))
	flow.HandleCallbackQuery(ctx, cb(CallbackApprovePrefix+id, 7))

	if sender.calls() != 1 {
		t.Fatalf("double tap sent %d signals, want 1", sender.calls())
	}
	if !api.anySendContains("не найдено в очереди") && !api.anySendContains("уже решено") {
		t.Errorf("second tap must explain idempotency, sent=%v", api.sent)
	}
}

func TestTelegramRejectCollectsFeedbackThenDecides(t *testing.T) {
	ctx := context.Background()
	flow, api, sender, id := newTestFlow(t)

	// Free text before pressing a button stays unrelated.
	flow.HandleMessage(ctx, msg(opChat, "просто привет"))
	if sender.calls() != 0 {
		t.Fatal("random chat text must not decide anything")
	}

	// Press ❌ — nothing is sent yet, bot asks for feedback.
	flow.HandleCallbackQuery(ctx, cb(CallbackRejectPrefix+id, 7))
	if sender.calls() != 0 {
		t.Fatal("reject must wait for feedback before signalling")
	}
	if !api.anySendContains("фидбек") {
		t.Fatalf("bot must ask for feedback, sent=%v", api.sent)
	}

	// Operator types the feedback -> reject decision with it, DecidedBy tg.
	flow.HandleMessage(ctx, msg(opChat, "шапка кривая, форма не работает"))
	if sender.calls() != 1 {
		t.Fatalf("signals=%d want 1", sender.calls())
	}
	sig := sender.last(t)
	if sig.Decision.Approved || sig.Decision.Feedback != "шапка кривая, форма не работает" {
		t.Errorf("reject payload=%+v", sig.Decision)
	}
	if !strings.HasPrefix(sig.Decision.DecidedBy, "telegram:") {
		t.Errorf("decided_by=%q", sig.Decision.DecidedBy)
	}

	// Feedback consumed: another message must not fire a second decision.
	flow.HandleMessage(ctx, msg(opChat, "ещё замечание"))
	if sender.calls() != 1 {
		t.Fatalf("stale feedback state re-fired the decision (%d signals)", sender.calls())
	}
}

func TestTelegramRejectCancelKeepsPending(t *testing.T) {
	ctx := context.Background()
	flow, _, sender, id := newTestFlow(t)

	flow.HandleCallbackQuery(ctx, cb(CallbackRejectPrefix+id, 7))
	flow.HandleMessage(ctx, msg(opChat, "/cancel"))
	flow.HandleMessage(ctx, msg(opChat, "текст, который уже не фидбек"))

	if sender.calls() != 0 {
		t.Fatal("cancelled reject must not decide")
	}
	// Item is still pending and approvable afterwards.
	flow.HandleCallbackQuery(ctx, cb(CallbackApprovePrefix+id, 7))
	if sender.calls() != 1 {
		t.Fatalf("approve after cancel failed: %d signals", sender.calls())
	}
}

func TestTelegramWhitelistBlocksStrangers(t *testing.T) {
	ctx := context.Background()
	flow, api, sender, id := newTestFlow(t)

	flow.HandleCallbackQuery(ctx, &models.CallbackQuery{
		ID:   "cq-evil",
		From: models.User{ID: 999, Username: "intruder"},
		Message: models.MaybeInaccessibleMessage{
			Type:    models.MaybeInaccessibleMessageTypeMessage,
			Message: &models.Message{ID: 5, Chat: models.Chat{ID: 999}},
		},
		Data: CallbackApprovePrefix + id,
	})
	if sender.calls() != 0 {
		t.Fatal("unlisted chat must never decide")
	}
	if len(api.answers) != 1 || !strings.Contains(api.answers[0], "не в белом списке") {
		t.Errorf("stranger must get an alert, answers=%v", api.answers)
	}

	flow.HandleMessage(ctx, msg(999, "/pending"))
	if len(api.sentTo) != 0 {
		t.Errorf("stranger messages must be dropped silently, sent=%v", api.sent)
	}
}

func TestTelegramPendingCommandRendersButtons(t *testing.T) {
	ctx := context.Background()
	flow, api, _, id := newTestFlow(t)

	flow.HandleMessage(ctx, msg(opChat, "/pending"))

	if !api.anySendContains("forge-run-tg") {
		t.Fatalf("pending list must name the run, sent=%v", api.sent)
	}
	want := CallbackApprovePrefix + id
	deny := CallbackRejectPrefix + id
	found := false
	for _, row := range api.buttons {
		for _, d := range row {
			if d == want || d == deny {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("approve/reject buttons missing: %v", api.buttons)
	}
	// Callback data must fit Telegram's 64-byte cap (run ids are short but
	// let the test speak if the prefix or id scheme grows).
	if len(want) > 64 {
		t.Fatalf("callback_data too long: %d bytes", len(want))
	}
}

func TestParseAllowedChatIDs(t *testing.T) {
	ids, err := ParseAllowedChatIDs("42")
	if err != nil || len(ids) != 1 || ids[0] != 42 {
		t.Fatalf("single: %v %v", ids, err)
	}
	ids, err = ParseAllowedChatIDs("42, 43;44")
	if err != nil || len(ids) != 3 {
		t.Fatalf("multi: %v %v", ids, err)
	}
	if _, err := ParseAllowedChatIDs("42,oops"); err == nil {
		t.Fatal("garbage must fail loudly (typo = silent deny-all otherwise)")
	}
	if ids, err := ParseAllowedChatIDs(""); err != nil || ids != nil {
		t.Fatalf("empty: %v %v", ids, err)
	}
}
