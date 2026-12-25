// Telegram approval channel (WP-7). Second delivery path for the exact same
// "approval.decided" signal as the web UI; both share approval.Service, so
// R8 (first decision wins, repeats are no-ops) holds across channels.
//
// Layout: TelegramFlow holds ALL decision logic over a small Notifier
// interface (*bot.Bot satisfies it), so unit tests drive it with a fake and
// never touch the network. StartTelegramBot is the thin long-polling shell
// around a flow.
package approval

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// Callback data prefixes. Budget note: Telegram caps callback_data at 64
// bytes, item ids are run ids ("forge-run-<task-id>"), so task ids up to
// ~50 chars fit. WP-1 generates short ids; if that ever changes, hash the
// id here instead.
const (
	CallbackApprovePrefix = "forge:ok:"
	CallbackRejectPrefix  = "forge:no:"
)

// Notifier is the slice of *bot.Bot the flow uses. The compile-time
// assertion below keeps it in sync with the library.
type Notifier interface {
	SendMessage(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error)
	SendPhoto(ctx context.Context, params *bot.SendPhotoParams) (*models.Message, error)
	EditMessageText(ctx context.Context, params *bot.EditMessageTextParams) (*models.Message, error)
	AnswerCallbackQuery(ctx context.Context, params *bot.AnswerCallbackQueryParams) (bool, error)
}

var _ Notifier = (*bot.Bot)(nil)

// CardOpts configures WP-10 card rendering/delivery for a flow: where the
// queue page lives (queue link), which host preview links must carry, and
// the workspace root used to resolve FileRef-relative screenshot paths.
// Zero value = defaults: no queue link, default public host, no photos.
type CardOpts struct {
	PublicBaseURL string // FORGE_PUBLIC_BASE_URL (preview link host rewrite)
	QueueURL      string // full web queue link (config.ApprovalsQueueURL)
	WorkspaceRoot string // absolute WORKSPACE_ROOT (screenshot resolution)
}

// pendingReject tracks one chat waiting to type its reject feedback.
type pendingReject struct {
	itemID string
	msgID  int // approval message to edit after the decision
}

// TelegramFlow maps Telegram updates onto approval.Service calls. One
// outstanding reject-feedback per chat is enough for the demo scale.
type TelegramFlow struct {
	svc     *Service
	api     Notifier
	allowed map[int64]struct{}
	card    CardOpts

	mu      sync.Mutex
	waiting map[int64]pendingReject // chatID -> pending reject
	log     *slog.Logger
}

// NewTelegramFlow builds the handler core. An empty allow-list denies
// everything (safe default); build allowedIDs from TELEGRAM_ALLOWED_CHAT_ID.
// card carries WP-10 rendering options (zero value = safe legacy behavior).
func NewTelegramFlow(svc *Service, api Notifier, allowedChatIDs []int64, log *slog.Logger, card CardOpts) *TelegramFlow {
	if log == nil {
		log = slog.Default()
	}
	allowed := make(map[int64]struct{}, len(allowedChatIDs))
	for _, id := range allowedChatIDs {
		allowed[id] = struct{}{}
	}
	return &TelegramFlow{svc: svc, api: api, allowed: allowed, card: card, waiting: map[int64]pendingReject{}, log: log}
}

// ParseAllowedChatIDs parses TELEGRAM_ALLOWED_CHAT_ID ("123" or "123,456").
func ParseAllowedChatIDs(s string) ([]int64, error) {
	var out []int64
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' }) {
		id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("approval: bad chat id %q in TELEGRAM_ALLOWED_CHAT_ID: %w", part, err)
		}
		out = append(out, id)
	}
	return out, nil
}

// Allowed reports whether the chat may operate the queue.
func (f *TelegramFlow) Allowed(chatID int64) bool {
	_, ok := f.allowed[chatID]
	return ok
}

// Announce sends one pending approval with approve/reject inline buttons.
// WP-10: the card is rendered by RenderCard (title + brief excerpt + RU QA
// verdict + cost/attempts + public preview/queue links). When the run has a
// QA screenshot on disk it goes out as sendPhoto with the card as caption
// (trimmed to 1024 chars); otherwise — and on any photo error — the flow
// falls back to the plain text message, so delivery never depends on files.
func (f *TelegramFlow) Announce(ctx context.Context, chatID int64, it Item) {
	text := RenderCard(it, f.card.PublicBaseURL, f.card.QueueURL)
	buttons := &models.InlineKeyboardMarkup{InlineKeyboard: approvalButtons(it.ID)}

	if data, name, ok := f.screenshot(it); ok {
		msg, err := f.api.SendPhoto(ctx, &bot.SendPhotoParams{
			ChatID:      chatID,
			Photo:       &models.InputFileUpload{Filename: name, Data: bytes.NewReader(data)},
			Caption:     TrimCaption(text),
			ReplyMarkup: buttons,
		})
		if err == nil {
			f.log.Info("telegram card sent", "chat", chatID, "item", it.ID,
				"photo", name, "message_id", msg.ID)
			return
		}
		f.log.Warn("telegram photo send failed, falling back to text",
			"chat", chatID, "item", it.ID, "photo", name, "err", err)
	}

	msg, err := f.api.SendMessage(ctx, &bot.SendMessageParams{
		ChatID:      chatID,
		Text:        text,
		ReplyMarkup: buttons,
	})
	if err != nil {
		f.log.Warn("telegram announce failed", "chat", chatID, "item", it.ID, "err", err)
		return
	}
	f.log.Info("telegram card sent", "chat", chatID, "item", it.ID, "photo", "",
		"message_id", msg.ID)
}

// screenshot loads the QA evidence for a queue item: ScreenshotPath is a
// FileRef.RelPath relative to <WorkspaceRoot>/<run_id>/ (domain contract);
// absolute paths and root-relative paths are also accepted. ok=false when
// the path is empty, unconfigured or the file cannot be read.
func (f *TelegramFlow) screenshot(it Item) (data []byte, name string, ok bool) {
	rel := strings.TrimSpace(it.Request.ScreenshotPath)
	if rel == "" || f.card.WorkspaceRoot == "" {
		return nil, "", false
	}
	var candidates []string
	if filepath.IsAbs(rel) {
		candidates = append(candidates, rel)
	} else {
		candidates = append(candidates,
			filepath.Join(f.card.WorkspaceRoot, it.Request.RunID, rel),
			filepath.Join(f.card.WorkspaceRoot, rel))
	}
	for _, p := range candidates {
		if b, err := os.ReadFile(p); err == nil && len(b) > 0 {
			return b, filepath.Base(p), true
		}
	}
	return nil, "", false
}

// AnnouncePending pushes every pending queue item to one chat (/pending).
func (f *TelegramFlow) AnnouncePending(ctx context.Context, chatID int64) {
	items, err := f.svc.Queue.List(ctx)
	if err != nil {
		f.reply(ctx, chatID, "Очередь недоступна: "+err.Error())
		return
	}
	if len(items) == 0 {
		f.reply(ctx, chatID, "Очередная очередь пуста.")
		return
	}
	for _, it := range items {
		f.Announce(ctx, chatID, it)
	}
}

// HandleCallbackQuery processes inline-button presses ("forge:ok:<id>" /
// "forge:no:<id>").
func (f *TelegramFlow) HandleCallbackQuery(ctx context.Context, cq *models.CallbackQuery) {
	chatID, msgID := callbackChat(cq)
	if !f.Allowed(chatID) {
		f.log.Warn("telegram callback from unlisted chat", "chat", chatID, "user", cq.From.ID)
		_, _ = f.api.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{
			CallbackQueryID: cq.ID, Text: "Этот чат не в белом списке", ShowAlert: true,
		})
		return
	}
	var (
		itemID   string
		approved bool
	)
	switch {
	case strings.HasPrefix(cq.Data, CallbackApprovePrefix):
		itemID, approved = strings.TrimPrefix(cq.Data, CallbackApprovePrefix), true
	case strings.HasPrefix(cq.Data, CallbackRejectPrefix):
		itemID = strings.TrimPrefix(cq.Data, CallbackRejectPrefix)
	default:
		_, _ = f.api.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: cq.ID})
		return
	}
	if itemID == "" {
		_, _ = f.api.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: cq.ID, Text: "Пустой item id", ShowAlert: true})
		return
	}

	if !approved {
		// Reject needs feedback (domain rule), collect it as the next message.
		f.mu.Lock()
		f.waiting[chatID] = pendingReject{itemID: itemID, msgID: msgID}
		f.mu.Unlock()
		_, _ = f.api.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: cq.ID, Text: "Теперь пришлите текст фидбека"})
		f.reply(ctx, chatID, "Что не так с результатом? Пришлите текст фидбека одним сообщением (отмена — /cancel).")
		return
	}

	status, err := f.svc.Decide(ctx, itemID, f.decision(&cq.From, true, ""))
	f.afterDecide(ctx, chatID, msgID, status, err)
}

// HandleMessage processes plain messages: commands, or the feedback text
// when a reject is waiting in this chat.
func (f *TelegramFlow) HandleMessage(ctx context.Context, msg *models.Message) {
	chatID := msg.Chat.ID
	if !f.Allowed(chatID) {
		return // silent drop: not even command help for strangers
	}
	text := strings.TrimSpace(msg.Text)

	f.mu.Lock()
	pending, hasPending := f.waiting[chatID]
	if hasPending && text == "/cancel" {
		delete(f.waiting, chatID)
		hasPending = false
	}
	f.mu.Unlock()

	if hasPending {
		if text == "" {
			f.reply(ctx, chatID, "Фидбек не может быть пустым — пришлите текст или /cancel.")
			return
		}
		status, err := f.svc.Decide(ctx, pending.itemID, f.decision(msg.From, false, text))

		f.afterDecide(ctx, chatID, pending.msgID, status, err)
		return
	}

	switch {
	case text == "/start", text == "/help":
		f.reply(ctx, chatID, "Я — approval-бот Forge. /pending — показать очередь, кнопки под сообщением: ✅ approve, ❌ reject (потребуется фидбек).")
	case text == "/pending":
		f.AnnouncePending(ctx, chatID)
	default:
		f.reply(ctx, chatID, "Непонятно. /pending — очередь approval, /cancel — отменить ввод фидбека.")
	}
}

// ---- internals ----------------------------------------------------------------

func (f *TelegramFlow) decision(from *models.User, approved bool, feedback string) domain.ApprovalDecision {
	by := "telegram:unknown"
	if from != nil {
		by = fmt.Sprintf("telegram:%d", from.ID)
		if from.Username != "" {
			by = "telegram:@" + from.Username
		}
	}
	return domain.ApprovalDecision{Approved: approved, Feedback: feedback, DecidedBy: by}
}

// afterDecide answers the user and strips the buttons on success so the
// same message cannot be pressed twice (queue-side idempotency still wins).
func (f *TelegramFlow) afterDecide(ctx context.Context, chatID int64, msgID int, status DecideStatus, err error) {
	f.mu.Lock()
	delete(f.waiting, chatID)
	f.mu.Unlock()

	switch {
	case err != nil:
		f.reply(ctx, chatID, "Не удалось отправить решение: "+err.Error())
		return
	case status == StatusDecided:
		if msgID != 0 {
			_, _ = f.api.EditMessageText(ctx, &bot.EditMessageTextParams{
				ChatID: chatID, MessageID: msgID,
				Text: "Решение отправлено (approve/reject принят очередью).",
			})
		}
		f.reply(ctx, chatID, "✅ Решение отправлено в workflow.")
	case status == StatusAlreadyDecided:
		f.reply(ctx, chatID, "Это обращение уже решено — сигнал не отправлен (R8).")
	default: // StatusNotPending
		f.reply(ctx, chatID, "Обращение не найдено в очереди (возможно, уже решено через web). Сигнал не отправлен.")
	}
}

func (f *TelegramFlow) reply(ctx context.Context, chatID int64, text string) {
	if _, err := f.api.SendMessage(ctx, &bot.SendMessageParams{ChatID: chatID, Text: text}); err != nil {
		f.log.Warn("telegram reply failed", "chat", chatID, "err", err)
	}
}

// callbackChat extracts chat id + message id from a callback query; both
// fall back to 0 when the original message is inaccessible.
func callbackChat(cq *models.CallbackQuery) (chatID int64, msgID int) {
	if m := cq.Message.Message; m != nil {
		return m.Chat.ID, m.ID
	}
	return cq.From.ID, 0
}

func approvalButtons(itemID string) [][]models.InlineKeyboardButton {
	return [][]models.InlineKeyboardButton{
		{
			{Text: "✅ Approve", CallbackData: CallbackApprovePrefix + itemID, Style: "success"},
			{Text: "❌ Reject", CallbackData: CallbackRejectPrefix + itemID, Style: "danger"},
		},
	}
}

// ---- long-polling shell ---------------------------------------------------------

// TelegramBotConfig carries what the shell needs; the token comes from
// config.Config.TelegramToken and the allow-list from TELEGRAM_ALLOWED_CHAT_ID
// (not in the frozen env map yet — read via os.Getenv by the caller).
// Card (WP-10) configures card rendering: public base URL, queue link,
// workspace root for the QA screenshot photo.
type TelegramBotConfig struct {
	Token          string
	AllowedChatIDs []int64
	Card           CardOpts
}

// StartTelegramBot runs go-telegram/bot long polling until ctx is done
// (blocking). Callbacks under "forge:" go to the flow; every other update
// arrives as a message.
func StartTelegramBot(ctx context.Context, cfg TelegramBotConfig, svc *Service, log *slog.Logger) error {
	if cfg.Token == "" {
		return errors.New("approval: TELEGRAM_BOT_TOKEN is empty, telegram bot disabled")
	}
	if log == nil {
		log = slog.Default()
	}
	// The flow needs the bot as Notifier while the bot needs the flow as
	// handler: break the cycle with a late-bound reference.
	nb := &lateNotifier{}
	flow := NewTelegramFlow(svc, nb, cfg.AllowedChatIDs, log, cfg.Card)
	b, err := bot.New(cfg.Token,
		bot.WithCallbackQueryDataHandler("forge:", bot.MatchTypePrefix,
			func(ctx context.Context, _ *bot.Bot, u *models.Update) {
				if u.CallbackQuery != nil {
					flow.HandleCallbackQuery(ctx, u.CallbackQuery)
				}
			}),
		bot.WithDefaultHandler(func(ctx context.Context, _ *bot.Bot, u *models.Update) {
			if u.Message != nil {
				flow.HandleMessage(ctx, u.Message)
			}
		}),
	)
	if err != nil {
		return fmt.Errorf("approval: telegram bot init: %w", err)
	}
	nb.b = b
	log.Info("telegram bot started (long polling)", "allowed_chats", len(cfg.AllowedChatIDs))

	// WP-10 push model: on startup, re-announce everything still pending so
	// the operator's phone gets the photo cards without asking /pending.
	// Duplicate-safe: afterDecide + R8 keep re-decides harmless.
	go func() {
		items, err := svc.Queue.List(ctx)
		if err != nil {
			log.Warn("startup pending announce: queue list failed", "err", err)
			return
		}
		if len(items) == 0 {
			return
		}
		for _, chatID := range cfg.AllowedChatIDs {
			for _, it := range items {
				flow.Announce(ctx, chatID, it)
			}
		}
	}()

	b.Start(ctx)
	return nil
}

// lateNotifier delegates to the *bot.Bot assigned right after bot.New.
type lateNotifier struct{ b *bot.Bot }

func (n *lateNotifier) SendMessage(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
	return n.b.SendMessage(ctx, p)
}

func (n *lateNotifier) SendPhoto(ctx context.Context, p *bot.SendPhotoParams) (*models.Message, error) {
	return n.b.SendPhoto(ctx, p)
}

func (n *lateNotifier) EditMessageText(ctx context.Context, p *bot.EditMessageTextParams) (*models.Message, error) {
	return n.b.EditMessageText(ctx, p)
}

func (n *lateNotifier) AnswerCallbackQuery(ctx context.Context, p *bot.AnswerCallbackQueryParams) (bool, error) {
	return n.b.AnswerCallbackQuery(ctx, p)
}
