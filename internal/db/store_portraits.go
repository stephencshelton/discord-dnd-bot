package db

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Portrait subject kind discriminators stored in reference_portraits.subject_kind.
const (
	PortraitKindCharacter   = "character"
	PortraitKindPersona     = "persona"
	PortraitKindWorldEntity = "world_entity"
)

// Portrait source discriminators stored in reference_portraits.source.
// Automatic VTT syncs write PortraitSourceVTTSync and never overwrite a row
// whose source is PortraitSourceManual.
const (
	PortraitSourceManual  = "manual"
	PortraitSourceVTTSync = "vtt_sync"
)

// ValidPortraitKind reports whether kind is one of the supported reference
// portrait subject kinds.
func ValidPortraitKind(kind string) bool {
	switch kind {
	case PortraitKindCharacter, PortraitKindPersona, PortraitKindWorldEntity:
		return true
	default:
		return false
	}
}

// ReferencePortrait links a campaign subject (player character, campaign-pack
// persona, or world entity) to a reference portrait image stored in object
// storage for multimodal /art generation.
type ReferencePortrait struct {
	CampaignID    uuid.UUID
	SubjectKind   string
	SubjectKey    string
	SubjectName   string
	StorageKey    string
	ContentType   string
	SizeBytes     int64
	UploadedBy    string
	Source        string
	ContentSHA256 string
	UpdatedAt     time.Time
}

// UpsertReferencePortrait creates or replaces a reference portrait record for
// (campaign_id, subject_kind, subject_key) and returns the stored row.
// Unset Source defaults to PortraitSourceManual so manual /portrait set
// overrides any prior automatic VTT sync.
func (s *Store) UpsertReferencePortrait(ctx context.Context, p ReferencePortrait) (*ReferencePortrait, error) {
	if p.Source == "" {
		p.Source = PortraitSourceManual
	}
	err := s.db.Pool.QueryRow(ctx,
		`INSERT INTO reference_portraits (
			campaign_id, subject_kind, subject_key, subject_name,
			storage_key, content_type, size_bytes, uploaded_by,
			source, content_sha256, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NOW())
		ON CONFLICT (campaign_id, subject_kind, subject_key) DO UPDATE SET
			subject_name   = EXCLUDED.subject_name,
			storage_key    = EXCLUDED.storage_key,
			content_type   = EXCLUDED.content_type,
			size_bytes     = EXCLUDED.size_bytes,
			uploaded_by    = EXCLUDED.uploaded_by,
			source         = EXCLUDED.source,
			content_sha256 = EXCLUDED.content_sha256,
			updated_at     = NOW()
		RETURNING updated_at`,
		p.CampaignID, p.SubjectKind, p.SubjectKey, p.SubjectName,
		p.StorageKey, p.ContentType, p.SizeBytes, p.UploadedBy,
		p.Source, p.ContentSHA256,
	).Scan(&p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// UpsertSyncedReferencePortrait inserts or updates a VTT-synced reference
// portrait while refusing to overwrite any manual /portrait set row or rewrite
// an unchanged SHA-256 digest. Returns updated=true only when a row was
// inserted or modified.
func (s *Store) UpsertSyncedReferencePortrait(ctx context.Context, p ReferencePortrait) (bool, error) {
	tag, err := s.db.Pool.Exec(ctx,
		`INSERT INTO reference_portraits (
			campaign_id, subject_kind, subject_key, subject_name,
			storage_key, content_type, size_bytes, uploaded_by,
			source, content_sha256, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NOW())
		ON CONFLICT (campaign_id, subject_kind, subject_key) DO UPDATE SET
			subject_name   = EXCLUDED.subject_name,
			storage_key    = EXCLUDED.storage_key,
			content_type   = EXCLUDED.content_type,
			size_bytes     = EXCLUDED.size_bytes,
			uploaded_by    = EXCLUDED.uploaded_by,
			source         = EXCLUDED.source,
			content_sha256 = EXCLUDED.content_sha256,
			updated_at     = NOW()
		WHERE reference_portraits.source != $11
		  AND reference_portraits.content_sha256 != EXCLUDED.content_sha256`,
		p.CampaignID, p.SubjectKind, p.SubjectKey, p.SubjectName,
		p.StorageKey, p.ContentType, p.SizeBytes, p.UploadedBy,
		PortraitSourceVTTSync, p.ContentSHA256, PortraitSourceManual,
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// GetReferencePortrait returns a single stored reference portrait, or
// ErrNotFound when none exists for the subject.
func (s *Store) GetReferencePortrait(ctx context.Context, campaignID uuid.UUID, subjectKind, subjectKey string) (*ReferencePortrait, error) {
	var p ReferencePortrait
	err := s.db.Pool.QueryRow(ctx,
		`SELECT campaign_id, subject_kind, subject_key, subject_name,
		        storage_key, content_type, size_bytes, uploaded_by,
		        source, content_sha256, updated_at
		 FROM reference_portraits
		 WHERE campaign_id = $1 AND subject_kind = $2 AND subject_key = $3`,
		campaignID, subjectKind, subjectKey,
	).Scan(
		&p.CampaignID, &p.SubjectKind, &p.SubjectKey, &p.SubjectName,
		&p.StorageKey, &p.ContentType, &p.SizeBytes, &p.UploadedBy,
		&p.Source, &p.ContentSHA256, &p.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ListReferencePortraits returns all stored reference portraits for a campaign,
// ordered deterministically by kind, case-insensitive name, and key.
func (s *Store) ListReferencePortraits(ctx context.Context, campaignID uuid.UUID) ([]ReferencePortrait, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT campaign_id, subject_kind, subject_key, subject_name,
		        storage_key, content_type, size_bytes, uploaded_by,
		        source, content_sha256, updated_at
		 FROM reference_portraits
		 WHERE campaign_id = $1
		 ORDER BY subject_kind, lower(subject_name), subject_key`,
		campaignID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ReferencePortrait
	for rows.Next() {
		var p ReferencePortrait
		if err := rows.Scan(
			&p.CampaignID, &p.SubjectKind, &p.SubjectKey, &p.SubjectName,
			&p.StorageKey, &p.ContentType, &p.SizeBytes, &p.UploadedBy,
			&p.Source, &p.ContentSHA256, &p.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeleteReferencePortrait removes the stored reference portrait metadata for
// (campaign_id, subject_kind, subject_key). Deleting a non-existent row is a
// no-op.
func (s *Store) DeleteReferencePortrait(ctx context.Context, campaignID uuid.UUID, subjectKind, subjectKey string) error {
	_, err := s.db.Pool.Exec(ctx,
		`DELETE FROM reference_portraits
		 WHERE campaign_id = $1 AND subject_kind = $2 AND subject_key = $3`,
		campaignID, subjectKind, subjectKey,
	)
	return err
}
