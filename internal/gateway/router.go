package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"

	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
)

// CustomIDMatcher reports whether an interaction custom ID matches a route.
type CustomIDMatcher func(customID string) bool

// ExactCustomID matches a single fixed custom ID.
func ExactCustomID(id string) CustomIDMatcher {
	return func(customID string) bool { return customID == id }
}

// PrefixCustomID matches custom IDs in the "<prefix>:" namespace.
func PrefixCustomID(prefix string) CustomIDMatcher {
	p := prefix + ":"
	return func(customID string) bool { return strings.HasPrefix(customID, p) }
}

// ButtonHandler handles a matched button component interaction.
type ButtonHandler func(ctx context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData)

// SelectMenuHandler handles a matched select-menu component interaction.
// data is the general SelectMenuInteractionData interface, which covers
// StringSelectMenuInteractionData as well as user/role/channel/mentionable menus.
type SelectMenuHandler func(ctx context.Context, e *events.ComponentInteractionCreate, data discord.SelectMenuInteractionData)

// ModalHandler handles a matched modal submission interaction.
type ModalHandler func(ctx context.Context, e *events.ModalSubmitInteractionCreate)

// ThreadMessageHandler inspects an incoming guild message before normal
// @mention handling runs. It returns handled=true when the message belongs to
// an active thread workflow and was claimed (suppressing normal mention
// handling), or handled=false to fall through.
type ThreadMessageHandler func(ctx context.Context, guildID string, e *events.MessageCreate) (handled bool)

type buttonRoute struct {
	match  CustomIDMatcher
	handle ButtonHandler
}

type selectMenuRoute struct {
	match  CustomIDMatcher
	handle SelectMenuHandler
}

type modalRoute struct {
	match  CustomIDMatcher
	handle ModalHandler
}

// eventRouter is the typed dispatch table for non-slash Discord events
// (buttons, select menus, modals, and active-thread messages). Routes are
// registered once at startup so adding a new interactive workflow does not
// require editing central dispatchers or messages.go.
type eventRouter struct {
	mu             sync.RWMutex
	buttonRoutes   []buttonRoute
	selectRoutes   []selectMenuRoute
	modalRoutes    []modalRoute
	threadHandlers []ThreadMessageHandler
}

func newEventRouter() *eventRouter {
	return &eventRouter{}
}

// RegisterButton binds a custom-ID matcher to a button handler.
func (r *eventRouter) RegisterButton(match CustomIDMatcher, handle ButtonHandler) {
	if match == nil || handle == nil {
		panic("gateway: button route requires non-nil matcher and handler")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buttonRoutes = append(r.buttonRoutes, buttonRoute{match: match, handle: handle})
}

// RegisterSelectMenu binds a custom-ID matcher to a select-menu handler.
func (r *eventRouter) RegisterSelectMenu(match CustomIDMatcher, handle SelectMenuHandler) {
	if match == nil || handle == nil {
		panic("gateway: select-menu route requires non-nil matcher and handler")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.selectRoutes = append(r.selectRoutes, selectMenuRoute{match: match, handle: handle})
}

// RegisterModal binds a custom-ID matcher to a modal-submit handler.
func (r *eventRouter) RegisterModal(match CustomIDMatcher, handle ModalHandler) {
	if match == nil || handle == nil {
		panic("gateway: modal route requires non-nil matcher and handler")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.modalRoutes = append(r.modalRoutes, modalRoute{match: match, handle: handle})
}

// RegisterThreadMessage appends a thread-message interceptor checked in
// registration order before normal @mention handling.
func (r *eventRouter) RegisterThreadMessage(handle ThreadMessageHandler) {
	if handle == nil {
		panic("gateway: thread message handler must not be nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.threadHandlers = append(r.threadHandlers, handle)
}

func (r *eventRouter) matchButton(customID string) ButtonHandler {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, rt := range r.buttonRoutes {
		if rt.match(customID) {
			return rt.handle
		}
	}
	return nil
}

func (r *eventRouter) matchSelectMenu(customID string) SelectMenuHandler {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, rt := range r.selectRoutes {
		if rt.match(customID) {
			return rt.handle
		}
	}
	return nil
}

func (r *eventRouter) matchModal(customID string) ModalHandler {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, rt := range r.modalRoutes {
		if rt.match(customID) {
			return rt.handle
		}
	}
	return nil
}

// dispatchComponent routes a button or select-menu interaction with uniform
// panic recovery, correlation-ID logging, and the interactionTimeout deadline.
// Unknown custom IDs are a no-op.
func (r *eventRouter) dispatchComponent(baseLog *slog.Logger, e *events.ComponentInteractionCreate) {
	if baseLog == nil {
		baseLog = slog.Default()
	}
	log := baseLog
	defer func() {
		if rec := recover(); rec != nil {
			metrics.PanicsRecovered.WithLabelValues("interaction").Inc()
			log.Error("component handler panicked; recovered",
				"panic", fmt.Sprintf("%v", rec), "stack", string(debug.Stack()))
		}
	}()

	switch data := e.Data.(type) {
	case discord.ButtonInteractionData:
		customID := data.CustomID()
		handler := r.matchButton(customID)
		if handler == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), interactionTimeout)
		defer cancel()
		corrID := logging.NewCorrelationID()
		log = baseLog.With(logging.CorrelationIDField, corrID, "component_kind", "button", "custom_id", customID)
		ctx = logging.WithLogger(logging.WithCorrelationID(ctx, baseLog, corrID), log)
		handler(ctx, e, data)

	case discord.SelectMenuInteractionData:
		customID := data.CustomID()
		handler := r.matchSelectMenu(customID)
		if handler == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), interactionTimeout)
		defer cancel()
		corrID := logging.NewCorrelationID()
		log = baseLog.With(logging.CorrelationIDField, corrID, "component_kind", "select_menu", "custom_id", customID)
		ctx = logging.WithLogger(logging.WithCorrelationID(ctx, baseLog, corrID), log)
		handler(ctx, e, data)
	}
}

// dispatchModal routes a modal submission with uniform panic recovery,
// correlation-ID logging, and the interactionTimeout deadline. Unknown custom
// IDs are a no-op.
func (r *eventRouter) dispatchModal(baseLog *slog.Logger, e *events.ModalSubmitInteractionCreate) {
	if baseLog == nil {
		baseLog = slog.Default()
	}
	log := baseLog
	defer func() {
		if rec := recover(); rec != nil {
			metrics.PanicsRecovered.WithLabelValues("interaction").Inc()
			log.Error("modal handler panicked; recovered",
				"panic", fmt.Sprintf("%v", rec), "stack", string(debug.Stack()))
		}
	}()

	customID := e.Data.CustomID
	handler := r.matchModal(customID)
	if handler == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), interactionTimeout)
	defer cancel()
	corrID := logging.NewCorrelationID()
	log = baseLog.With(logging.CorrelationIDField, corrID, "modal_id", customID)
	ctx = logging.WithLogger(logging.WithCorrelationID(ctx, baseLog, corrID), log)
	handler(ctx, e)
}

// dispatchThreadMessage invokes registered thread-message handlers in order
// until one claims the message. Returns true if a handler handled the message.
func (r *eventRouter) dispatchThreadMessage(ctx context.Context, guildID string, e *events.MessageCreate) bool {
	r.mu.RLock()
	handlers := make([]ThreadMessageHandler, len(r.threadHandlers))
	copy(handlers, r.threadHandlers)
	r.mu.RUnlock()

	for _, h := range handlers {
		if h(ctx, guildID, e) {
			return true
		}
	}
	return false
}

// registerDefaultRoutes wires the built-in component and modal handlers into
// the gateway's event router. Called once from New.
func (g *Gateway) registerDefaultRoutes() {
	g.router.RegisterButton(
		func(id string) bool { _, _, ok := parseReviewCustomID(id); return ok },
		g.handleReviewButtonInteraction,
	)

	g.router.RegisterModal(
		PrefixCustomID(worldAddModalPrefix),
		func(ctx context.Context, e *events.ModalSubmitInteractionCreate) {
			g.handleWorldEntityModalSubmit(ctx, e, false)
		},
	)
	g.router.RegisterModal(
		PrefixCustomID(worldEditModalPrefix),
		func(ctx context.Context, e *events.ModalSubmitInteractionCreate) {
			g.handleWorldEntityModalSubmit(ctx, e, true)
		},
	)
	g.router.RegisterModal(
		ExactCustomID(characterAddModalID),
		g.handleCharacterAddModalSubmit,
	)
	g.router.RegisterModal(
		func(id string) bool {
			verb, _, ok := parseReviewCustomID(id)
			return ok && verb == reviewModal
		},
		g.handleReviewModalSubmit,
	)
	g.router.RegisterButton(
		PrefixCustomID(eventButtonPrefix),
		g.handleEventButton,
	)
	g.router.RegisterButton(
		PrefixCustomID(eventInviteButtonPrefix),
		g.handleEventInviteButton,
	)
	g.router.RegisterSelectMenu(
		PrefixCustomID(eventListComponentPrefix),
		g.handleEventListSelectMenu,
	)
	g.router.RegisterButton(
		PrefixCustomID(eventListComponentPrefix),
		g.handleEventListButton,
	)
	g.router.RegisterButton(
		PrefixCustomID(eventOfferButtonPrefix),
		g.handleEventOfferButton,
	)
	g.router.RegisterButton(
		PrefixCustomID(shopComponentPrefix),
		g.handleShopButton,
	)
	g.router.RegisterSelectMenu(
		PrefixCustomID(shopComponentPrefix),
		g.handleShopSelectMenu,
	)
	g.router.RegisterModal(
		PrefixCustomID(dropSendModalPrefix),
		g.handleDropSendModalSubmit,
	)
	g.router.RegisterButton(
		PrefixCustomID(dropComponentPrefix),
		g.handleDropButton,
	)
	g.router.RegisterSelectMenu(
		PrefixCustomID(dropComponentPrefix),
		g.handleDropSelectMenu,
	)
	g.router.RegisterButton(
		PrefixCustomID(rollComponentPrefix),
		g.handleRollButton,
	)
	g.router.RegisterButton(
		PrefixCustomID(shareComponentPrefix),
		g.handleShareButton,
	)
	g.router.RegisterSelectMenu(
		PrefixCustomID(inspectComponentPrefix),
		g.handleInspectSelectMenu,
	)
	g.router.RegisterButton(
		PrefixCustomID(clockComponentPrefix),
		g.handleClockButton,
	)
	g.router.RegisterSelectMenu(
		PrefixCustomID(clockComponentPrefix),
		g.handleClockSelectMenu,
	)
	g.router.RegisterSelectMenu(
		PrefixCustomID(configComponentPrefix),
		g.handleConfigSelectMenu,
	)
	g.router.RegisterButton(
		PrefixCustomID(configComponentPrefix),
		g.handleConfigButton,
	)
	g.router.RegisterModal(
		PrefixCustomID(configEditModalPrefix),
		g.handleConfigEditModalSubmit,
	)
	g.router.RegisterButton(
		PrefixCustomID(copilotComponentPrefix),
		g.handleCopilotButton,
	)
	g.router.RegisterThreadMessage(g.handleEventThreadMessage)
	g.router.RegisterThreadMessage(g.handleCopilotThreadMessage)
}

func (g *Gateway) logger() *slog.Logger {
	if g.log != nil {
		return g.log
	}
	return slog.Default()
}

// onComponentInteraction dispatches button and select-menu interactions. Runs
// on its own goroutine for the same reason as onInteraction (disgo's
// synchronous, mutex-held dispatch).
func (g *Gateway) onComponentInteraction(e *events.ComponentInteractionCreate) {
	go g.routeComponent(e)
}

func (g *Gateway) routeComponent(e *events.ComponentInteractionCreate) {
	if g.router == nil {
		return
	}
	g.router.dispatchComponent(g.logger(), e)
}

// onModalSubmit handles modal submissions (review-proposal edits, and the
// structured /world and /character forms). Runs on its own goroutine for the
// same reason as onInteraction (disgo's synchronous, mutex-held dispatch).
func (g *Gateway) onModalSubmit(e *events.ModalSubmitInteractionCreate) {
	go g.routeModal(e)
}

func (g *Gateway) routeModal(e *events.ModalSubmitInteractionCreate) {
	if g.router == nil {
		return
	}
	g.router.dispatchModal(g.logger(), e)
}
