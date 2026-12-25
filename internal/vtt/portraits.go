package vtt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
)

const (
	// MaxPortraitImageBytes caps decoded portrait images synced from an external
	// VTT at 5 MiB, matching /portrait set so gateway pod memory stays bounded
	// and multimodal /v1/images/edits requests remain within upstream limits.
	MaxPortraitImageBytes = 5 << 20

	// portraitJSONEnvelopeBytes reserves headroom for JSON field names, actor
	// metadata, and formatting around the base64-encoded portrait payload.
	portraitJSONEnvelopeBytes = 4096

	// maxPortraitRequestBodyBytes derives the HTTP body cap for
	// POST /api/vtt/v1/portraits from MaxPortraitImageBytes (base64 expands raw
	// bytes by 4/3, rounded up to a 4-byte quantum, plus the JSON envelope).
	maxPortraitRequestBodyBytes int64 = ((MaxPortraitImageBytes+2)/3)*4 + portraitJSONEnvelopeBytes

	// PortraitKindCharacter is the reference_portraits.subject_kind value for
	// player characters, matching db.PortraitKindCharacter and worker/art.go.
	PortraitKindCharacter = "character"

	// PortraitSourceManual and PortraitSourceVTTSync distinguish human-uploaded
	// /portrait set rows from automatic VTT avatar syncs.
	PortraitSourceManual  = "manual"
	PortraitSourceVTTSync = "vtt_sync"

	// portraitSyncUploader records provenance in reference_portraits.uploaded_by
	// for automatically synced VTT avatars.
	portraitSyncUploader = "vtt_sync"
)

// PortraitRecord is the narrow view of reference_portraits needed by the VTT
// bridge portrait ingest endpoint.
type PortraitRecord struct {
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
}

// PortraitStore is the narrow persistence slice needed by POST /api/vtt/v1/portraits.
// Implemented by *db.Store.
type PortraitStore interface {
	GetVTTPortrait(ctx context.Context, campaignID uuid.UUID, subjectKind, subjectKey string) (*PortraitRecord, error)
	UpsertSyncedVTTPortrait(ctx context.Context, p PortraitRecord) (updated bool, err error)
	GetVTTCharacterName(ctx context.Context, campaignID, playerCharacterID uuid.UUID) (string, error)
}

// PortraitBlobStore is the narrow slice of object storage needed to persist
// and clean up synced portrait blobs. Implemented by *storage.Store.
type PortraitBlobStore interface {
	Put(ctx context.Context, key, contentType string, r io.Reader) (string, error)
	DeletePrefix(ctx context.Context, prefix string) (int, error)
}

// WithPortraitSync enables POST /api/vtt/v1/portraits on the VTT bridge handler.
// Passing nil for either store leaves the endpoint disabled (returning 501) so
// deployments without object storage never panic on nil interfaces.
func WithPortraitSync(portraits PortraitStore, blobs PortraitBlobStore) HandlerOption {
	return func(h *handler) {
		h.portraitStore = portraits
		h.portraitBlobs = blobs
	}
}

type syncPortraitRequest struct {
	ExternalActorID string `json:"external_actor_id"`
	ActorName       string `json:"actor_name"`
	ImageB64        string `json:"image_b64"`
	ContentSHA256   string `json:"content_sha256,omitempty"`
}

type syncPortraitResponse struct {
	Status        string `json:"status"`
	SubjectKey    string `json:"subject_key,omitempty"`
	ContentSHA256 string `json:"content_sha256,omitempty"`
}

func (h *handler) handleSyncPortrait(w http.ResponseWriter, r *http.Request) {
	tok, ok := bridgeTokenFromContext(r.Context())
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if h.portraitStore == nil || h.portraitBlobs == nil {
		writeJSONError(w, http.StatusNotImplemented, "portrait sync is not configured")
		return
	}
	log := logging.FromContext(r.Context(), h.log)

	var req syncPortraitRequest
	if !decodeJSONBodyWithLimit(w, r, &req, maxPortraitRequestBodyBytes) {
		return
	}

	actorID := strings.TrimSpace(req.ExternalActorID)
	actorName := strings.TrimSpace(req.ActorName)
	imageB64 := strings.TrimSpace(req.ImageB64)
	claimedHash := strings.TrimSpace(req.ContentSHA256)

	if actorID == "" {
		writeJSONError(w, http.StatusBadRequest, "external_actor_id is required")
		return
	}
	if actorName == "" {
		writeJSONError(w, http.StatusBadRequest, "actor_name is required")
		return
	}
	if imageB64 == "" {
		writeJSONError(w, http.StatusBadRequest, "image_b64 is required")
		return
	}

	raw, err := base64.StdEncoding.DecodeString(imageB64)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "image_b64 is not valid base64")
		return
	}
	if len(raw) == 0 {
		writeJSONError(w, http.StatusBadRequest, "image payload is empty")
		return
	}
	if len(raw) > MaxPortraitImageBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "image exceeds maximum size of 5 MiB")
		return
	}

	contentType, ext, err := sniffPortraitImage(raw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	sum := sha256.Sum256(raw)
	computedHash := hex.EncodeToString(sum[:])
	if claimedHash != "" && !strings.EqualFold(claimedHash, computedHash) {
		writeJSONError(w, http.StatusBadRequest, "content_sha256 does not match decoded image payload")
		return
	}

	subjectKey, subjectName, err := h.resolvePortraitSubject(r.Context(), tok.CampaignID, actorID, actorName)
	if err != nil {
		log.Error("resolve portrait subject failed", "actor_id", actorID, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to resolve portrait subject")
		return
	}

	var oldKey string
	existing, err := h.portraitStore.GetVTTPortrait(r.Context(), tok.CampaignID, PortraitKindCharacter, subjectKey)
	if err != nil && !errors.Is(err, ErrNotFound) {
		log.Error("check existing vtt portrait failed", "subject_key", subjectKey, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to check existing portrait")
		return
	}
	if existing != nil {
		if existing.Source == PortraitSourceManual {
			writeJSON(w, http.StatusOK, syncPortraitResponse{
				Status:     "skipped_manual",
				SubjectKey: subjectKey,
			})
			return
		}
		if existing.ContentSHA256 != "" && existing.ContentSHA256 == computedHash {
			writeJSON(w, http.StatusOK, syncPortraitResponse{
				Status:        "unchanged",
				SubjectKey:    subjectKey,
				ContentSHA256: computedHash,
			})
			return
		}
		oldKey = existing.StorageKey
	}

	newKey := portraitStorageKey(tok.CampaignID, PortraitKindCharacter, subjectKey, ext)
	if _, err := h.portraitBlobs.Put(r.Context(), newKey, contentType, bytes.NewReader(raw)); err != nil {
		log.Error("upload vtt portrait to storage failed", "subject_key", subjectKey, "storage_key", newKey, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to store portrait image")
		return
	}

	updated, err := h.portraitStore.UpsertSyncedVTTPortrait(r.Context(), PortraitRecord{
		CampaignID:    tok.CampaignID,
		SubjectKind:   PortraitKindCharacter,
		SubjectKey:    subjectKey,
		SubjectName:   subjectName,
		StorageKey:    newKey,
		ContentType:   contentType,
		SizeBytes:     int64(len(raw)),
		UploadedBy:    portraitSyncUploader,
		Source:        PortraitSourceVTTSync,
		ContentSHA256: computedHash,
	})
	if err != nil {
		log.Error("upsert synced vtt portrait failed", "subject_key", subjectKey, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to save portrait metadata")
		return
	}

	if !updated {
		status := "unchanged"
		cur, gerr := h.portraitStore.GetVTTPortrait(r.Context(), tok.CampaignID, PortraitKindCharacter, subjectKey)
		if gerr == nil && cur != nil {
			if cur.Source == PortraitSourceManual {
				status = "skipped_manual"
			}
			// Only remove the newly uploaded object if the winning row points
			// at a different storage key (e.g. different extension); never
			// delete the object referenced by the winning row.
			if cur.StorageKey != newKey {
				if _, derr := h.portraitBlobs.DeletePrefix(r.Context(), newKey); derr != nil {
					log.Warn("cleanup superseded race portrait object failed", "key", newKey, "err", derr)
				}
			}
		}
		writeJSON(w, http.StatusOK, syncPortraitResponse{
			Status:     status,
			SubjectKey: subjectKey,
		})
		return
	}

	// Best-effort cleanup when the image extension changed (e.g. .png -> .webp)
	// so stale blobs do not accumulate in S3.
	if oldKey != "" && oldKey != newKey {
		if _, derr := h.portraitBlobs.DeletePrefix(r.Context(), oldKey); derr != nil {
			log.Warn("delete superseded vtt portrait object failed", "old_key", oldKey, "err", derr)
		}
	}

	log.Info("vtt portrait synced",
		"actor_id", actorID, "subject_key", subjectKey, "subject_name", subjectName,
		"content_type", contentType, "size_bytes", len(raw))
	writeJSON(w, http.StatusOK, syncPortraitResponse{
		Status:        "updated",
		SubjectKey:    subjectKey,
		ContentSHA256: computedHash,
	})
}

// resolvePortraitSubject maps an external VTT actor to the canonical
// reference_portraits (subject_key, subject_name) pair. Linked actors use
// their player_character_id UUID (matching manual /portrait set and worker/art.go);
// unlinked actors fall back to external_actor_id and actor_name.
func (h *handler) resolvePortraitSubject(
	ctx context.Context,
	campaignID uuid.UUID,
	actorID, actorName string,
) (subjectKey, subjectName string, err error) {
	subjectKey = actorID
	subjectName = actorName

	links, err := h.store.ListVTTActorLinks(ctx, campaignID)
	if err != nil {
		return "", "", fmt.Errorf("list actor links: %w", err)
	}
	for _, l := range links {
		if l.ExternalActorID == actorID && l.PlayerCharacterID != nil {
			subjectKey = l.PlayerCharacterID.String()
			pcName, nerr := h.portraitStore.GetVTTCharacterName(ctx, campaignID, *l.PlayerCharacterID)
			if nerr == nil && strings.TrimSpace(pcName) != "" {
				subjectName = strings.TrimSpace(pcName)
			}
			break
		}
	}
	return subjectKey, subjectName, nil
}

// sniffPortraitImage validates decoded bytes via http.DetectContentType,
// accepting only PNG, JPEG, and WebP (rejecting SVG, HTML, GIF, and arbitrary
// payloads regardless of source filename).
func sniffPortraitImage(data []byte) (contentType, ext string, err error) {
	detected := http.DetectContentType(data)
	switch detected {
	case "image/png":
		return "image/png", ".png", nil
	case "image/jpeg":
		return "image/jpeg", ".jpg", nil
	case "image/webp":
		return "image/webp", ".webp", nil
	default:
		return "", "", fmt.Errorf("unsupported image type %q (must be PNG, JPEG, or WebP)", detected)
	}
}

// portraitStorageKey builds a path-safe S3 object key under
// portraits/<campaign_id>/<subject_kind>/<sanitized_key><ext>, matching
// internal/gateway/handlers_portraits.go so manual and synced portraits share
// the exact same object layout.
func portraitStorageKey(campaignID uuid.UUID, kind, subjectKey, ext string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(subjectKey) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	safeKey := strings.Trim(b.String(), "_")
	if safeKey == "" {
		safeKey = "subject"
	}
	return fmt.Sprintf("portraits/%s/%s/%s%s", campaignID.String(), kind, safeKey, ext)
}
