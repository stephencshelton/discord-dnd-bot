package vtt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// Minimal valid image headers recognized by http.DetectContentType.
var (
	testPortraitPNG  = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01")
	testPortraitJPEG = []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00")
	testPortraitWebP = []byte("RIFF\x18\x00\x00\x00WEBPVP8 \x0c\x00\x00\x00\x00\x00\x00\x00")
)

type memPortraitStore struct {
	mu              sync.Mutex
	rows            map[string]PortraitRecord
	pcNames         map[uuid.UUID]string
	forceRaceManual bool
}

func newMemPortraitStore() *memPortraitStore {
	return &memPortraitStore{
		rows:    make(map[string]PortraitRecord),
		pcNames: make(map[uuid.UUID]string),
	}
}

func (m *memPortraitStore) key(campaignID uuid.UUID, kind, subjectKey string) string {
	return campaignID.String() + "|" + kind + "|" + subjectKey
}

func (m *memPortraitStore) GetVTTPortrait(_ context.Context, campaignID uuid.UUID, subjectKind, subjectKey string) (*PortraitRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.rows[m.key(campaignID, subjectKind, subjectKey)]
	if !ok {
		return nil, ErrNotFound
	}
	cp := p
	return &cp, nil
}

func (m *memPortraitStore) UpsertSyncedVTTPortrait(_ context.Context, p PortraitRecord) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.key(p.CampaignID, p.SubjectKind, p.SubjectKey)
	if m.forceRaceManual {
		// Simulate a concurrent manual /portrait set winning the race between
		// GetVTTPortrait and UpsertSyncedVTTPortrait.
		m.rows[k] = PortraitRecord{
			CampaignID:    p.CampaignID,
			SubjectKind:   p.SubjectKind,
			SubjectKey:    p.SubjectKey,
			SubjectName:   p.SubjectName,
			StorageKey:    portraitStorageKey(p.CampaignID, p.SubjectKind, p.SubjectKey, ".jpg"),
			ContentType:   "image/jpeg",
			Source:        PortraitSourceManual,
			ContentSHA256: "manual-winner-hash",
		}
		return false, nil
	}
	if cur, ok := m.rows[k]; ok {
		if cur.Source == PortraitSourceManual || cur.ContentSHA256 == p.ContentSHA256 {
			return false, nil
		}
	}
	p.Source = PortraitSourceVTTSync
	m.rows[k] = p
	return true, nil
}

func (m *memPortraitStore) GetVTTCharacterName(_ context.Context, _ uuid.UUID, playerCharacterID uuid.UUID) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name, ok := m.pcNames[playerCharacterID]
	if !ok {
		return "", ErrNotFound
	}
	return name, nil
}

type memPortraitBlobStore struct {
	mu              sync.Mutex
	objects         map[string][]byte
	contentTypes    map[string]string
	putCount        int
	deletedPrefixes []string
}

func newMemPortraitBlobStore() *memPortraitBlobStore {
	return &memPortraitBlobStore{
		objects:      make(map[string][]byte),
		contentTypes: make(map[string]string),
	}
}

func (m *memPortraitBlobStore) Put(_ context.Context, key, contentType string, r io.Reader) (string, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.putCount++
	m.objects[key] = data
	m.contentTypes[key] = contentType
	return key, nil
}

func (m *memPortraitBlobStore) DeletePrefix(_ context.Context, prefix string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletedPrefixes = append(m.deletedPrefixes, prefix)
	deleted := 0
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			delete(m.objects, k)
			deleted++
		}
	}
	return deleted, nil
}

type portraitTestEnv struct {
	handler    http.Handler
	vttStore   *memStore
	portraits  *memPortraitStore
	blobs      *memPortraitBlobStore
	campaignID uuid.UUID
	token      string
}

func newPortraitTestEnv(t *testing.T, enableSync bool) *portraitTestEnv {
	t.Helper()
	vttStore := newMemStore()
	campaignID := uuid.New()
	rawToken, tokenHash, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if _, err := vttStore.CreateBridgeToken(context.Background(), campaignID, "portrait-test", tokenHash); err != nil {
		t.Fatalf("CreateBridgeToken: %v", err)
	}
	portraits := newMemPortraitStore()
	blobs := newMemPortraitBlobStore()
	var opts []HandlerOption
	if enableSync {
		opts = append(opts, WithPortraitSync(portraits, blobs))
	}
	return &portraitTestEnv{
		handler:    NewHandler(vttStore, slog.Default(), opts...),
		vttStore:   vttStore,
		portraits:  portraits,
		blobs:      blobs,
		campaignID: campaignID,
		token:      rawToken,
	}
}

func (e *portraitTestEnv) postPortrait(t *testing.T, body any) *httptest.ResponseRecorder {
	t.Helper()
	buf, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/vtt/v1/portraits", bytes.NewReader(buf))
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestSyncPortraitDisabledReturns501 guards that deployments without object
// storage configured return 501 cleanly instead of panicking on nil interfaces.
func TestSyncPortraitDisabledReturns501(t *testing.T) {
	env := newPortraitTestEnv(t, false)
	rec := env.postPortrait(t, map[string]string{
		"external_actor_id": "Actor.1",
		"actor_name":        "Valeros",
		"image_b64":         base64.StdEncoding.EncodeToString(testPortraitPNG),
	})
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 (body: %s)", rec.Code, rec.Body.String())
	}
}

// TestSyncPortraitValidation guards that POST /api/vtt/v1/portraits rejects
// SVGs, HTML, invalid base64, mismatched hashes, missing fields, and >5 MiB images.
func TestSyncPortraitValidation(t *testing.T) {
	env := newPortraitTestEnv(t, true)

	cases := []struct {
		name       string
		body       map[string]string
		wantStatus int
	}{
		{
			name: "missing external_actor_id",
			body: map[string]string{
				"actor_name": "Valeros",
				"image_b64":  base64.StdEncoding.EncodeToString(testPortraitPNG),
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "missing actor_name",
			body: map[string]string{
				"external_actor_id": "Actor.1",
				"image_b64":         base64.StdEncoding.EncodeToString(testPortraitPNG),
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "invalid base64",
			body: map[string]string{
				"external_actor_id": "Actor.1",
				"actor_name":        "Valeros",
				"image_b64":         "!!!not-base64!!!",
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "rejects SVG payload",
			body: map[string]string{
				"external_actor_id": "Actor.1",
				"actor_name":        "Valeros",
				"image_b64":         base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)),
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "rejects HTML payload",
			body: map[string]string{
				"external_actor_id": "Actor.1",
				"actor_name":        "Valeros",
				"image_b64":         base64.StdEncoding.EncodeToString([]byte(`<!doctype html><html><body>hi</body></html>`)),
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "rejects mismatched content_sha256",
			body: map[string]string{
				"external_actor_id": "Actor.1",
				"actor_name":        "Valeros",
				"image_b64":         base64.StdEncoding.EncodeToString(testPortraitPNG),
				"content_sha256":    "0000000000000000000000000000000000000000000000000000000000000000",
			},
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.postPortrait(t, tc.body)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}

	t.Run("rejects decoded image exceeding 5 MiB", func(t *testing.T) {
		oversized := make([]byte, MaxPortraitImageBytes+1)
		copy(oversized, testPortraitPNG)
		rec := env.postPortrait(t, map[string]string{
			"external_actor_id": "Actor.1",
			"actor_name":        "Valeros",
			"image_b64":         base64.StdEncoding.EncodeToString(oversized),
		})
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413 (body: %s)", rec.Code, rec.Body.String())
		}
	})

	if env.blobs.putCount != 0 {
		t.Fatalf("putCount = %d, want 0 after rejected uploads", env.blobs.putCount)
	}
}

// TestSyncPortraitLinkedActorDedupAndCleanup guards the full happy path:
// linked actor resolves to player_character_id + canonical PC name, duplicate
// SHA-256 skips S3 writes, and format changes delete the superseded S3 object.
func TestSyncPortraitLinkedActorDedupAndCleanup(t *testing.T) {
	env := newPortraitTestEnv(t, true)
	pcID := uuid.New()
	env.portraits.pcNames[pcID] = "Valeros"
	if _, err := env.vttStore.UpsertVTTActorLink(context.Background(), ActorLink{
		CampaignID:        env.campaignID,
		ExternalActorID:   "Actor.valeros",
		DiscordUserID:     "user-1",
		PlayerCharacterID: &pcID,
		IsPrimary:         true,
	}); err != nil {
		t.Fatalf("UpsertVTTActorLink: %v", err)
	}

	// 1. Initial PNG upload stores under player_character_id.
	rec := env.postPortrait(t, map[string]string{
		"external_actor_id": "Actor.valeros",
		"actor_name":        "Valeros (Foundry)",
		"image_b64":         base64.StdEncoding.EncodeToString(testPortraitPNG),
		"content_sha256":    sha256Hex(testPortraitPNG),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("initial upload status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp syncPortraitResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Status != "updated" {
		t.Fatalf("status = %q, want updated", resp.Status)
	}
	if resp.SubjectKey != pcID.String() {
		t.Fatalf("subject_key = %q, want %q", resp.SubjectKey, pcID.String())
	}
	stored, err := env.portraits.GetVTTPortrait(context.Background(), env.campaignID, PortraitKindCharacter, pcID.String())
	if err != nil {
		t.Fatalf("GetVTTPortrait: %v", err)
	}
	if stored.SubjectName != "Valeros" {
		t.Errorf("SubjectName = %q, want canonical PC name Valeros", stored.SubjectName)
	}
	if stored.Source != PortraitSourceVTTSync {
		t.Errorf("Source = %q, want %q", stored.Source, PortraitSourceVTTSync)
	}
	wantPNGKey := portraitStorageKey(env.campaignID, PortraitKindCharacter, pcID.String(), ".png")
	if stored.StorageKey != wantPNGKey {
		t.Errorf("StorageKey = %q, want %q", stored.StorageKey, wantPNGKey)
	}
	if env.blobs.putCount != 1 {
		t.Fatalf("putCount = %d, want 1", env.blobs.putCount)
	}

	// 2. Identical upload returns unchanged without touching S3.
	rec2 := env.postPortrait(t, map[string]string{
		"external_actor_id": "Actor.valeros",
		"actor_name":        "Valeros (Foundry)",
		"image_b64":         base64.StdEncoding.EncodeToString(testPortraitPNG),
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("repeat upload status = %d, want 200", rec2.Code)
	}
	var resp2 syncPortraitResponse
	_ = json.NewDecoder(rec2.Body).Decode(&resp2)
	if resp2.Status != "unchanged" {
		t.Fatalf("repeat status = %q, want unchanged", resp2.Status)
	}
	if env.blobs.putCount != 1 {
		t.Fatalf("putCount = %d, want 1 (dedup must skip S3 Put)", env.blobs.putCount)
	}

	// 3. Changing avatar format (.png -> .webp) uploads new key and deletes old key.
	rec3 := env.postPortrait(t, map[string]string{
		"external_actor_id": "Actor.valeros",
		"actor_name":        "Valeros (Foundry)",
		"image_b64":         base64.StdEncoding.EncodeToString(testPortraitWebP),
	})
	if rec3.Code != http.StatusOK {
		t.Fatalf("webp update status = %d, want 200 (body: %s)", rec3.Code, rec3.Body.String())
	}
	if env.blobs.putCount != 2 {
		t.Fatalf("putCount = %d, want 2", env.blobs.putCount)
	}
	if len(env.blobs.deletedPrefixes) != 1 || env.blobs.deletedPrefixes[0] != wantPNGKey {
		t.Fatalf("deletedPrefixes = %v, want [%s]", env.blobs.deletedPrefixes, wantPNGKey)
	}
}

// TestSyncPortraitNeverOverwritesManual guards the critical invariant that a
// manual /portrait set portrait is never overwritten by automatic VTT syncs
// (both on pre-check and under a concurrent race condition).
func TestSyncPortraitNeverOverwritesManual(t *testing.T) {
	env := newPortraitTestEnv(t, true)
	pcID := uuid.New()
	if _, err := env.vttStore.UpsertVTTActorLink(context.Background(), ActorLink{
		CampaignID:        env.campaignID,
		ExternalActorID:   "Actor.kyra",
		DiscordUserID:     "user-2",
		PlayerCharacterID: &pcID,
		IsPrimary:         true,
	}); err != nil {
		t.Fatalf("UpsertVTTActorLink: %v", err)
	}

	// Seed a manual portrait.
	manualKey := portraitStorageKey(env.campaignID, PortraitKindCharacter, pcID.String(), ".jpg")
	env.portraits.rows[env.portraits.key(env.campaignID, PortraitKindCharacter, pcID.String())] = PortraitRecord{
		CampaignID:    env.campaignID,
		SubjectKind:   PortraitKindCharacter,
		SubjectKey:    pcID.String(),
		SubjectName:   "Kyra",
		StorageKey:    manualKey,
		ContentType:   "image/jpeg",
		Source:        PortraitSourceManual,
		ContentSHA256: sha256Hex(testPortraitJPEG),
	}

	rec := env.postPortrait(t, map[string]string{
		"external_actor_id": "Actor.kyra",
		"actor_name":        "Kyra",
		"image_b64":         base64.StdEncoding.EncodeToString(testPortraitPNG),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp syncPortraitResponse
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp.Status != "skipped_manual" {
		t.Fatalf("status = %q, want skipped_manual", resp.Status)
	}
	if env.blobs.putCount != 0 {
		t.Fatalf("putCount = %d, want 0 (manual portrait must not trigger S3 Put)", env.blobs.putCount)
	}
	cur, _ := env.portraits.GetVTTPortrait(context.Background(), env.campaignID, PortraitKindCharacter, pcID.String())
	if cur.Source != PortraitSourceManual || cur.StorageKey != manualKey {
		t.Fatalf("manual portrait was mutated: %+v", cur)
	}

	// Also verify the concurrent-race fallback when manual upload wins after pre-check.
	t.Run("concurrent manual upload winning race returns skipped_manual and cleans up orphan", func(t *testing.T) {
		raceEnv := newPortraitTestEnv(t, true)
		raceEnv.portraits.forceRaceManual = true
		recRace := raceEnv.postPortrait(t, map[string]string{
			"external_actor_id": "Actor.merisiel",
			"actor_name":        "Merisiel",
			"image_b64":         base64.StdEncoding.EncodeToString(testPortraitPNG),
		})
		if recRace.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", recRace.Code)
		}
		var respRace syncPortraitResponse
		_ = json.NewDecoder(recRace.Body).Decode(&respRace)
		if respRace.Status != "skipped_manual" {
			t.Fatalf("race status = %q, want skipped_manual", respRace.Status)
		}
		wantOrphanKey := portraitStorageKey(raceEnv.campaignID, PortraitKindCharacter, "Actor.merisiel", ".png")
		if len(raceEnv.blobs.deletedPrefixes) != 1 || raceEnv.blobs.deletedPrefixes[0] != wantOrphanKey {
			t.Fatalf("deletedPrefixes = %v, want [%s]", raceEnv.blobs.deletedPrefixes, wantOrphanKey)
		}
	})
}
