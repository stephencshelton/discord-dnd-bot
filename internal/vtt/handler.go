package vtt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
)

type tokenCtxKey struct{}

// bridgeTokenFromContext extracts the authenticated BridgeToken attached by
// the bearer-auth middleware.
func bridgeTokenFromContext(ctx context.Context) (*BridgeToken, bool) {
	tok, ok := ctx.Value(tokenCtxKey{}).(*BridgeToken)
	return tok, ok && tok != nil
}

// corsPreflightMaxAgeSeconds caches browser CORS preflight responses for 10
// minutes (600s), matching Chromium's upper cap while avoiding an extra OPTIONS
// round-trip on every periodic VTT bridge poll.
const corsPreflightMaxAgeSeconds = 600

// HandlerOption configures optional behavior on the VTT bridge HTTP handler.
type HandlerOption func(*handler)

// WithAllowedOrigins enables exact-origin CORS handling for browser-based VTT
// clients. Empty values and the wildcard "*" are ignored so Bearer-authenticated
// endpoints never emit a wildcard Access-Control-Allow-Origin header.
func WithAllowedOrigins(origins []string) HandlerOption {
	return func(h *handler) {
		if len(origins) == 0 {
			return
		}
		if h.allowedOrigins == nil {
			h.allowedOrigins = make(map[string]struct{}, len(origins))
		}
		for _, raw := range origins {
			origin := strings.TrimSpace(raw)
			if origin == "" || origin == "*" {
				continue
			}
			h.allowedOrigins[origin] = struct{}{}
		}
	}
}

type handler struct {
	store          Store
	portraitStore  PortraitStore
	portraitBlobs  PortraitBlobStore
	log            *slog.Logger
	allowedOrigins map[string]struct{}
}

// NewHandler constructs the versioned HTTP/JSON handler for the external VTT
// bridge (/api/vtt/v1/*). Every route requires a valid, non-revoked campaign-
// scoped bearer token.
func NewHandler(store Store, log *slog.Logger, opts ...HandlerOption) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	h := &handler{store: store, log: log}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/vtt/v1/snapshots", h.handleSyncSnapshots)
	mux.HandleFunc("POST /api/vtt/v1/portraits", h.handleSyncPortrait)
	mux.HandleFunc("GET /api/vtt/v1/outbox/pending", h.handleClaimPending)
	mux.HandleFunc("POST /api/vtt/v1/outbox/{id}/ack", h.handleAckMutation)
	return h.corsMiddleware(h.authMiddleware(mux))
}

func (h *handler) corsMiddleware(next http.Handler) http.Handler {
	if len(h.allowedOrigins) == 0 {
		return next
	}
	maxAge := strconv.Itoa(corsPreflightMaxAgeSeconds)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Origin")

		origin := r.Header.Get("Origin")
		_, allowed := h.allowedOrigins[origin]
		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Correlation-ID")
			w.Header().Set("Access-Control-Max-Age", maxAge)
		}

		if r.Method == http.MethodOptions {
			if allowed {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			writeJSONError(w, http.StatusForbidden, "origin not allowed")
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (h *handler) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		corrID := strings.TrimSpace(r.Header.Get("X-Correlation-ID"))
		if corrID == "" {
			corrID = logging.NewCorrelationID()
		}
		ctx := logging.WithCorrelationID(r.Context(), h.log, corrID)
		log := logging.FromContext(ctx, h.log)

		rawToken, ok := parseBearerToken(r.Header.Get("Authorization"))
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "missing or invalid bearer token")
			return
		}

		if h.store == nil {
			log.Error("vtt bridge store is nil")
			writeJSONError(w, http.StatusInternalServerError, "bridge unavailable")
			return
		}

		// Hash immediately; never log rawToken or the Authorization header.
		tok, err := h.store.LookupActiveBridgeToken(ctx, HashToken(rawToken))
		if err != nil {
			if errors.Is(err, ErrNotFound) || errors.Is(err, ErrTokenInvalid) {
				log.Warn("vtt bridge auth rejected", "path", r.URL.Path)
				writeJSONError(w, http.StatusUnauthorized, "invalid or revoked bridge token")
				return
			}
			log.Error("vtt bridge token lookup failed", "err", err)
			writeJSONError(w, http.StatusInternalServerError, "authentication error")
			return
		}
		if tok == nil || tok.RevokedAt != nil {
			log.Warn("vtt bridge auth rejected revoked token", "path", r.URL.Path)
			writeJSONError(w, http.StatusUnauthorized, "invalid or revoked bridge token")
			return
		}

		ctx = logging.WithLogger(ctx, log.With("campaign_id", tok.CampaignID.String(), "token_id", tok.ID.String()))
		ctx = context.WithValue(ctx, tokenCtxKey{}, tok)
		r2 := r.WithContext(ctx)
		next.ServeHTTP(w, r2)
		if r2.Pattern != "" {
			r.Pattern = r2.Pattern
		}
	})
}

func parseBearerToken(header string) (string, bool) {
	fields := strings.Fields(header)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") || fields[1] == "" {
		return "", false
	}
	return fields[1], true
}

type snapshotInput struct {
	ExternalActorID string           `json:"external_actor_id"`
	DiscordUserID   string           `json:"discord_user_id,omitempty"`
	Name            string           `json:"name"`
	ActorType       string           `json:"actor_type,omitempty"`
	Stats           map[string]int   `json:"stats,omitempty"`
	Currencies      map[string]int64 `json:"currencies,omitempty"`
	Inventory       []InventoryItem  `json:"inventory,omitempty"`
	Meters          map[string]int64 `json:"meters,omitempty"`
	Statuses        []string         `json:"statuses,omitempty"`
}

type syncSnapshotsRequest struct {
	Snapshots []snapshotInput `json:"snapshots"`
}

type syncSnapshotsResponse struct {
	Synced    int             `json:"synced"`
	Snapshots []SheetSnapshot `json:"snapshots"`
}

func (h *handler) handleSyncSnapshots(w http.ResponseWriter, r *http.Request) {
	tok, ok := bridgeTokenFromContext(r.Context())
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	log := logging.FromContext(r.Context(), h.log)

	var req syncSnapshotsRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.Snapshots) == 0 {
		writeJSONError(w, http.StatusBadRequest, "snapshots must contain at least one entry")
		return
	}
	if len(req.Snapshots) > MaxSnapshotsPerBatch {
		writeJSONError(w, http.StatusBadRequest,
			fmt.Sprintf("snapshots batch exceeds maximum of %d", MaxSnapshotsPerBatch))
		return
	}

	// Validate the entire batch before mutating state so a malformed entry does
	// not leave a partially-applied batch.
	prepared := make([]SheetSnapshot, 0, len(req.Snapshots))
	for i, in := range req.Snapshots {
		snap := SheetSnapshot{
			CampaignID:      tok.CampaignID,
			ExternalActorID: strings.TrimSpace(in.ExternalActorID),
			DiscordUserID:   strings.TrimSpace(in.DiscordUserID),
			Name:            strings.TrimSpace(in.Name),
			ActorType:       strings.TrimSpace(in.ActorType),
			Stats:           in.Stats,
			Currencies:      in.Currencies,
			Inventory:       in.Inventory,
			Meters:          in.Meters,
			Statuses:        in.Statuses,
		}
		if err := ValidateSnapshot(snap); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("snapshots[%d]: %v", i, err))
			return
		}
		prepared = append(prepared, snap)
	}

	synced := make([]SheetSnapshot, 0, len(prepared))
	for _, snap := range prepared {
		saved, err := h.store.UpsertCharacterSnapshot(r.Context(), snap)
		if err != nil {
			log.Error("upsert character snapshot failed", "actor_id", snap.ExternalActorID, "err", err)
			writeJSONError(w, http.StatusInternalServerError, "failed to store character snapshots")
			return
		}
		synced = append(synced, *saved)
	}

	log.Info("vtt snapshots synced", "count", len(synced))
	writeJSON(w, http.StatusOK, syncSnapshotsResponse{
		Synced:    len(synced),
		Snapshots: synced,
	})
}

type pendingMutationsResponse struct {
	Mutations []Mutation `json:"mutations"`
}

func (h *handler) handleClaimPending(w http.ResponseWriter, r *http.Request) {
	tok, ok := bridgeTokenFromContext(r.Context())
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	log := logging.FromContext(r.Context(), h.log)

	limit := DefaultClaimLimit
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > MaxClaimLimit {
			writeJSONError(w, http.StatusBadRequest,
				fmt.Sprintf("limit must be an integer between 1 and %d", MaxClaimLimit))
			return
		}
		limit = parsed
	}

	mutations, err := h.store.ClaimPendingMutations(r.Context(), tok.CampaignID, limit)
	if err != nil {
		log.Error("claim pending vtt mutations failed", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to claim pending mutations")
		return
	}
	if mutations == nil {
		mutations = []Mutation{}
	}

	writeJSON(w, http.StatusOK, pendingMutationsResponse{Mutations: mutations})
}

type ackMutationRequest struct {
	Status       MutationStatus `json:"status"`
	ErrorMessage string         `json:"error_message,omitempty"`
}

type ackMutationResponse struct {
	Mutation Mutation `json:"mutation"`
}

func (h *handler) handleAckMutation(w http.ResponseWriter, r *http.Request) {
	tok, ok := bridgeTokenFromContext(r.Context())
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	log := logging.FromContext(r.Context(), h.log)

	mutID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid mutation id")
		return
	}

	var req ackMutationRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Status != StatusApplied && req.Status != StatusFailed {
		writeJSONError(w, http.StatusBadRequest, "status must be 'applied' or 'failed'")
		return
	}
	errMsg := truncateRunes(strings.TrimSpace(req.ErrorMessage), MaxErrorMessageLen)

	updated, err := h.store.AckMutation(r.Context(), tok.CampaignID, mutID, req.Status, errMsg)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "mutation not found")
			return
		}
		if errors.Is(err, ErrMutationConflict) {
			writeJSONError(w, http.StatusConflict, "mutation already acknowledged with a different status")
			return
		}
		log.Error("ack vtt mutation failed", "mutation_id", mutID.String(), "err", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to acknowledge mutation")
		return
	}

	log.Info("vtt mutation acknowledged", "mutation_id", mutID.String(), "status", updated.Status)
	writeJSON(w, http.StatusOK, ackMutationResponse{Mutation: *updated})
}

// decodeJSONBody enforces application/json content type, MaxRequestBodyBytes,
// DisallowUnknownFields, and single-value JSON decoding. On error it writes
// the appropriate HTTP error response and returns false.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	return decodeJSONBodyWithLimit(w, r, dst, MaxRequestBodyBytes)
}

func decodeJSONBodyWithLimit(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) bool {
	ct := r.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || mediaType != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return false
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}

	// Reject trailing tokens after the primary JSON object.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeJSONError(w, http.StatusBadRequest, "request body must contain a single JSON object")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// truncateRunes caps s at maxRunes Unicode code points without splitting a
// multi-byte UTF-8 sequence.
func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var count int
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}
