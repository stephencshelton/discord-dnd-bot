package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/catalog"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// CatalogOrder is a persisted storefront purchase or crafting exchange (#48).
type CatalogOrder struct {
	ID              uuid.UUID
	CampaignID      uuid.UUID
	UserID          string
	ExternalActorID string
	OrderKind       catalog.OrderKind
	ItemKey         string
	ItemName        string
	Quantity        int
	CurrencyKey     string
	CurrencyCost    int64
	ClockKey        string
	ClockCost       int64
	Status          string
	ProposalID      *uuid.UUID
	IdempotencyKey  string
	Payload         map[string]any
	CreatedAt       time.Time
}

// CatalogOrderParams carries all validated inputs for ExecuteCatalogOrder.
type CatalogOrderParams struct {
	CampaignID     uuid.UUID
	UserID         string
	OrderKind      catalog.OrderKind
	ItemKey        string
	ItemName       string
	CurrencyKey    string
	CurrencyCost   int64
	ClockKey       string
	ClockCost      int64
	StockLimit     int
	PerPlayerLimit int
	Inputs         []campaignpack.RecipeInputSpec
	OutputItemRef  string
	OutputQuantity int
	ApprovalMode   campaignpack.ApprovalMode
	IdempotencyKey string
	CorrelationID  string
}

// defaultCatalogOrderLimit is the fallback row cap for ListCatalogOrders when
// callers pass a non-positive limit (matching store_ledger.go conventions).
const defaultCatalogOrderLimit = 15

const catalogOrderCols = `id, campaign_id, user_id, external_actor_id, order_kind, item_key, item_name,
	quantity, currency_key, currency_cost, clock_key, clock_cost, status, proposal_id, idempotency_key,
	payload, created_at`

func scanCatalogOrder(row pgx.Row) (*CatalogOrder, error) {
	var (
		o            CatalogOrder
		kind         string
		payloadBytes []byte
	)
	err := row.Scan(
		&o.ID, &o.CampaignID, &o.UserID, &o.ExternalActorID, &kind, &o.ItemKey, &o.ItemName,
		&o.Quantity, &o.CurrencyKey, &o.CurrencyCost, &o.ClockKey, &o.ClockCost, &o.Status,
		&o.ProposalID, &o.IdempotencyKey, &payloadBytes, &o.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	o.OrderKind = catalog.OrderKind(kind)
	if len(payloadBytes) > 0 {
		if err := json.Unmarshal(payloadBytes, &o.Payload); err != nil {
			return nil, fmt.Errorf("unmarshal catalog_order payload: %w", err)
		}
	}
	if o.Payload == nil {
		o.Payload = map[string]any{}
	}
	return &o, nil
}

// ExecuteCatalogOrder atomically validates idempotency, global/per-player stock
// limits, VTT inventory ingredients, available VTT currency balance, and
// campaign clock capacity inside a single Postgres transaction, then either:
//   - auto mode: deducts clock, enqueues VTT mutations (adjust_currency,
//     remove_item, grant_item), records the order, and appends a campaign_ledger
//     audit entry; or
//   - dm_review mode: deducts clock, creates a pending state_proposals row, and
//     records the order as pending_review without emitting VTT mutations yet.
//
// Returns created=false with the existing order when idempotency_key was
// already processed (anti-double-buy).
func (s *Store) ExecuteCatalogOrder(ctx context.Context, p CatalogOrderParams) (*CatalogOrder, bool, error) {
	if p.OutputQuantity < 1 {
		p.OutputQuantity = 1
	}
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("begin catalog order tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 1) Serialize concurrent orders for this campaign so stock limits,
	// idempotency checks, and balance reservations cannot race under READ COMMITTED.
	var campID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM campaigns WHERE id=$1 FOR UPDATE`, p.CampaignID).Scan(&campID); err != nil {
		return nil, false, fmt.Errorf("lock campaign %s: %w", p.CampaignID, err)
	}

	// 2) Idempotency check (after lock so concurrent duplicate clicks wait and see the winner).
	existing, err := scanCatalogOrder(tx.QueryRow(ctx,
		`SELECT `+catalogOrderCols+` FROM catalog_orders WHERE campaign_id=$1 AND idempotency_key=$2`,
		p.CampaignID, p.IdempotencyKey,
	))
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, fmt.Errorf("check catalog order idempotency: %w", err)
	}

	// 3) Check global stock and per-player limits.
	var globalUsed, playerUsed int
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(COUNT(*), 0)
		 FROM catalog_orders
		 WHERE campaign_id=$1 AND order_kind=$2 AND item_key=$3 AND status IN ('completed','pending_review')`,
		p.CampaignID, string(p.OrderKind), p.ItemKey,
	).Scan(&globalUsed); err != nil {
		return nil, false, fmt.Errorf("count global catalog stock: %w", err)
	}
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(COUNT(*), 0)
		 FROM catalog_orders
		 WHERE campaign_id=$1 AND user_id=$2 AND order_kind=$3 AND item_key=$4 AND status IN ('completed','pending_review')`,
		p.CampaignID, p.UserID, string(p.OrderKind), p.ItemKey,
	).Scan(&playerUsed); err != nil {
		return nil, false, fmt.Errorf("count per-player catalog stock: %w", err)
	}
	if err := catalog.CheckStockLimits(p.StockLimit, p.PerPlayerLimit, globalUsed, playerUsed); err != nil {
		return nil, false, err
	}

	// 4) Load & lock synced VTT character snapshot for the buyer/crafter.
	snap, err := lockCharacterSnapshotByUserTx(ctx, tx, p.CampaignID, p.UserID)
	if err != nil {
		return nil, false, err
	}
	if snap == nil {
		return nil, false, catalog.ErrNoSyncedSheet
	}

	// 5) Validate recipe ingredients against snapshot inventory minus any
	// pending/dispatched remove_item reservations so players cannot craft twice
	// offline using the same ingredient stack before the VTT re-syncs.
	if len(p.Inputs) > 0 {
		pendingRemoved, err := pendingRemovedItemsTx(ctx, tx, p.CampaignID, snap.ExternalActorID)
		if err != nil {
			return nil, false, err
		}
		if err := catalog.ValidateRecipeInputs(snap, p.Inputs, pendingRemoved); err != nil {
			return nil, false, err
		}
	}

	// 6) Check available VTT currency balance (snapshot minus pending/dispatched debits).
	if p.CurrencyCost > 0 {
		var pendingDebit int64
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(SUM(currency_delta), 0)
			 FROM vtt_mutation_outbox
			 WHERE campaign_id=$1 AND external_actor_id=$2 AND currency_key=$3
			   AND status IN ('pending','dispatched') AND currency_delta < 0`,
			p.CampaignID, snap.ExternalActorID, p.CurrencyKey,
		).Scan(&pendingDebit); err != nil {
			return nil, false, fmt.Errorf("sum pending currency debits: %w", err)
		}
		avail := vtt.AvailableCurrency(snap.Currencies[p.CurrencyKey], pendingDebit)
		if avail < p.CurrencyCost {
			return nil, false, fmt.Errorf("%w: have %d %s available, need %d",
				vtt.ErrInsufficientFunds, avail, p.CurrencyKey, p.CurrencyCost)
		}
	}

	orderID := uuid.New()

	orderPayload := map[string]any{
		"order_id":        orderID.String(),
		"order_kind":      string(p.OrderKind),
		"item_key":        p.ItemKey,
		"item_name":       p.ItemName,
		"output_item_ref": p.OutputItemRef,
		"output_quantity": p.OutputQuantity,
		"currency_key":    p.CurrencyKey,
		"currency_cost":   p.CurrencyCost,
		"clock_key":       p.ClockKey,
		"clock_cost":      p.ClockCost,
		"external_actor":  snap.ExternalActorID,
	}
	payloadJSON, err := marshalJSONObject(orderPayload)
	if err != nil {
		return nil, false, fmt.Errorf("marshal catalog order payload: %w", err)
	}

	orderStatus := "completed"
	var proposalID *uuid.UUID

	if p.ApprovalMode == campaignpack.ApprovalModeDMReview {
		// dm_review mode validates clock capacity read-only without mutating
		// campaign_clocks or VTT outbox until the DM approves.
		if p.ClockCost > 0 && p.ClockKey != "" {
			if err := checkClockCapacityTx(ctx, tx, p.CampaignID, p.ClockKey, p.ClockCost); err != nil {
				return nil, false, err
			}
		}
		orderStatus = "pending_review"
		propID := uuid.New()
		summary := fmt.Sprintf("%s requested %s (%s)", snap.Name, p.ItemName, p.OrderKind)
		if _, err := tx.Exec(ctx,
			`INSERT INTO state_proposals
				(id, campaign_id, proposal_kind, action, entity_kind, entity_name, patch, explanation, evidence, confidence)
			 VALUES ($1, $2, 'ledger', 'create', 'catalog_order', $3, $4, $5, $6, 1.0)`,
			propID, p.CampaignID, p.ItemName, payloadJSON, summary, fmt.Sprintf("item_key=%s", p.ItemKey),
		); err != nil {
			return nil, false, fmt.Errorf("insert catalog review proposal: %w", err)
		}
		proposalID = &propID
	} else {
		// Auto mode: deduct optional campaign clock, enqueue validated VTT
		// mutations, and write the campaign_ledger audit row in one transaction.
		if p.ClockCost > 0 && p.ClockKey != "" {
			if err := spendClockInTx(ctx, tx, p.CampaignID, p.ClockKey, p.ClockCost, p.UserID,
				fmt.Sprintf("catalog %s %s", p.OrderKind, p.ItemKey),
				fmt.Sprintf("order:%s:clock", orderID),
			); err != nil {
				return nil, false, err
			}
		}

		muts, err := catalog.BuildOrderMutations(catalog.OrderMutationSpec{
			OrderID:         orderID,
			CampaignID:      p.CampaignID,
			ExternalActorID: snap.ExternalActorID,
			UserID:          p.UserID,
			OrderKind:       p.OrderKind,
			ItemKey:         p.ItemKey,
			ItemName:        p.ItemName,
			CurrencyKey:     p.CurrencyKey,
			CurrencyCost:    p.CurrencyCost,
			Inputs:          p.Inputs,
			OutputItemRef:   p.OutputItemRef,
			OutputQuantity:  p.OutputQuantity,
			CorrelationID:   p.CorrelationID,
		})
		if err != nil {
			return nil, false, err
		}
		for _, m := range muts {
			if err := insertVTTMutationTx(ctx, tx, m); err != nil {
				return nil, false, err
			}
		}

		if err := insertLedgerEntryTx(ctx, tx, LedgerEntry{
			CampaignID: p.CampaignID,
			Kind:       catalog.ApprovalKindCatalog,
			Title:      p.ItemName,
			Summary:    fmt.Sprintf("%s completed %s of %s (x%d).", snap.Name, p.OrderKind, p.ItemName, p.OutputQuantity),
			Evidence:   fmt.Sprintf("item_key=%s", p.ItemKey),
			Payload:    orderPayload,
			ApprovedBy: "auto",
		}); err != nil {
			return nil, false, fmt.Errorf("insert catalog ledger entry: %w", err)
		}
	}

	inserted, err := scanCatalogOrder(tx.QueryRow(ctx,
		`INSERT INTO catalog_orders
			(id, campaign_id, user_id, external_actor_id, order_kind, item_key, item_name,
			 quantity, currency_key, currency_cost, clock_key, clock_cost, status,
			 proposal_id, idempotency_key, payload)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		 RETURNING `+catalogOrderCols,
		orderID, p.CampaignID, p.UserID, snap.ExternalActorID, string(p.OrderKind), p.ItemKey, p.ItemName,
		p.OutputQuantity, p.CurrencyKey, p.CurrencyCost, p.ClockKey, p.ClockCost, orderStatus,
		proposalID, p.IdempotencyKey, payloadJSON,
	))
	if err != nil {
		return nil, false, fmt.Errorf("insert catalog order: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("commit catalog order: %w", err)
	}
	return inserted, true, nil
}

// CatalogSellParams carries all validated inputs for ExecuteCatalogSell.
type CatalogSellParams struct {
	CampaignID     uuid.UUID
	UserID         string
	ItemKey        string
	ItemName       string
	ItemRef        string
	Quantity       int
	CurrencyKey    string
	UnitSellPrice  int64
	ApprovalMode   campaignpack.ApprovalMode
	IdempotencyKey string
	CorrelationID  string
}

// ExecuteCatalogSell atomically validates idempotency and owned VTT inventory
// (subtracting any pending/dispatched remove_item outbox mutations to prevent
// double-selling while Foundry hasn't synced yet), then inside the same
// Postgres transaction:
//   - auto mode: enqueues both remove_item and positive adjust_currency VTT
//     mutations, records the catalog_orders audit row (order_kind='sell'), and
//     appends a campaign_ledger entry; or
//   - dm_review mode: creates a pending state_proposals row and records the
//     order as pending_review without emitting VTT mutations yet.
//
// Returns created=false with the existing order when idempotency_key was
// already processed.
func (s *Store) ExecuteCatalogSell(ctx context.Context, p CatalogSellParams) (*CatalogOrder, bool, error) {
	if p.Quantity < 1 {
		p.Quantity = 1
	}
	if p.UnitSellPrice <= 0 || p.CurrencyKey == "" {
		return nil, false, catalog.ErrUnsellableItem
	}
	totalProceeds := p.UnitSellPrice * int64(p.Quantity)

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("begin catalog sell tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 1) Serialize concurrent catalog transactions for this campaign.
	var campID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM campaigns WHERE id=$1 FOR UPDATE`, p.CampaignID).Scan(&campID); err != nil {
		return nil, false, fmt.Errorf("lock campaign %s: %w", p.CampaignID, err)
	}

	// 2) Idempotency check.
	existing, err := scanCatalogOrder(tx.QueryRow(ctx,
		`SELECT `+catalogOrderCols+` FROM catalog_orders WHERE campaign_id=$1 AND idempotency_key=$2`,
		p.CampaignID, p.IdempotencyKey,
	))
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, fmt.Errorf("check catalog sell idempotency: %w", err)
	}

	// 3) Lock the player's synced VTT character snapshot (FOR UPDATE OF s).
	snap, err := lockCharacterSnapshotByUserTx(ctx, tx, p.CampaignID, p.UserID)
	if err != nil {
		return nil, false, err
	}
	if snap == nil {
		return nil, false, catalog.ErrNoSyncedSheet
	}

	// 4) Validate owned inventory minus pending/dispatched remove_item deltas
	// so a player can never double-sell the same item before Foundry re-syncs.
	pendingRemoved, err := pendingRemovedItemsTx(ctx, tx, p.CampaignID, snap.ExternalActorID)
	if err != nil {
		return nil, false, err
	}
	if err := catalog.ValidateSellInventory(snap, p.ItemName, p.Quantity, pendingRemoved); err != nil {
		return nil, false, err
	}

	orderID := uuid.New()
	orderPayload := map[string]any{
		"order_id":        orderID.String(),
		"order_kind":      string(catalog.OrderKindSell),
		"item_key":        p.ItemKey,
		"item_name":       p.ItemName,
		"item_ref":        p.ItemRef,
		"quantity":        p.Quantity,
		"currency_key":    p.CurrencyKey,
		"unit_sell_price": p.UnitSellPrice,
		"total_proceeds":  totalProceeds,
		"external_actor":  snap.ExternalActorID,
	}
	payloadJSON, err := marshalJSONObject(orderPayload)
	if err != nil {
		return nil, false, fmt.Errorf("marshal catalog sell payload: %w", err)
	}

	orderStatus := "completed"
	var proposalID *uuid.UUID

	if p.ApprovalMode == campaignpack.ApprovalModeDMReview {
		orderStatus = "pending_review"
		propID := uuid.New()
		summary := fmt.Sprintf("%s requested to sell %dx %s for %d %s", snap.Name, p.Quantity, p.ItemName, totalProceeds, p.CurrencyKey)
		if _, err := tx.Exec(ctx,
			`INSERT INTO state_proposals
				(id, campaign_id, proposal_kind, action, entity_kind, entity_name, patch, explanation, evidence, confidence)
			 VALUES ($1, $2, 'ledger', 'create', 'catalog_order', $3, $4, $5, $6, 1.0)`,
			propID, p.CampaignID, p.ItemName, payloadJSON, summary, fmt.Sprintf("item_key=%s", p.ItemKey),
		); err != nil {
			return nil, false, fmt.Errorf("insert catalog sell review proposal: %w", err)
		}
		proposalID = &propID
	} else {
		muts, err := catalog.BuildSellMutations(catalog.SellMutationSpec{
			OrderID:         orderID,
			CampaignID:      p.CampaignID,
			ExternalActorID: snap.ExternalActorID,
			UserID:          p.UserID,
			ItemKey:         p.ItemKey,
			ItemName:        p.ItemName,
			ItemRef:         p.ItemRef,
			Quantity:        p.Quantity,
			CurrencyKey:     p.CurrencyKey,
			TotalProceeds:   totalProceeds,
			CorrelationID:   p.CorrelationID,
		})
		if err != nil {
			return nil, false, err
		}
		for _, m := range muts {
			if err := insertVTTMutationTx(ctx, tx, m); err != nil {
				return nil, false, err
			}
		}

		if err := insertLedgerEntryTx(ctx, tx, LedgerEntry{
			CampaignID: p.CampaignID,
			Kind:       catalog.ApprovalKindCatalog,
			Title:      p.ItemName,
			Summary:    fmt.Sprintf("%s sold %dx %s for %d %s.", snap.Name, p.Quantity, p.ItemName, totalProceeds, p.CurrencyKey),
			Evidence:   fmt.Sprintf("item_key=%s", p.ItemKey),
			Payload:    orderPayload,
			ApprovedBy: "auto",
		}); err != nil {
			return nil, false, fmt.Errorf("insert catalog sell ledger entry: %w", err)
		}
	}

	inserted, err := scanCatalogOrder(tx.QueryRow(ctx,
		`INSERT INTO catalog_orders
			(id, campaign_id, user_id, external_actor_id, order_kind, item_key, item_name,
			 quantity, currency_key, currency_cost, clock_key, clock_cost, status,
			 proposal_id, idempotency_key, payload)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, '', 0, $11, $12, $13, $14)
		 RETURNING `+catalogOrderCols,
		orderID, p.CampaignID, p.UserID, snap.ExternalActorID, string(catalog.OrderKindSell), p.ItemKey, p.ItemName,
		p.Quantity, p.CurrencyKey, totalProceeds, orderStatus,
		proposalID, p.IdempotencyKey, payloadJSON,
	))
	if err != nil {
		return nil, false, fmt.Errorf("insert catalog sell order: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("commit catalog sell order: %w", err)
	}
	return inserted, true, nil
}

// CatalogUseParams carries all validated inputs for ExecuteCatalogUse.
type CatalogUseParams struct {
	CampaignID     uuid.UUID
	UserID         string
	ItemKey        string
	ItemName       string
	ItemRef        string
	Quantity       int
	ApprovalMode   campaignpack.ApprovalMode
	IdempotencyKey string
	CorrelationID  string
}

// ExecuteCatalogUse atomically validates idempotency and owned VTT inventory
// (subtracting any pending/dispatched remove_item and use_item outbox mutations
// so a player can never double-use or use-and-sell the same consumable before
// Foundry re-syncs), then inside the same Postgres transaction:
//   - auto mode: enqueues a use_item VTT mutation, records the catalog_orders
//     audit row (order_kind='use'), and appends a campaign_ledger entry; or
//   - dm_review mode: creates a pending state_proposals row and records the
//     order as pending_review without emitting VTT mutations yet.
//
// Returns created=false with the existing order when idempotency_key was
// already processed.
func (s *Store) ExecuteCatalogUse(ctx context.Context, p CatalogUseParams) (*CatalogOrder, bool, error) {
	if p.Quantity < 1 {
		p.Quantity = 1
	}

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("begin catalog use tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 1) Serialize concurrent catalog transactions for this campaign.
	var campID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM campaigns WHERE id=$1 FOR UPDATE`, p.CampaignID).Scan(&campID); err != nil {
		return nil, false, fmt.Errorf("lock campaign %s: %w", p.CampaignID, err)
	}

	// 2) Idempotency check.
	existing, err := scanCatalogOrder(tx.QueryRow(ctx,
		`SELECT `+catalogOrderCols+` FROM catalog_orders WHERE campaign_id=$1 AND idempotency_key=$2`,
		p.CampaignID, p.IdempotencyKey,
	))
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, fmt.Errorf("check catalog use idempotency: %w", err)
	}

	// 3) Lock the player's synced VTT character snapshot (FOR UPDATE OF s).
	snap, err := lockCharacterSnapshotByUserTx(ctx, tx, p.CampaignID, p.UserID)
	if err != nil {
		return nil, false, err
	}
	if snap == nil {
		return nil, false, catalog.ErrNoSyncedSheet
	}

	// 4) Validate owned inventory minus pending/dispatched remove_item and
	// use_item deltas so a player can never double-use or use-and-sell before
	// Foundry re-syncs.
	pendingRemoved, err := pendingRemovedItemsTx(ctx, tx, p.CampaignID, snap.ExternalActorID)
	if err != nil {
		return nil, false, err
	}
	if err := catalog.ValidateUseInventory(snap, p.ItemName, p.Quantity, pendingRemoved); err != nil {
		return nil, false, err
	}

	orderID := uuid.New()
	orderPayload := map[string]any{
		"order_id":       orderID.String(),
		"order_kind":     string(catalog.OrderKindUse),
		"item_key":       p.ItemKey,
		"item_name":      p.ItemName,
		"item_ref":       p.ItemRef,
		"quantity":       p.Quantity,
		"external_actor": snap.ExternalActorID,
	}
	payloadJSON, err := marshalJSONObject(orderPayload)
	if err != nil {
		return nil, false, fmt.Errorf("marshal catalog use payload: %w", err)
	}

	orderStatus := "completed"
	var proposalID *uuid.UUID

	if p.ApprovalMode == campaignpack.ApprovalModeDMReview {
		orderStatus = "pending_review"
		propID := uuid.New()
		summary := fmt.Sprintf("%s requested to use %dx %s", snap.Name, p.Quantity, p.ItemName)
		if _, err := tx.Exec(ctx,
			`INSERT INTO state_proposals
				(id, campaign_id, proposal_kind, action, entity_kind, entity_name, patch, explanation, evidence, confidence)
			 VALUES ($1, $2, 'ledger', 'create', 'catalog_order', $3, $4, $5, $6, 1.0)`,
			propID, p.CampaignID, p.ItemName, payloadJSON, summary, fmt.Sprintf("item_key=%s", p.ItemKey),
		); err != nil {
			return nil, false, fmt.Errorf("insert catalog use review proposal: %w", err)
		}
		proposalID = &propID
	} else {
		muts, err := catalog.BuildUseMutations(catalog.UseMutationSpec{
			OrderID:         orderID,
			CampaignID:      p.CampaignID,
			ExternalActorID: snap.ExternalActorID,
			UserID:          p.UserID,
			ItemKey:         p.ItemKey,
			ItemName:        p.ItemName,
			ItemRef:         p.ItemRef,
			Quantity:        p.Quantity,
			CorrelationID:   p.CorrelationID,
		})
		if err != nil {
			return nil, false, err
		}
		for _, m := range muts {
			if err := insertVTTMutationTx(ctx, tx, m); err != nil {
				return nil, false, err
			}
		}

		if err := insertLedgerEntryTx(ctx, tx, LedgerEntry{
			CampaignID: p.CampaignID,
			Kind:       catalog.ApprovalKindCatalog,
			Title:      p.ItemName,
			Summary:    fmt.Sprintf("%s used %dx %s.", snap.Name, p.Quantity, p.ItemName),
			Evidence:   fmt.Sprintf("item_key=%s", p.ItemKey),
			Payload:    orderPayload,
			ApprovedBy: "auto",
		}); err != nil {
			return nil, false, fmt.Errorf("insert catalog use ledger entry: %w", err)
		}
	}

	inserted, err := scanCatalogOrder(tx.QueryRow(ctx,
		`INSERT INTO catalog_orders
			(id, campaign_id, user_id, external_actor_id, order_kind, item_key, item_name,
			 quantity, currency_key, currency_cost, clock_key, clock_cost, status,
			 proposal_id, idempotency_key, payload)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, '', 0, '', 0, $9, $10, $11, $12)
		 RETURNING `+catalogOrderCols,
		orderID, p.CampaignID, p.UserID, snap.ExternalActorID, string(catalog.OrderKindUse), p.ItemKey, p.ItemName,
		p.Quantity, orderStatus, proposalID, p.IdempotencyKey, payloadJSON,
	))
	if err != nil {
		return nil, false, fmt.Errorf("insert catalog use order: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("commit catalog use order: %w", err)
	}
	return inserted, true, nil
}

// ListCatalogOrders returns recent catalog orders for userID in campaignID.
func (s *Store) ListCatalogOrders(ctx context.Context, campaignID uuid.UUID, userID string, limit int) ([]CatalogOrder, error) {
	if limit <= 0 {
		limit = defaultCatalogOrderLimit
	}
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+catalogOrderCols+`
		 FROM catalog_orders
		 WHERE campaign_id=$1 AND user_id=$2
		 ORDER BY created_at DESC
		 LIMIT $3`,
		campaignID, userID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list catalog orders: %w", err)
	}
	defer rows.Close()

	var out []CatalogOrder
	for rows.Next() {
		o, err := scanCatalogOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

// PendingCurrencyDebitsByActor returns a map of currency_key -> sum of negative
// pending/dispatched deltas for an actor so /shop can display true spendable balances.
func (s *Store) PendingCurrencyDebitsByActor(ctx context.Context, campaignID uuid.UUID, externalActorID string) (map[string]int64, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT currency_key, COALESCE(SUM(currency_delta), 0)
		 FROM vtt_mutation_outbox
		 WHERE campaign_id=$1 AND external_actor_id=$2
		   AND status IN ('pending','dispatched') AND currency_delta < 0
		 GROUP BY currency_key`,
		campaignID, externalActorID,
	)
	if err != nil {
		return nil, fmt.Errorf("sum pending currency debits: %w", err)
	}
	defer rows.Close()

	out := map[string]int64{}
	for rows.Next() {
		var k string
		var sum int64
		if err := rows.Scan(&k, &sum); err != nil {
			return nil, err
		}
		out[k] = sum
	}
	return out, rows.Err()
}

func lockCharacterSnapshotByUserTx(ctx context.Context, tx pgx.Tx, campaignID uuid.UUID, discordUserID string) (*vtt.SheetSnapshot, error) {
	snap, err := scanCharacterSnapshot(tx.QueryRow(ctx,
		`SELECT s.id, s.campaign_id, s.external_actor_id, l.discord_user_id, s.name, s.actor_type,
		        COALESCE(s.system_data, '{}'::jsonb), s.version, s.synced_at
		 FROM vtt_actor_links l
		 JOIN vtt_character_snapshots s
		   ON s.campaign_id = l.campaign_id
		  AND s.external_actor_id = l.external_actor_id
		 WHERE l.campaign_id=$1 AND l.discord_user_id=$2
		 ORDER BY l.is_primary DESC, l.updated_at DESC, s.synced_at DESC
		 LIMIT 1
		 FOR UPDATE OF s`,
		campaignID, discordUserID,
	))
	if err == nil {
		return snap, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("lock linked character snapshot for user %s: %w", discordUserID, err)
	}

	snap, err = scanCharacterSnapshot(tx.QueryRow(ctx,
		`SELECT `+vttSnapshotCols+`
		 FROM vtt_character_snapshots
		 WHERE campaign_id=$1 AND discord_user_id=$2
		   AND NOT EXISTS (
		     SELECT 1 FROM vtt_actor_links l
		     WHERE l.campaign_id = vtt_character_snapshots.campaign_id
		       AND l.external_actor_id = vtt_character_snapshots.external_actor_id
		   )
		 ORDER BY synced_at DESC
		 LIMIT 1
		 FOR UPDATE`,
		campaignID, discordUserID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lock character snapshot for user %s: %w", discordUserID, err)
	}
	return snap, nil
}

func pendingRemovedItemsTx(ctx context.Context, tx pgx.Tx, campaignID uuid.UUID, externalActorID string) (map[string]int64, error) {
	rows, err := tx.Query(ctx,
		`SELECT LOWER(TRIM(COALESCE(payload->>'name', ''))), COALESCE(SUM((payload->>'quantity')::bigint), 0)
		 FROM vtt_mutation_outbox
		 WHERE campaign_id=$1 AND external_actor_id=$2
		   AND kind IN ('remove_item','use_item') AND status IN ('pending','dispatched')
		   AND payload ? 'name' AND payload ? 'quantity'
		 GROUP BY LOWER(TRIM(COALESCE(payload->>'name', '')))`,
		campaignID, externalActorID,
	)
	if err != nil {
		return nil, fmt.Errorf("sum pending removed items: %w", err)
	}
	defer rows.Close()

	out := map[string]int64{}
	for rows.Next() {
		var name string
		var qty int64
		if err := rows.Scan(&name, &qty); err != nil {
			return nil, err
		}
		if name != "" && qty > 0 {
			out[name] = qty
		}
	}
	return out, rows.Err()
}

func checkClockCapacityTx(ctx context.Context, tx pgx.Tx, campaignID uuid.UUID, key string, cost int64) error {
	var (
		current    int64
		maxVal     int64
		hardCapped bool
	)
	err := tx.QueryRow(ctx,
		`SELECT current_value, max_value, hard_capped
		 FROM campaign_clocks
		 WHERE campaign_id=$1 AND key=$2`,
		campaignID, key,
	).Scan(&current, &maxVal, &hardCapped)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: clock %q", trackers.ErrNotFound, key)
	}
	if err != nil {
		return fmt.Errorf("check clock %q: %w", key, err)
	}
	_, err = trackers.ApplyClockDelta(trackers.Clock{
		CurrentValue: current,
		MaxValue:     maxVal,
		HardCapped:   hardCapped,
	}, -cost)
	return err
}

func spendClockInTx(ctx context.Context, tx pgx.Tx, campaignID uuid.UUID, key string, cost int64, actorUserID, reason, idem string) error {
	var (
		clockID    uuid.UUID
		current    int64
		maxVal     int64
		hardCapped bool
	)
	err := tx.QueryRow(ctx,
		`SELECT id, current_value, max_value, hard_capped
		 FROM campaign_clocks
		 WHERE campaign_id=$1 AND key=$2
		 FOR UPDATE`,
		campaignID, key,
	).Scan(&clockID, &current, &maxVal, &hardCapped)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: clock %q", trackers.ErrNotFound, key)
	}
	if err != nil {
		return fmt.Errorf("lock clock %q: %w", key, err)
	}
	nextVal, err := trackers.ApplyClockDelta(trackers.Clock{
		CurrentValue: current,
		MaxValue:     maxVal,
		HardCapped:   hardCapped,
	}, -cost)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE campaign_clocks SET current_value=$2, updated_at=now() WHERE id=$1`,
		clockID, nextVal,
	); err != nil {
		return fmt.Errorf("update clock %q: %w", key, err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO tracker_ledger
			(campaign_id, target_kind, target_key, character_id, actor_user_id,
			 source, delta, resulting_value, reason, idempotency_key)
		 VALUES ($1, $2, $3, NULL, $4, 'catalog', $5, $6, $7, $8)
		 ON CONFLICT (campaign_id, idempotency_key) DO NOTHING`,
		campaignID, string(trackers.TargetKindClock), key, actorUserID, -cost, nextVal, trimReason(reason), idem,
	); err != nil {
		return fmt.Errorf("insert clock spend ledger: %w", err)
	}
	return nil
}

func insertVTTMutationTx(ctx context.Context, tx pgx.Tx, m vtt.Mutation) error {
	if err := vtt.ValidateMutation(m); err != nil {
		return fmt.Errorf("validate vtt mutation %s: %w", m.Kind, err)
	}
	payloadJSON, err := marshalJSONObject(m.Payload)
	if err != nil {
		return fmt.Errorf("marshal vtt mutation payload: %w", err)
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO vtt_mutation_outbox
			(campaign_id, external_actor_id, discord_user_id, kind, payload, currency_key, currency_delta, idempotency_key, correlation_id, status)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'pending')
		 ON CONFLICT (campaign_id, idempotency_key) DO NOTHING`,
		m.CampaignID, m.ExternalActorID, m.DiscordUserID, string(m.Kind), payloadJSON,
		m.CurrencyKey, m.CurrencyDelta, m.IdempotencyKey, m.CorrelationID,
	)
	if err != nil {
		return fmt.Errorf("insert vtt mutation %s: %w", m.Kind, err)
	}
	return nil
}
