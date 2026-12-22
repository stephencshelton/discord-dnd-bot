package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// defaultLedgerLimit bounds ledger queries when the caller omits or passes a
// non-positive limit, preventing unbounded scans on long-running campaigns.
const defaultLedgerLimit = 50

const ledgerCols = `id, campaign_id, session_id, proposal_id, kind, title,
	COALESCE(summary,''), COALESCE(evidence,''), COALESCE(payload,'{}'::jsonb),
	COALESCE(approved_by,''), created_at`

func scanLedgerEntry(row pgx.Row) (*LedgerEntry, error) {
	var (
		e       LedgerEntry
		payload []byte
	)
	if err := row.Scan(
		&e.ID, &e.CampaignID, &e.SessionID, &e.ProposalID,
		&e.Kind, &e.Title, &e.Summary, &e.Evidence, &payload,
		&e.ApprovedBy, &e.CreatedAt,
	); err != nil {
		return nil, err
	}
	e.Payload = unmarshalMetadata(payload)
	return &e, nil
}

func collectLedgerEntries(rows pgx.Rows) ([]LedgerEntry, error) {
	var out []LedgerEntry
	for rows.Next() {
		e, err := scanLedgerEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// InsertLedgerEntry inserts an entry into campaign_ledger. When ProposalID is
// set, ON CONFLICT (proposal_id) WHERE proposal_id IS NOT NULL DO NOTHING
// guarantees idempotent writes under proposal-approval retries.
func (s *Store) InsertLedgerEntry(ctx context.Context, entry LedgerEntry) (*LedgerEntry, error) {
	payload, err := marshalMetadata(entry.Payload)
	if err != nil {
		return nil, fmt.Errorf("marshal ledger payload: %w", err)
	}
	entry.Kind = proposalKindOrDefault(entry.Kind)
	err = s.db.Pool.QueryRow(ctx,
		`INSERT INTO campaign_ledger
		   (campaign_id, session_id, proposal_id, kind, title, summary, evidence, payload, approved_by)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		 ON CONFLICT (proposal_id) WHERE proposal_id IS NOT NULL DO NOTHING
		 RETURNING id, created_at`,
		entry.CampaignID, entry.SessionID, entry.ProposalID, entry.Kind,
		entry.Title, entry.Summary, entry.Evidence, payload, entry.ApprovedBy).
		Scan(&entry.ID, &entry.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Conflict on proposal_id — entry already recorded; fetch existing row
		// so the caller receives its persisted ID and timestamp.
		if entry.ProposalID != nil {
			existing, ferr := scanLedgerEntry(s.db.Pool.QueryRow(ctx,
				`SELECT `+ledgerCols+` FROM campaign_ledger WHERE proposal_id=$1`, *entry.ProposalID))
			if ferr != nil {
				return nil, fmt.Errorf("fetch existing ledger entry: %w", ferr)
			}
			return existing, nil
		}
		return &entry, nil
	}
	if err != nil {
		return nil, fmt.Errorf("insert ledger entry: %w", err)
	}
	return &entry, nil
}

// insertLedgerEntryTx writes an idempotent ledger row within an existing
// transaction (used by ApproveProposal and ApproveLedgerOnlyProposal so the
// status transition and ledger record commit atomically).
func insertLedgerEntryTx(ctx context.Context, tx pgx.Tx, entry LedgerEntry) error {
	payload, err := marshalMetadata(entry.Payload)
	if err != nil {
		return fmt.Errorf("marshal ledger payload: %w", err)
	}
	entry.Kind = proposalKindOrDefault(entry.Kind)
	if _, err := tx.Exec(ctx,
		`INSERT INTO campaign_ledger
		   (campaign_id, session_id, proposal_id, kind, title, summary, evidence, payload, approved_by)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		 ON CONFLICT (proposal_id) WHERE proposal_id IS NOT NULL DO NOTHING`,
		entry.CampaignID, entry.SessionID, entry.ProposalID, entry.Kind,
		entry.Title, entry.Summary, entry.Evidence, payload, entry.ApprovedBy); err != nil {
		return fmt.Errorf("insert ledger entry: %w", err)
	}
	return nil
}

// ListLedgerEntries returns the most recent ledger entries for a campaign,
// optionally filtered by kind (empty kind returns all kinds).
func (s *Store) ListLedgerEntries(ctx context.Context, campaignID uuid.UUID, kind string, limit int) ([]LedgerEntry, error) {
	if limit <= 0 {
		limit = defaultLedgerLimit
	}
	var (
		rows pgx.Rows
		err  error
	)
	if kind == "" {
		rows, err = s.db.Pool.Query(ctx,
			`SELECT `+ledgerCols+` FROM campaign_ledger
			 WHERE campaign_id=$1
			 ORDER BY created_at DESC, id DESC
			 LIMIT $2`, campaignID, limit)
	} else {
		rows, err = s.db.Pool.Query(ctx,
			`SELECT `+ledgerCols+` FROM campaign_ledger
			 WHERE campaign_id=$1 AND kind=$2
			 ORDER BY created_at DESC, id DESC
			 LIMIT $3`, campaignID, kind, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectLedgerEntries(rows)
}

// ListLedgerEntriesSince returns ledger entries for a campaign created at or
// after since, newest first.
func (s *Store) ListLedgerEntriesSince(ctx context.Context, campaignID uuid.UUID, since time.Time, limit int) ([]LedgerEntry, error) {
	if limit <= 0 {
		limit = defaultLedgerLimit
	}
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+ledgerCols+` FROM campaign_ledger
		 WHERE campaign_id=$1 AND created_at >= $2
		 ORDER BY created_at DESC, id DESC
		 LIMIT $3`, campaignID, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectLedgerEntries(rows)
}
