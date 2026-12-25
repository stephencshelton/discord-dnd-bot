package vtt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// memStore is an in-memory Store implementation used to exercise the VTT bridge
// HTTP handler and reservation semantics without a live PostgreSQL instance.
type memStore struct {
	mu        sync.Mutex
	tokens    map[string]*BridgeToken // keyed by token_hash
	snapshots map[string]*SheetSnapshot
	links     map[string]*ActorLink // keyed by snapshotKey(campaignID, externalActorID)
	mutations map[uuid.UUID]*Mutation
	order     []uuid.UUID
}

func newMemStore() *memStore {
	return &memStore{
		tokens:    make(map[string]*BridgeToken),
		snapshots: make(map[string]*SheetSnapshot),
		links:     make(map[string]*ActorLink),
		mutations: make(map[uuid.UUID]*Mutation),
	}
}

func snapshotKey(campaignID uuid.UUID, actorID string) string {
	return campaignID.String() + "|" + actorID
}

func (m *memStore) CreateBridgeToken(_ context.Context, campaignID uuid.UUID, label, tokenHash string) (*BridgeToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tok := &BridgeToken{
		ID:         uuid.New(),
		CampaignID: campaignID,
		Label:      label,
		TokenHash:  tokenHash,
		CreatedAt:  time.Now().UTC(),
	}
	m.tokens[tokenHash] = tok
	cp := *tok
	return &cp, nil
}

func (m *memStore) RevokeBridgeToken(_ context.Context, campaignID, tokenID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, tok := range m.tokens {
		if tok.ID == tokenID && tok.CampaignID == campaignID && tok.RevokedAt == nil {
			now := time.Now().UTC()
			tok.RevokedAt = &now
			return nil
		}
	}
	return ErrNotFound
}

func (m *memStore) LookupActiveBridgeToken(_ context.Context, tokenHash string) (*BridgeToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tok, ok := m.tokens[tokenHash]
	if !ok || tok.RevokedAt != nil {
		return nil, ErrNotFound
	}
	now := time.Now().UTC()
	tok.LastUsedAt = &now
	cp := *tok
	return &cp, nil
}

func (m *memStore) ListBridgeTokens(_ context.Context, campaignID uuid.UUID) ([]BridgeToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []BridgeToken
	for _, tok := range m.tokens {
		if tok.CampaignID == campaignID {
			out = append(out, *tok)
		}
	}
	return out, nil
}

func (m *memStore) UpsertCharacterSnapshot(_ context.Context, snap SheetSnapshot) (*SheetSnapshot, error) {
	if err := ValidateSnapshot(snap); err != nil {
		return nil, err
	}
	snap.DiscordUserID = strings.TrimSpace(snap.DiscordUserID)
	snap.ActorType = strings.TrimSpace(snap.ActorType)
	m.mu.Lock()
	defer m.mu.Unlock()
	k := snapshotKey(snap.CampaignID, snap.ExternalActorID)
	now := time.Now().UTC()
	if existing, ok := m.snapshots[k]; ok {
		snap.ID = existing.ID
		snap.Version = existing.Version + 1
		if snap.DiscordUserID == "" {
			snap.DiscordUserID = existing.DiscordUserID
		}
		if snap.ActorType == "" {
			snap.ActorType = existing.ActorType
		}
	} else {
		snap.ID = uuid.New()
		snap.Version = 1
	}
	snap.SyncedAt = now
	cp := snap
	m.snapshots[k] = &cp
	out := cp
	return &out, nil
}

func (m *memStore) GetCharacterSnapshotByActor(_ context.Context, campaignID uuid.UUID, externalActorID string) (*SheetSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	snap, ok := m.snapshots[snapshotKey(campaignID, externalActorID)]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *snap
	return &cp, nil
}

func (m *memStore) GetCharacterSnapshotByUser(_ context.Context, campaignID uuid.UUID, discordUserID string) (*SheetSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var bestLink *ActorLink
	var bestLinkedSnap *SheetSnapshot
	for _, link := range m.links {
		if link.CampaignID != campaignID || link.DiscordUserID != discordUserID {
			continue
		}
		snap, ok := m.snapshots[snapshotKey(campaignID, link.ExternalActorID)]
		if !ok {
			continue
		}
		if bestLink == nil ||
			(link.IsPrimary && !bestLink.IsPrimary) ||
			(link.IsPrimary == bestLink.IsPrimary && link.UpdatedAt.After(bestLink.UpdatedAt)) {
			bestLink = link
			bestLinkedSnap = snap
		}
	}
	if bestLinkedSnap != nil {
		cp := *bestLinkedSnap
		cp.DiscordUserID = bestLink.DiscordUserID
		return &cp, nil
	}

	var best *SheetSnapshot
	for _, snap := range m.snapshots {
		if snap.CampaignID == campaignID && snap.DiscordUserID == discordUserID {
			if _, explicitlyLinked := m.links[snapshotKey(campaignID, snap.ExternalActorID)]; explicitlyLinked {
				continue
			}
			if best == nil || snap.SyncedAt.After(best.SyncedAt) {
				best = snap
			}
		}
	}
	if best == nil {
		return nil, ErrNotFound
	}
	cp := *best
	return &cp, nil
}

func (m *memStore) ListCharacterSnapshots(_ context.Context, campaignID uuid.UUID) ([]SheetSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []SheetSnapshot
	for _, snap := range m.snapshots {
		if snap.CampaignID == campaignID {
			out = append(out, *snap)
		}
	}
	return out, nil
}

func (m *memStore) UpsertVTTActorLink(_ context.Context, link ActorLink) (*ActorLink, error) {
	link.ExternalActorID = strings.TrimSpace(link.ExternalActorID)
	link.DiscordUserID = strings.TrimSpace(link.DiscordUserID)
	if err := ValidateActorLink(link); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	if link.IsPrimary {
		for _, existing := range m.links {
			if existing.CampaignID == link.CampaignID &&
				existing.DiscordUserID == link.DiscordUserID &&
				existing.ExternalActorID != link.ExternalActorID &&
				existing.IsPrimary {
				existing.IsPrimary = false
				existing.UpdatedAt = now
			}
		}
	}
	link.UpdatedAt = now
	cp := link
	m.links[snapshotKey(link.CampaignID, link.ExternalActorID)] = &cp
	out := cp
	return &out, nil
}

func (m *memStore) DeleteVTTActorLink(_ context.Context, campaignID uuid.UUID, externalActorID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := snapshotKey(campaignID, strings.TrimSpace(externalActorID))
	if _, ok := m.links[k]; !ok {
		return ErrNotFound
	}
	delete(m.links, k)
	return nil
}

func (m *memStore) ListVTTActorLinks(_ context.Context, campaignID uuid.UUID) ([]ActorLink, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ActorLink
	for _, l := range m.links {
		if l.CampaignID == campaignID {
			out = append(out, *l)
		}
	}
	return out, nil
}

func (m *memStore) ListVTTActorsWithLinks(_ context.Context, campaignID uuid.UUID) ([]ActorWithLink, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ActorWithLink
	for k, snap := range m.snapshots {
		if snap.CampaignID != campaignID {
			continue
		}
		entry := ActorWithLink{Snapshot: *snap}
		if l, ok := m.links[k]; ok {
			cp := *l
			entry.Link = &cp
		}
		out = append(out, entry)
	}
	return out, nil
}

func (m *memStore) ListPendingOutboxByActor(_ context.Context, campaignID uuid.UUID, externalActorID string) ([]Mutation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Mutation
	for _, id := range m.order {
		mut := m.mutations[id]
		if mut.CampaignID == campaignID &&
			mut.ExternalActorID == externalActorID &&
			(mut.Status == StatusPending || mut.Status == StatusDispatched) {
			out = append(out, *mut)
		}
	}
	return out, nil
}

func (m *memStore) findByIdempotencyLocked(campaignID uuid.UUID, key string) *Mutation {
	for _, mut := range m.mutations {
		if mut.CampaignID == campaignID && mut.IdempotencyKey == key {
			return mut
		}
	}
	return nil
}

func (m *memStore) EnqueueMutation(_ context.Context, mut Mutation) (*Mutation, error) {
	if err := ValidateMutation(mut); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing := m.findByIdempotencyLocked(mut.CampaignID, mut.IdempotencyKey); existing != nil {
		cp := *existing
		return &cp, nil
	}
	mut.ID = uuid.New()
	mut.Status = StatusPending
	mut.CreatedAt = time.Now().UTC()
	cp := mut
	m.mutations[mut.ID] = &cp
	m.order = append(m.order, mut.ID)
	out := cp
	return &out, nil
}

func (m *memStore) EnqueueCurrencySpend(_ context.Context, mut Mutation) (*Mutation, error) {
	if mut.Kind != MutationAdjustCurrency || mut.CurrencyDelta >= 0 {
		return nil, ErrInvalidInput
	}
	if err := ValidateMutation(mut); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing := m.findByIdempotencyLocked(mut.CampaignID, mut.IdempotencyKey); existing != nil {
		cp := *existing
		return &cp, nil
	}
	snap, ok := m.snapshots[snapshotKey(mut.CampaignID, mut.ExternalActorID)]
	if !ok {
		return nil, ErrNotFound
	}
	balance := snap.Currencies[mut.CurrencyKey]
	var pendingDebits int64
	for _, existing := range m.mutations {
		if existing.CampaignID == mut.CampaignID &&
			existing.ExternalActorID == mut.ExternalActorID &&
			existing.CurrencyKey == mut.CurrencyKey &&
			(existing.Status == StatusPending || existing.Status == StatusDispatched) &&
			existing.CurrencyDelta < 0 {
			pendingDebits += existing.CurrencyDelta
		}
	}
	avail := AvailableCurrency(balance, pendingDebits)
	if avail+mut.CurrencyDelta < 0 {
		return nil, fmt.Errorf("%w: available %d, delta %d", ErrInsufficientFunds, avail, mut.CurrencyDelta)
	}
	mut.ID = uuid.New()
	mut.Status = StatusPending
	mut.CreatedAt = time.Now().UTC()
	cp := mut
	m.mutations[mut.ID] = &cp
	m.order = append(m.order, mut.ID)
	out := cp
	return &out, nil
}

func (m *memStore) ClaimPendingMutations(_ context.Context, campaignID uuid.UUID, limit int) ([]Mutation, error) {
	if limit <= 0 {
		limit = DefaultClaimLimit
	}
	if limit > MaxClaimLimit {
		limit = MaxClaimLimit
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Mutation
	now := time.Now().UTC()
	for _, id := range m.order {
		if len(out) >= limit {
			break
		}
		mut := m.mutations[id]
		if mut.CampaignID == campaignID && mut.Status == StatusPending {
			mut.Status = StatusDispatched
			mut.DispatchedAt = &now
			out = append(out, *mut)
		}
	}
	return out, nil
}

func (m *memStore) AckMutation(_ context.Context, campaignID, mutationID uuid.UUID, status MutationStatus, errMsg string) (*Mutation, error) {
	if status != StatusApplied && status != StatusFailed {
		return nil, ErrInvalidInput
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	mut, ok := m.mutations[mutationID]
	if !ok || mut.CampaignID != campaignID {
		return nil, ErrNotFound
	}
	if mut.Status == StatusApplied || mut.Status == StatusFailed {
		if mut.Status == status {
			cp := *mut
			return &cp, nil
		}
		return nil, fmt.Errorf("%w: already %s", ErrMutationConflict, mut.Status)
	}
	mut.Status = status
	mut.ErrorMessage = errMsg
	if status == StatusApplied {
		now := time.Now().UTC()
		mut.AppliedAt = &now
	} else {
		mut.AppliedAt = nil
	}
	cp := *mut
	return &cp, nil
}

// TestTokenGenerationAndHashing verifies tokens have 256-bit hex entropy,
// deterministic SHA-256 digests, and unique values across calls.
func TestTokenGenerationAndHashing(t *testing.T) {
	raw1, hash1, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken() err = %v", err)
	}
	raw2, hash2, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken() second call err = %v", err)
	}

	if len(raw1) != TokenByteLength*2 {
		t.Errorf("raw token hex len = %d, want %d", len(raw1), TokenByteLength*2)
	}
	if len(hash1) != 64 {
		t.Errorf("sha256 hex len = %d, want 64", len(hash1))
	}
	if raw1 == hash1 {
		t.Error("raw token must not equal its hash")
	}
	if HashToken(raw1) != hash1 {
		t.Errorf("HashToken(raw1) = %q, want %q", HashToken(raw1), hash1)
	}
	if raw1 == raw2 || hash1 == hash2 {
		t.Error("consecutive GenerateToken calls must produce distinct tokens")
	}
}

// TestAvailableCurrency verifies offline reservation math: negative pending
// deltas reduce spendable balance, while positive pending credits are ignored
// until confirmed by a synced VTT snapshot.
func TestAvailableCurrency(t *testing.T) {
	cases := []struct {
		name         string
		balance      int64
		pendingDelta int64
		want         int64
	}{
		{name: "no pending", balance: 100, pendingDelta: 0, want: 100},
		{name: "pending debit reserves funds", balance: 100, pendingDelta: -35, want: 65},
		{name: "exact reservation exhausts balance", balance: 100, pendingDelta: -100, want: 0},
		{name: "over-reserved balance goes negative", balance: 50, pendingDelta: -80, want: -30},
		{name: "positive pending credit ignored", balance: 100, pendingDelta: 50, want: 100},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := AvailableCurrency(tc.balance, tc.pendingDelta); got != tc.want {
				t.Errorf("AvailableCurrency(%d, %d) = %d, want %d", tc.balance, tc.pendingDelta, got, tc.want)
			}
		})
	}
}

// TestValidateMutation protects kind-specific payload invariants across all
// supported system-agnostic mutation kinds.
func TestValidateMutation(t *testing.T) {
	valid := []Mutation{
		{ExternalActorID: "a1", IdempotencyKey: "k1", Kind: MutationAdjustCurrency, CurrencyKey: "gp", CurrencyDelta: -10},
		{ExternalActorID: "a1", IdempotencyKey: "k2", Kind: MutationGrantItem, Payload: map[string]any{"name": "Healing Potion", "quantity": 1}},
		{ExternalActorID: "a1", IdempotencyKey: "k3", Kind: MutationRemoveItem, Payload: map[string]any{"name": "Torch"}},
		{ExternalActorID: "a1", IdempotencyKey: "k3u", Kind: MutationUseItem, Payload: map[string]any{"name": "Greater Healing Potion", "quantity": 1}},
		{ExternalActorID: "a1", IdempotencyKey: "k3r", Kind: MutationUseItem, Payload: map[string]any{"item_ref": "item.healing_potion", "quantity": 2}},
		{ExternalActorID: "a1", IdempotencyKey: "k4", Kind: MutationAdjustMeter, Payload: map[string]any{"meter": "hp", "delta": -5}},
		{ExternalActorID: "a1", IdempotencyKey: "k5", Kind: MutationApplyStatus, Payload: map[string]any{"status": "poisoned"}},
	}
	for _, m := range valid {
		if err := ValidateMutation(m); err != nil {
			t.Errorf("ValidateMutation(%s) unexpected error: %v", m.Kind, err)
		}
	}

	invalid := []Mutation{
		{ExternalActorID: "", IdempotencyKey: "k1", Kind: MutationAdjustCurrency, CurrencyKey: "gp", CurrencyDelta: -1},
		{ExternalActorID: "a1", IdempotencyKey: "", Kind: MutationAdjustCurrency, CurrencyKey: "gp", CurrencyDelta: -1},
		{ExternalActorID: "a1", IdempotencyKey: "k1", Kind: "unknown_kind"},
		{ExternalActorID: "a1", IdempotencyKey: "k1", Kind: MutationAdjustCurrency, CurrencyKey: "", CurrencyDelta: -1},
		{ExternalActorID: "a1", IdempotencyKey: "k1", Kind: MutationAdjustCurrency, CurrencyKey: "gp", CurrencyDelta: 0},
		{ExternalActorID: "a1", IdempotencyKey: "k1", Kind: MutationGrantItem, Payload: map[string]any{}},
		{ExternalActorID: "a1", IdempotencyKey: "k1", Kind: MutationUseItem, Payload: map[string]any{}},
		{ExternalActorID: "a1", IdempotencyKey: "k1", Kind: MutationUseItem, Payload: map[string]any{"name": "Potion", "quantity": 0}},
		{ExternalActorID: "a1", IdempotencyKey: "k1", Kind: MutationUseItem, Payload: map[string]any{"name": "Potion", "quantity": -1}},
		{ExternalActorID: "a1", IdempotencyKey: "k1", Kind: MutationAdjustMeter, Payload: map[string]any{"delta": 1}},
		{ExternalActorID: "a1", IdempotencyKey: "k1", Kind: MutationApplyStatus, Payload: nil},
	}
	for i, m := range invalid {
		if err := ValidateMutation(m); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("invalid[%d] ValidateMutation() = %v, want ErrInvalidInput", i, err)
		}
	}
}

// TestAuthMiddlewareAndZeroSecretLogging verifies bearer auth rejects missing,
// malformed, unknown, and revoked tokens with 401 and never logs raw tokens.
func TestAuthMiddlewareAndZeroSecretLogging(t *testing.T) {
	store := newMemStore()
	campaignID := uuid.New()
	activeRaw, activeHash, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken active: %v", err)
	}
	if _, err := store.CreateBridgeToken(context.Background(), campaignID, "foundry-live", activeHash); err != nil {
		t.Fatalf("CreateBridgeToken active: %v", err)
	}

	revokedRaw, revokedHash, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken revoked: %v", err)
	}
	revokedTok, err := store.CreateBridgeToken(context.Background(), campaignID, "foundry-old", revokedHash)
	if err != nil {
		t.Fatalf("CreateBridgeToken revoked: %v", err)
	}
	if err := store.RevokeBridgeToken(context.Background(), campaignID, revokedTok.ID); err != nil {
		t.Fatalf("RevokeBridgeToken: %v", err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := NewHandler(store, logger)

	cases := []struct {
		name       string
		authHeader string
		wantStatus int
	}{
		{name: "missing header", authHeader: "", wantStatus: http.StatusUnauthorized},
		{name: "wrong scheme", authHeader: "Basic " + activeRaw, wantStatus: http.StatusUnauthorized},
		{name: "empty bearer", authHeader: "Bearer ", wantStatus: http.StatusUnauthorized},
		{name: "unknown token", authHeader: "Bearer deadbeef-unknown-secret", wantStatus: http.StatusUnauthorized},
		{name: "revoked token", authHeader: "Bearer " + revokedRaw, wantStatus: http.StatusUnauthorized},
		{name: "valid token", authHeader: "Bearer " + activeRaw, wantStatus: http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/vtt/v1/outbox/pending", nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}

	logs := logBuf.String()
	for _, secret := range []string{activeRaw, revokedRaw, "deadbeef-unknown-secret"} {
		if strings.Contains(logs, secret) {
			t.Errorf("raw token leaked into logs: %q", secret)
		}
	}
}

// TestSyncSnapshotsHandler verifies batch upsert, version incrementing,
// campaign scoping, unknown-field rejection, content-type enforcement, and
// oversized body rejection.
func TestSyncSnapshotsHandler(t *testing.T) {
	store := newMemStore()
	campaignID := uuid.New()
	rawTok, hashTok, _ := GenerateToken()
	_, _ = store.CreateBridgeToken(context.Background(), campaignID, "foundry", hashTok)
	h := NewHandler(store, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

	post := func(body string, contentType string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/vtt/v1/snapshots", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+rawTok)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1) Valid batch upsert.
	validBody := `{
		"snapshots": [
			{
				"external_actor_id": "Actor.abc123",
				"discord_user_id": "111222333",
				"name": "Lyra",
				"stats": {"str": 10, "dex": 16},
				"currencies": {"gp": 120, "sp": 5},
				"inventory": [{"id": "item-1", "name": "Shortbow", "quantity": 1}],
				"meters": {"hp": 28, "hp_max": 32},
				"statuses": ["blessed"]
			}
		]
	}`
	rec := post(validBody, "application/json; charset=utf-8")
	if rec.Code != http.StatusOK {
		t.Fatalf("valid upsert status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp syncSnapshotsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Synced != 1 || len(resp.Snapshots) != 1 {
		t.Fatalf("synced = %d len = %d, want 1", resp.Synced, len(resp.Snapshots))
	}
	if resp.Snapshots[0].CampaignID != campaignID {
		t.Errorf("campaign_id = %s, want %s", resp.Snapshots[0].CampaignID, campaignID)
	}
	if resp.Snapshots[0].Version != 1 {
		t.Errorf("version = %d, want 1", resp.Snapshots[0].Version)
	}

	// 2) Re-upsert increments version.
	rec2 := post(validBody, "application/json")
	if rec2.Code != http.StatusOK {
		t.Fatalf("second upsert status = %d, want 200", rec2.Code)
	}
	var resp2 syncSnapshotsResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
	if resp2.Snapshots[0].Version != 2 {
		t.Errorf("second upsert version = %d, want 2", resp2.Snapshots[0].Version)
	}

	// 3) Unknown field rejected (prevents campaign_id spoofing).
	spoofBody := `{"snapshots":[{"external_actor_id":"Actor.x","name":"X","campaign_id":"` + uuid.New().String() + `"}]}`
	if rec := post(spoofBody, "application/json"); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown field status = %d, want 400", rec.Code)
	}

	// 4) Empty batch rejected.
	if rec := post(`{"snapshots":[]}`, "application/json"); rec.Code != http.StatusBadRequest {
		t.Errorf("empty batch status = %d, want 400", rec.Code)
	}

	// 5) Wrong Content-Type rejected with 415.
	if rec := post(validBody, "text/plain"); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("wrong content-type status = %d, want 415", rec.Code)
	}

	// 6) Oversized body (> MaxRequestBodyBytes) rejected with 413.
	oversized := `{"snapshots":[{"external_actor_id":"a","name":"` + strings.Repeat("x", int(MaxRequestBodyBytes)+1024) + `"}]}`
	if rec := post(oversized, "application/json"); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body status = %d, want 413", rec.Code)
	}

	// 7) Batch over MaxSnapshotsPerBatch rejected with 400.
	items := make([]snapshotInput, MaxSnapshotsPerBatch+1)
	for i := range items {
		items[i] = snapshotInput{ExternalActorID: fmt.Sprintf("a-%d", i), Name: "Hero"}
	}
	tooManyBytes, _ := json.Marshal(syncSnapshotsRequest{Snapshots: items})
	if rec := post(string(tooManyBytes), "application/json"); rec.Code != http.StatusBadRequest {
		t.Errorf("too many snapshots status = %d, want 400", rec.Code)
	}
}

// TestOutboxClaimAndAckHandler verifies FIFO claim, limit validation, applied
// and failed acks, invalid status rejection, and strict cross-campaign isolation.
func TestOutboxClaimAndAckHandler(t *testing.T) {
	store := newMemStore()
	campA := uuid.New()
	campB := uuid.New()
	tokA, hashA, _ := GenerateToken()
	tokB, hashB, _ := GenerateToken()
	_, _ = store.CreateBridgeToken(context.Background(), campA, "camp-a", hashA)
	_, _ = store.CreateBridgeToken(context.Background(), campB, "camp-b", hashB)

	m1, err := store.EnqueueMutation(context.Background(), Mutation{
		CampaignID:      campA,
		ExternalActorID: "Actor.1",
		Kind:            MutationGrantItem,
		Payload:         map[string]any{"name": "Rope"},
		IdempotencyKey:  "grant-rope-1",
	})
	if err != nil {
		t.Fatalf("EnqueueMutation m1: %v", err)
	}
	m2, err := store.EnqueueMutation(context.Background(), Mutation{
		CampaignID:      campA,
		ExternalActorID: "Actor.1",
		Kind:            MutationApplyStatus,
		Payload:         map[string]any{"status": "inspired"},
		IdempotencyKey:  "status-inspired-1",
	})
	if err != nil {
		t.Fatalf("EnqueueMutation m2: %v", err)
	}

	h := NewHandler(store, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

	// Invalid limit returns 400.
	badLimitReq := httptest.NewRequest(http.MethodGet, "/api/vtt/v1/outbox/pending?limit=0", nil)
	badLimitReq.Header.Set("Authorization", "Bearer "+tokA)
	badLimitRec := httptest.NewRecorder()
	h.ServeHTTP(badLimitRec, badLimitReq)
	if badLimitRec.Code != http.StatusBadRequest {
		t.Errorf("limit=0 status = %d, want 400", badLimitRec.Code)
	}

	// Campaign B sees no mutations (empty JSON array, not null).
	campBReq := httptest.NewRequest(http.MethodGet, "/api/vtt/v1/outbox/pending", nil)
	campBReq.Header.Set("Authorization", "Bearer "+tokB)
	campBRec := httptest.NewRecorder()
	h.ServeHTTP(campBRec, campBReq)
	if campBRec.Code != http.StatusOK {
		t.Fatalf("campB pending status = %d, want 200", campBRec.Code)
	}
	if !strings.Contains(campBRec.Body.String(), `"mutations":[]`) {
		t.Errorf("campB body = %s, want empty mutations array", campBRec.Body.String())
	}

	// Campaign A claims 1 mutation (limit=1) -> gets m1 in dispatched state.
	claimReq := httptest.NewRequest(http.MethodGet, "/api/vtt/v1/outbox/pending?limit=1", nil)
	claimReq.Header.Set("Authorization", "Bearer "+tokA)
	claimRec := httptest.NewRecorder()
	h.ServeHTTP(claimRec, claimReq)
	if claimRec.Code != http.StatusOK {
		t.Fatalf("claim status = %d, want 200", claimRec.Code)
	}
	var claimed pendingMutationsResponse
	_ = json.Unmarshal(claimRec.Body.Bytes(), &claimed)
	if len(claimed.Mutations) != 1 || claimed.Mutations[0].ID != m1.ID || claimed.Mutations[0].Status != StatusDispatched {
		t.Fatalf("claimed = %+v, want single dispatched m1 (%s)", claimed.Mutations, m1.ID)
	}

	// Campaign B attempting to ack Campaign A's mutation must get 404.
	crossAckReq := httptest.NewRequest(http.MethodPost, "/api/vtt/v1/outbox/"+m1.ID.String()+"/ack", strings.NewReader(`{"status":"applied"}`))
	crossAckReq.Header.Set("Authorization", "Bearer "+tokB)
	crossAckReq.Header.Set("Content-Type", "application/json")
	crossAckRec := httptest.NewRecorder()
	h.ServeHTTP(crossAckRec, crossAckReq)
	if crossAckRec.Code != http.StatusNotFound {
		t.Errorf("cross-campaign ack status = %d, want 404", crossAckRec.Code)
	}

	// Invalid ack status returns 400.
	badStatusReq := httptest.NewRequest(http.MethodPost, "/api/vtt/v1/outbox/"+m1.ID.String()+"/ack", strings.NewReader(`{"status":"pending"}`))
	badStatusReq.Header.Set("Authorization", "Bearer "+tokA)
	badStatusReq.Header.Set("Content-Type", "application/json")
	badStatusRec := httptest.NewRecorder()
	h.ServeHTTP(badStatusRec, badStatusReq)
	if badStatusRec.Code != http.StatusBadRequest {
		t.Errorf("invalid ack status = %d, want 400", badStatusRec.Code)
	}

	// Campaign A acks m1 as applied -> 200.
	ackReq := httptest.NewRequest(http.MethodPost, "/api/vtt/v1/outbox/"+m1.ID.String()+"/ack", strings.NewReader(`{"status":"applied"}`))
	ackReq.Header.Set("Authorization", "Bearer "+tokA)
	ackReq.Header.Set("Content-Type", "application/json")
	ackRec := httptest.NewRecorder()
	h.ServeHTTP(ackRec, ackReq)
	if ackRec.Code != http.StatusOK {
		t.Fatalf("ack applied status = %d, want 200 (body: %s)", ackRec.Code, ackRec.Body.String())
	}
	var ackResp ackMutationResponse
	_ = json.Unmarshal(ackRec.Body.Bytes(), &ackResp)
	if ackResp.Mutation.Status != StatusApplied || ackResp.Mutation.AppliedAt == nil {
		t.Errorf("ack applied mutation = %+v, want status=applied with applied_at", ackResp.Mutation)
	}

	// Campaign A acks m2 as failed with error_message -> 200.
	failReq := httptest.NewRequest(http.MethodPost, "/api/vtt/v1/outbox/"+m2.ID.String()+"/ack", strings.NewReader(`{"status":"failed","error_message":"actor not found in world"}`))
	failReq.Header.Set("Authorization", "Bearer "+tokA)
	failReq.Header.Set("Content-Type", "application/json")
	failRec := httptest.NewRecorder()
	h.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusOK {
		t.Fatalf("ack failed status = %d, want 200", failRec.Code)
	}
	var failResp ackMutationResponse
	_ = json.Unmarshal(failRec.Body.Bytes(), &failResp)
	if failResp.Mutation.Status != StatusFailed || failResp.Mutation.ErrorMessage != "actor not found in world" {
		t.Errorf("ack failed mutation = %+v", failResp.Mutation)
	}
}

// TestIdempotentEnqueueAndPendingSpendReservation verifies that duplicate
// idempotency keys never create duplicate outbox rows, and that pending debits
// prevent offline double-spending while positive pending credits do not inflate
// spendable balance.
func TestIdempotentEnqueueAndPendingSpendReservation(t *testing.T) {
	store := newMemStore()
	ctx := context.Background()
	campaignID := uuid.New()

	_, err := store.UpsertCharacterSnapshot(ctx, SheetSnapshot{
		CampaignID:      campaignID,
		ExternalActorID: "Actor.hero",
		Name:            "Thorin",
		Currencies:      map[string]int64{"gp": 100},
	})
	if err != nil {
		t.Fatalf("UpsertCharacterSnapshot: %v", err)
	}

	// Idempotent EnqueueMutation: same idempotency key returns identical ID.
	credit1, err := store.EnqueueMutation(ctx, Mutation{
		CampaignID:      campaignID,
		ExternalActorID: "Actor.hero",
		Kind:            MutationAdjustCurrency,
		CurrencyKey:     "gp",
		CurrencyDelta:   50, // unconfirmed positive credit; must NOT increase spendable balance
		IdempotencyKey:  "reward-1",
	})
	if err != nil {
		t.Fatalf("EnqueueMutation credit1: %v", err)
	}
	credit2, err := store.EnqueueMutation(ctx, Mutation{
		CampaignID:      campaignID,
		ExternalActorID: "Actor.hero",
		Kind:            MutationAdjustCurrency,
		CurrencyKey:     "gp",
		CurrencyDelta:   50,
		IdempotencyKey:  "reward-1",
	})
	if err != nil {
		t.Fatalf("EnqueueMutation credit2: %v", err)
	}
	if credit1.ID != credit2.ID {
		t.Errorf("idempotent enqueue returned different IDs: %s vs %s", credit1.ID, credit2.ID)
	}

	// First spend of 70 gp succeeds (100 - 70 = 30 remaining; +50 credit ignored).
	spend1, err := store.EnqueueCurrencySpend(ctx, Mutation{
		CampaignID:      campaignID,
		ExternalActorID: "Actor.hero",
		Kind:            MutationAdjustCurrency,
		CurrencyKey:     "gp",
		CurrencyDelta:   -70,
		IdempotencyKey:  "shop-sword",
	})
	if err != nil {
		t.Fatalf("EnqueueCurrencySpend 70gp: %v", err)
	}

	// Retrying the exact same spend key succeeds idempotently.
	spend1Retry, err := store.EnqueueCurrencySpend(ctx, Mutation{
		CampaignID:      campaignID,
		ExternalActorID: "Actor.hero",
		Kind:            MutationAdjustCurrency,
		CurrencyKey:     "gp",
		CurrencyDelta:   -70,
		IdempotencyKey:  "shop-sword",
	})
	if err != nil {
		t.Fatalf("EnqueueCurrencySpend retry: %v", err)
	}
	if spend1.ID != spend1Retry.ID {
		t.Errorf("idempotent spend returned different IDs: %s vs %s", spend1.ID, spend1Retry.ID)
	}

	// Second spend of 40 gp must fail (only 30 gp available despite +50 pending credit).
	_, err = store.EnqueueCurrencySpend(ctx, Mutation{
		CampaignID:      campaignID,
		ExternalActorID: "Actor.hero",
		Kind:            MutationAdjustCurrency,
		CurrencyKey:     "gp",
		CurrencyDelta:   -40,
		IdempotencyKey:  "shop-shield",
	})
	if !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("EnqueueCurrencySpend 40gp err = %v, want ErrInsufficientFunds", err)
	}

	// Spend of remaining 30 gp succeeds exactly.
	if _, err := store.EnqueueCurrencySpend(ctx, Mutation{
		CampaignID:      campaignID,
		ExternalActorID: "Actor.hero",
		Kind:            MutationAdjustCurrency,
		CurrencyKey:     "gp",
		CurrencyDelta:   -30,
		IdempotencyKey:  "shop-rations",
	}); err != nil {
		t.Fatalf("EnqueueCurrencySpend 30gp: %v", err)
	}
}

// TestAckTerminalStateAndUTF8Truncation verifies that terminal ack states are
// idempotent on duplicate same-status acks, reject opposite-status flips with
// 409 Conflict, and truncate multi-byte UTF-8 error messages cleanly on rune
// boundaries.
func TestAckTerminalStateAndUTF8Truncation(t *testing.T) {
	store := newMemStore()
	ctx := context.Background()
	campID := uuid.New()
	rawTok, hashTok, _ := GenerateToken()
	_, _ = store.CreateBridgeToken(ctx, campID, "foundry", hashTok)

	mApplied, _ := store.EnqueueMutation(ctx, Mutation{
		CampaignID:      campID,
		ExternalActorID: "Actor.1",
		Kind:            MutationGrantItem,
		Payload:         map[string]any{"name": "Dagger"},
		IdempotencyKey:  "term-1",
	})
	mFailed, _ := store.EnqueueMutation(ctx, Mutation{
		CampaignID:      campID,
		ExternalActorID: "Actor.1",
		Kind:            MutationGrantItem,
		Payload:         map[string]any{"name": "Shield"},
		IdempotencyKey:  "term-2",
	})

	h := NewHandler(store, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))

	postAck := func(id uuid.UUID, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/vtt/v1/outbox/"+id.String()+"/ack", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+rawTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// First applied ack succeeds.
	rec1 := postAck(mApplied.ID, `{"status":"applied"}`)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first applied ack = %d, want 200", rec1.Code)
	}
	var resp1 ackMutationResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	if resp1.Mutation.AppliedAt == nil {
		t.Fatal("expected non-nil AppliedAt")
	}

	// Duplicate applied ack is an idempotent no-op preserving AppliedAt.
	time.Sleep(2 * time.Millisecond)
	rec2 := postAck(mApplied.ID, `{"status":"applied"}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("duplicate applied ack = %d, want 200", rec2.Code)
	}
	var resp2 ackMutationResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
	if !resp2.Mutation.AppliedAt.Equal(*resp1.Mutation.AppliedAt) {
		t.Errorf("duplicate applied ack changed AppliedAt: %v -> %v", resp1.Mutation.AppliedAt, resp2.Mutation.AppliedAt)
	}

	// Flipping applied -> failed must return 409 Conflict.
	recFlip1 := postAck(mApplied.ID, `{"status":"failed","error_message":"late failure"}`)
	if recFlip1.Code != http.StatusConflict {
		t.Errorf("applied -> failed status = %d, want 409", recFlip1.Code)
	}

	// Failed ack with long multi-byte UTF-8 message truncates on rune boundary.
	longUTF8 := strings.Repeat("é", MaxErrorMessageLen+25) // 2 bytes per rune
	bodyBytes, _ := json.Marshal(ackMutationRequest{Status: StatusFailed, ErrorMessage: longUTF8})
	recFail := postAck(mFailed.ID, string(bodyBytes))
	if recFail.Code != http.StatusOK {
		t.Fatalf("utf8 failed ack = %d, want 200", recFail.Code)
	}
	var failResp ackMutationResponse
	_ = json.Unmarshal(recFail.Body.Bytes(), &failResp)
	if !utf8.ValidString(failResp.Mutation.ErrorMessage) {
		t.Error("truncated ErrorMessage is not valid UTF-8")
	}
	if got := utf8.RuneCountInString(failResp.Mutation.ErrorMessage); got != MaxErrorMessageLen {
		t.Errorf("truncated ErrorMessage rune count = %d, want %d", got, MaxErrorMessageLen)
	}

	// Flipping failed -> applied must return 409 Conflict.
	recFlip2 := postAck(mFailed.ID, `{"status":"applied"}`)
	if recFlip2.Code != http.StatusConflict {
		t.Errorf("failed -> applied status = %d, want 409", recFlip2.Code)
	}
}
