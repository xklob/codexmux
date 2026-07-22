package relay

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"codexmux/internal/identity"
	"codexmux/internal/state"
)

const (
	HumanSenderID                = "human"
	HumanSenderName              = "human"
	defaultInterval              = 500 * time.Millisecond
	maxConsecutiveDeliveryErrors = 10
	uncertainFailure             = "delivery outcome uncertain after relay interruption; explicit resend required"
)

var (
	ErrEmptyMessage   = errors.New("message is empty after sanitization")
	ErrSelfTarget     = errors.New("an instance cannot send a bridge message to itself")
	ErrTargetInactive = errors.New("target instance is not active")
)

type Store interface {
	List() ([]state.Instance, error)
	Get(string) (state.Instance, error)
	CreateMessage(state.Message) error
	ListMessages(string, ...state.MessageStatus) ([]state.Message, error)
	UpdateMessage(state.Message) error
}

// Terminal is deliberately injected so relay tests and MCP calls never touch a
// real tmux server. CapturePaneRows must return unjoined visible terminal rows
// with SGR escapes preserved for ghost-text recognition.
type Terminal interface {
	CapturePaneRows(context.Context, string, int) (string, error)
	CursorPosition(context.Context, string) (int, int, error)
	PasteAndSubmit(context.Context, string, string) error
}

type Option func(*Service)

func WithClock(clock func() time.Time) Option {
	return func(service *Service) {
		if clock != nil {
			service.now = clock
		}
	}
}

func WithIDGenerator(generator func() (string, error)) Option {
	return func(service *Service) {
		if generator != nil {
			service.newID = generator
		}
	}
}

type Service struct {
	store    Store
	terminal Terminal
	locker   Locker
	now      func() time.Time
	newID    func() (string, error)
}

func New(store Store, terminal Terminal, locker Locker, options ...Option) *Service {
	if locker == nil {
		locker = newMemoryLocker()
	}
	service := &Service{
		store:    store,
		terminal: terminal,
		locker:   locker,
		now:      time.Now,
		newID:    identity.New,
	}
	for _, option := range options {
		option(service)
	}
	return service
}

func (s *Service) ListInstances(ctx context.Context, excludeID string) ([]state.Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || s.store == nil {
		return nil, fmt.Errorf("relay store is nil")
	}
	instances, err := s.store.List()
	if err != nil {
		return nil, fmt.Errorf("list relay instances: %w", err)
	}
	active := make([]state.Instance, 0, len(instances))
	for _, instance := range instances {
		if instance.Active() && instance.ID != excludeID {
			active = append(active, instance)
		}
	}
	sort.SliceStable(active, func(i, j int) bool {
		if active[i].Name == active[j].Name {
			return active[i].ID < active[j].ID
		}
		return active[i].Name < active[j].Name
	})
	return active, nil
}

func (s *Service) SendHuman(ctx context.Context, targetRef, body string) (state.Message, error) {
	return s.send(ctx, HumanSenderID, HumanSenderName, targetRef, body)
}

func (s *Service) SendFrom(ctx context.Context, fromID, targetRef, body string) (state.Message, error) {
	if s == nil || s.store == nil {
		return state.Message{}, fmt.Errorf("relay store is nil")
	}
	sender, err := s.store.Get(fromID)
	if err != nil {
		return state.Message{}, fmt.Errorf("resolve relay sender %q: %w", fromID, err)
	}
	if !sender.Active() {
		return state.Message{}, fmt.Errorf("relay sender %s is not active", sender.Name)
	}
	return s.send(ctx, sender.ID, sender.Name, targetRef, body)
}

func (s *Service) send(ctx context.Context, fromID, fromName, targetRef, body string) (state.Message, error) {
	if err := ctx.Err(); err != nil {
		return state.Message{}, err
	}
	if s == nil || s.store == nil {
		return state.Message{}, fmt.Errorf("relay store is nil")
	}
	body = SanitizeBody(body)
	if strings.TrimSpace(body) == "" {
		return state.Message{}, ErrEmptyMessage
	}
	target, err := s.store.Get(targetRef)
	if err != nil {
		return state.Message{}, fmt.Errorf("resolve relay target %q: %w", targetRef, err)
	}
	if fromID == target.ID {
		return state.Message{}, ErrSelfTarget
	}
	id, err := s.newID()
	if err != nil {
		return state.Message{}, fmt.Errorf("create relay message ID: %w", err)
	}
	now := s.now().UTC()
	message := state.Message{
		SchemaVersion: state.SchemaVersion,
		ID:            id,
		FromID:        fromID,
		FromName:      sanitizeLabel(fromName),
		ToID:          target.ID,
		Body:          body,
		Status:        state.MessageQueued,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if !target.Active() {
		message.Status = state.MessageFailed
		message.Failure = ErrTargetInactive.Error()
	}
	if err := s.store.CreateMessage(message); err != nil {
		return state.Message{}, fmt.Errorf("persist relay message: %w", err)
	}
	// Close the enqueue/exit race: the supervisor may have completed its final
	// inbox sweep after our first target lookup but before this write.
	if message.Status == state.MessageQueued {
		current, currentErr := s.store.Get(target.ID)
		if currentErr != nil {
			failure := "target state became unavailable after enqueue"
			if updateErr := s.markFailed(&message, failure); updateErr != nil {
				return state.Message{}, errors.Join(fmt.Errorf("recheck relay target: %w", currentErr), updateErr)
			}
			return message, nil
		}
		if !current.Active() {
			if updateErr := s.markFailed(&message, ErrTargetInactive.Error()); updateErr != nil {
				return state.Message{}, updateErr
			}
		}
	}
	return message, nil
}

type DeliveryOutcome string

const (
	DeliveryNone       DeliveryOutcome = "none"
	DeliveryDelivered  DeliveryOutcome = "delivered"
	DeliveryDeferred   DeliveryOutcome = "deferred"
	DeliveryFailed     DeliveryOutcome = "failed"
	DeliveryTargetExit DeliveryOutcome = "target_exited"
)

type DeliveryResult struct {
	Outcome DeliveryOutcome
	Message *state.Message
	Reason  string
	Failed  int
}

// DeliverOne attempts only the oldest queued envelope. The target loop calls
// it repeatedly, re-inspecting the composer before every paste so FIFO order
// does not weaken the fail-closed UI guard.
func (s *Service) DeliverOne(ctx context.Context, targetRef string) (result DeliveryResult, err error) {
	if s == nil || s.store == nil {
		return result, fmt.Errorf("relay store is nil")
	}
	target, err := s.store.Get(targetRef)
	if err != nil {
		return result, fmt.Errorf("resolve relay delivery target %q: %w", targetRef, err)
	}
	err = s.locker.WithTargetLock(ctx, target.ID, func() error {
		var inner error
		result, inner = s.deliverOneLocked(ctx, target.ID)
		return inner
	})
	return result, err
}

func (s *Service) deliverOneLocked(ctx context.Context, targetID string) (DeliveryResult, error) {
	target, err := s.store.Get(targetID)
	if err != nil {
		return DeliveryResult{}, fmt.Errorf("reload relay target: %w", err)
	}
	delivering, err := s.store.ListMessages(target.ID, state.MessageDelivering)
	if err != nil {
		return DeliveryResult{}, fmt.Errorf("list claimed relay messages: %w", err)
	}
	sortMessages(delivering)
	recovered, err := s.failMessagesLocked(delivering, uncertainFailure)
	if err != nil {
		return DeliveryResult{}, fmt.Errorf("recover claimed relay messages: %w", err)
	}
	queued, err := s.store.ListMessages(target.ID, state.MessageQueued)
	if err != nil {
		return DeliveryResult{}, fmt.Errorf("list queued relay messages: %w", err)
	}
	if len(queued) == 0 {
		if recovered > 0 {
			return DeliveryResult{Outcome: DeliveryFailed, Reason: uncertainFailure, Failed: recovered}, nil
		}
		return DeliveryResult{Outcome: DeliveryNone}, nil
	}
	sortMessages(queued)
	if !target.Active() {
		failed, failErr := s.failMessagesLocked(queued, ErrTargetInactive.Error())
		return DeliveryResult{Outcome: DeliveryTargetExit, Reason: ErrTargetInactive.Error(), Failed: recovered + failed}, failErr
	}
	message := queued[0]
	safeMessage := message
	safeMessage.Body = SanitizeBody(message.Body)
	if strings.TrimSpace(safeMessage.Body) == "" {
		if err := s.markFailed(&message, ErrEmptyMessage.Error()); err != nil {
			return DeliveryResult{}, err
		}
		return DeliveryResult{Outcome: DeliveryFailed, Message: &message, Reason: ErrEmptyMessage.Error(), Failed: 1}, nil
	}
	if !SupportsCodexVersion(target.CodexVersion) {
		return DeliveryResult{
			Outcome: DeliveryDeferred,
			Message: &message,
			Reason:  "unsupported or unavailable Codex TUI version",
		}, nil
	}
	if s.terminal == nil {
		return DeliveryResult{}, fmt.Errorf("relay terminal is nil")
	}
	tmuxTarget := target.PaneID
	if tmuxTarget == "" {
		tmuxTarget = target.TmuxSession
	}
	if tmuxTarget == "" {
		return DeliveryResult{Outcome: DeliveryDeferred, Message: &message, Reason: "target pane is unavailable"}, nil
	}
	screen, err := s.terminal.CapturePaneRows(ctx, tmuxTarget, 0)
	if err != nil {
		return DeliveryResult{}, fmt.Errorf("inspect target composer: %w", err)
	}
	cursorX, cursorY, err := s.terminal.CursorPosition(ctx, tmuxTarget)
	if err != nil {
		return DeliveryResult{}, fmt.Errorf("inspect target cursor: %w", err)
	}
	confirmedScreen, err := s.terminal.CapturePaneRows(ctx, tmuxTarget, 0)
	if err != nil {
		return DeliveryResult{}, fmt.Errorf("confirm target composer: %w", err)
	}
	if screen != confirmedScreen {
		return DeliveryResult{Outcome: DeliveryDeferred, Message: &message, Reason: "target screen changed during composer inspection"}, nil
	}
	inspection := InspectComposer(screen, cursorX, cursorY)
	if !inspection.Safe() {
		return DeliveryResult{Outcome: DeliveryDeferred, Message: &message, Reason: inspection.Reason}, nil
	}

	// Recheck active state immediately before mutation. A later target exit is
	// reported by PasteAndSubmit and becomes an explicit failed envelope.
	target, err = s.store.Get(target.ID)
	if err != nil {
		return DeliveryResult{}, fmt.Errorf("recheck relay target: %w", err)
	}
	if !target.Active() {
		failed, failErr := s.failMessagesLocked(queued, ErrTargetInactive.Error())
		return DeliveryResult{Outcome: DeliveryTargetExit, Reason: ErrTargetInactive.Error(), Failed: recovered + failed}, failErr
	}

	if err := s.markDelivering(&message); err != nil {
		return DeliveryResult{}, err
	}
	payload := formatDelivery(safeMessage)
	if err := s.terminal.PasteAndSubmit(ctx, tmuxTarget, payload); err != nil {
		failure := sanitizeFailure(err.Error())
		if updateErr := s.markFailed(&message, failure); updateErr != nil {
			return DeliveryResult{}, errors.Join(fmt.Errorf("deliver relay message: %w", err), updateErr)
		}
		return DeliveryResult{Outcome: DeliveryFailed, Message: &message, Reason: failure, Failed: 1}, nil
	}
	if err := s.markDelivered(&message); err != nil {
		failure := sanitizeFailure("delivery outcome uncertain after terminal submit: " + err.Error())
		if updateErr := s.markFailed(&message, failure); updateErr != nil {
			return DeliveryResult{}, errors.Join(err, updateErr)
		}
		return DeliveryResult{Outcome: DeliveryFailed, Message: &message, Reason: failure, Failed: 1}, nil
	}
	return DeliveryResult{Outcome: DeliveryDelivered, Message: &message}, nil
}

func (s *Service) FailQueued(ctx context.Context, targetRef, reason string) (failed int, err error) {
	if s == nil || s.store == nil {
		return 0, fmt.Errorf("relay store is nil")
	}
	target, err := s.store.Get(targetRef)
	if err != nil {
		return 0, fmt.Errorf("resolve relay target %q: %w", targetRef, err)
	}
	err = s.locker.WithTargetLock(ctx, target.ID, func() error {
		queued, listErr := s.store.ListMessages(target.ID, state.MessageQueued, state.MessageDelivering)
		if listErr != nil {
			return listErr
		}
		failed, listErr = s.failMessagesLocked(queued, reason)
		return listErr
	})
	return failed, err
}

func (s *Service) failMessagesLocked(messages []state.Message, reason string) (int, error) {
	reason = sanitizeFailure(reason)
	if reason == "" {
		reason = "relay delivery failed"
	}
	failed := 0
	for i := range messages {
		if err := s.markFailed(&messages[i], reason); err != nil {
			return failed, err
		}
		failed++
	}
	return failed, nil
}

func (s *Service) markDelivered(message *state.Message) error {
	now := s.now().UTC()
	message.Status = state.MessageDelivered
	message.UpdatedAt = now
	message.DeliveredAt = &now
	message.Failure = ""
	if err := s.store.UpdateMessage(*message); err != nil {
		return fmt.Errorf("record delivered relay message: %w", err)
	}
	return nil
}

func (s *Service) markDelivering(message *state.Message) error {
	message.Status = state.MessageDelivering
	message.UpdatedAt = s.now().UTC()
	message.DeliveredAt = nil
	message.Failure = ""
	if err := s.store.UpdateMessage(*message); err != nil {
		return fmt.Errorf("claim relay message for delivery: %w", err)
	}
	return nil
}

func (s *Service) markFailed(message *state.Message, reason string) error {
	message.Status = state.MessageFailed
	message.UpdatedAt = s.now().UTC()
	message.DeliveredAt = nil
	message.Failure = sanitizeFailure(reason)
	if err := s.store.UpdateMessage(*message); err != nil {
		return fmt.Errorf("record failed relay message: %w", err)
	}
	return nil
}

func formatDelivery(message state.Message) string {
	fromID := sanitizeLabel(message.FromID)
	fromName := sanitizeLabel(message.FromName)
	sender := fromName
	if sender == "" {
		sender = fromID
	} else if fromID != "" && fromID != fromName {
		sender = fmt.Sprintf("%s (%s)", fromName, fromID)
	}
	if sender == "" {
		sender = "unknown"
	}
	return fmt.Sprintf("[codexmux message %s from %s]\n%s", sanitizeLabel(message.ID), sender, message.Body)
}

func sortMessages(messages []state.Message) {
	sort.SliceStable(messages, func(i, j int) bool {
		if messages[i].CreatedAt.Equal(messages[j].CreatedAt) {
			return messages[i].ID < messages[j].ID
		}
		return messages[i].CreatedAt.Before(messages[j].CreatedAt)
	})
}

// RunTarget is the supervisor background hook. It intentionally swallows
// transient inspection errors and retries on the next tick; unsafe screens are
// ordinary deferred outcomes, not errors.
func (s *Service) RunTarget(ctx context.Context, targetID string, interval time.Duration) error {
	if interval <= 0 {
		interval = defaultInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	consecutiveErrors := 0
	for {
		result, err := s.DeliverOne(ctx, targetID)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			consecutiveErrors++
			if consecutiveErrors >= maxConsecutiveDeliveryErrors {
				return fmt.Errorf("relay delivery failed %d consecutive times: %w", consecutiveErrors, err)
			}
		} else {
			consecutiveErrors = 0
		}
		if result.Outcome == DeliveryTargetExit {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
