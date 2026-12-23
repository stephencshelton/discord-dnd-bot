package vtt

import (
	"context"

	"github.com/google/uuid"
)

// Store defines the persistence operations required by the VTT bridge HTTP API
// and bot-side callers. *db.Store implements this interface.
type Store interface {
	// Bridge token lifecycle.
	CreateBridgeToken(ctx context.Context, campaignID uuid.UUID, label, tokenHash string) (*BridgeToken, error)
	RevokeBridgeToken(ctx context.Context, campaignID, tokenID uuid.UUID) error
	LookupActiveBridgeToken(ctx context.Context, tokenHash string) (*BridgeToken, error)
	ListBridgeTokens(ctx context.Context, campaignID uuid.UUID) ([]BridgeToken, error)

	// Character sheet snapshots and actor links.
	UpsertCharacterSnapshot(ctx context.Context, snap SheetSnapshot) (*SheetSnapshot, error)
	GetCharacterSnapshotByActor(ctx context.Context, campaignID uuid.UUID, externalActorID string) (*SheetSnapshot, error)
	GetCharacterSnapshotByUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (*SheetSnapshot, error)
	ListCharacterSnapshots(ctx context.Context, campaignID uuid.UUID) ([]SheetSnapshot, error)
	UpsertVTTActorLink(ctx context.Context, link ActorLink) (*ActorLink, error)
	DeleteVTTActorLink(ctx context.Context, campaignID uuid.UUID, externalActorID string) error
	ListVTTActorLinks(ctx context.Context, campaignID uuid.UUID) ([]ActorLink, error)
	ListVTTActorsWithLinks(ctx context.Context, campaignID uuid.UUID) ([]ActorWithLink, error)

	// Mutation outbox.
	EnqueueMutation(ctx context.Context, m Mutation) (*Mutation, error)
	EnqueueCurrencySpend(ctx context.Context, m Mutation) (*Mutation, error)
	ListPendingOutboxByActor(ctx context.Context, campaignID uuid.UUID, externalActorID string) ([]Mutation, error)
	ClaimPendingMutations(ctx context.Context, campaignID uuid.UUID, limit int) ([]Mutation, error)
	AckMutation(ctx context.Context, campaignID, mutationID uuid.UUID, status MutationStatus, errMsg string) (*Mutation, error)
}
