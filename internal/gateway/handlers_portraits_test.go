package gateway

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/storage"
)

// Minimal valid image byte headers recognized by http.DetectContentType.
var (
	testPNGBytes  = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01")
	testJPEGBytes = []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00")
	testWebPBytes = []byte("RIFF\x18\x00\x00\x00WEBPVP8 \x0c\x00\x00\x00\x00\x00\x00\x00")
)

type fakePortraitStore struct {
	rows map[string]db.ReferencePortrait
}

func newFakePortraitStore() *fakePortraitStore {
	return &fakePortraitStore{rows: make(map[string]db.ReferencePortrait)}
}

func (f *fakePortraitStore) key(campaignID uuid.UUID, kind, subjectKey string) string {
	return campaignID.String() + "|" + kind + "|" + subjectKey
}

func (f *fakePortraitStore) UpsertReferencePortrait(_ context.Context, p db.ReferencePortrait) (*db.ReferencePortrait, error) {
	p.UpdatedAt = time.Now().UTC()
	f.rows[f.key(p.CampaignID, p.SubjectKind, p.SubjectKey)] = p
	cp := p
	return &cp, nil
}

func (f *fakePortraitStore) GetReferencePortrait(_ context.Context, campaignID uuid.UUID, subjectKind, subjectKey string) (*db.ReferencePortrait, error) {
	p, ok := f.rows[f.key(campaignID, subjectKind, subjectKey)]
	if !ok {
		return nil, db.ErrNotFound
	}
	cp := p
	return &cp, nil
}

func (f *fakePortraitStore) ListReferencePortraits(_ context.Context, campaignID uuid.UUID) ([]db.ReferencePortrait, error) {
	var out []db.ReferencePortrait
	for _, p := range f.rows {
		if p.CampaignID == campaignID {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *fakePortraitStore) DeleteReferencePortrait(_ context.Context, campaignID uuid.UUID, subjectKind, subjectKey string) error {
	delete(f.rows, f.key(campaignID, subjectKind, subjectKey))
	return nil
}

type fakePortraitBlobStore struct {
	objects         map[string][]byte
	contentTypes    map[string]string
	deletedPrefixes []string
}

func newFakePortraitBlobStore() *fakePortraitBlobStore {
	return &fakePortraitBlobStore{
		objects:      make(map[string][]byte),
		contentTypes: make(map[string]string),
	}
}

func (f *fakePortraitBlobStore) Put(_ context.Context, key, contentType string, r io.Reader) (string, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	f.objects[key] = data
	f.contentTypes[key] = contentType
	return key, nil
}

func (f *fakePortraitBlobStore) DeletePrefix(_ context.Context, prefix string) (int, error) {
	f.deletedPrefixes = append(f.deletedPrefixes, prefix)
	deleted := 0
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) {
			delete(f.objects, k)
			deleted++
		}
	}
	return deleted, nil
}

// TestAuthorizePortraitMutationRBAC enforces that DMs can manage portraits for
// any subject kind while non-DM players can only manage their own character.
func TestAuthorizePortraitMutationRBAC(t *testing.T) {
	cases := []struct {
		name      string
		kind      string
		caller    string
		canManage bool
		owner     string
		wantOK    bool
	}{
		{"DM sets own PC", db.PortraitKindCharacter, "dm1", true, "dm1", true},
		{"DM sets another player's PC", db.PortraitKindCharacter, "dm1", true, "player2", true},
		{"DM sets persona", db.PortraitKindPersona, "dm1", true, "", true},
		{"DM sets world entity", db.PortraitKindWorldEntity, "dm1", true, "", true},
		{"Player sets own PC", db.PortraitKindCharacter, "player1", false, "player1", true},
		{"Player blocked on another player's PC", db.PortraitKindCharacter, "player1", false, "player2", false},
		{"Player blocked on persona", db.PortraitKindPersona, "player1", false, "", false},
		{"Player blocked on world entity", db.PortraitKindWorldEntity, "player1", false, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := authorizePortraitMutation(tc.kind, tc.caller, tc.canManage, tc.owner)
			if tc.wantOK && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("expected authorization error, got nil")
			}
		})
	}
}

// TestValidatePortraitImage verifies content-type sniffing accepts PNG, JPEG,
// and WebP while rejecting SVG, HTML, GIF, empty bodies, and payloads > 5 MiB.
func TestValidatePortraitImage(t *testing.T) {
	valid := []struct {
		name     string
		data     []byte
		wantType string
		wantExt  string
	}{
		{"png", testPNGBytes, "image/png", ".png"},
		{"jpeg", testJPEGBytes, "image/jpeg", ".jpg"},
		{"webp", testWebPBytes, "image/webp", ".webp"},
	}
	for _, tc := range valid {
		ct, ext, err := validatePortraitImage(tc.data)
		if err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		}
		if ct != tc.wantType || ext != tc.wantExt {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", tc.name, ct, ext, tc.wantType, tc.wantExt)
		}
	}

	invalid := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)},
		{"html", []byte(`<!DOCTYPE html><html><body>hi</body></html>`)},
		{"gif", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")},
		{"plain text", []byte("not an image at all")},
		{"over 5 MiB", append(append([]byte(nil), testPNGBytes...), make([]byte, maxPortraitBytes)...)},
	}
	for _, tc := range invalid {
		if ct, ext, err := validatePortraitImage(tc.data); err == nil {
			t.Errorf("%s: expected rejection, got (%q, %q)", tc.name, ct, ext)
		}
	}
}

// TestPortraitStorageKeySanitization prevents path traversal or unsafe S3 keys.
func TestPortraitStorageKeySanitization(t *testing.T) {
	campID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	got := portraitStorageKey(campID, db.PortraitKindPersona, "../../etc/passwd", ".png")
	want := "portraits/11111111-1111-1111-1111-111111111111/persona/etc_passwd.png"
	if got != want {
		t.Fatalf("portraitStorageKey = %q, want %q", got, want)
	}
	if strings.Contains(got, "..") {
		t.Fatalf("key still contains traversal sequence: %q", got)
	}
}

// TestSavePortraitFromURLFlowAndCleanup exercises the full download, 5 MiB cap,
// MIME sniffing, HTTPS/CDN host guard, S3 upload, DB upsert, and old-extension
// S3 cleanup path.
func TestSavePortraitFromURLFlowAndCleanup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/portrait.png":
			_, _ = w.Write(testPNGBytes)
		case "/portrait.jpg":
			_, _ = w.Write(testJPEGBytes)
		case "/evil.svg":
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))
		case "/huge.png":
			_, _ = w.Write(testPNGBytes)
			_, _ = w.Write(bytes.Repeat([]byte("A"), maxPortraitBytes+64))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	campID := uuid.New()
	store := newFakePortraitStore()
	blobs := newFakePortraitBlobStore()
	subj := resolvedPortraitSubject{key: "odette", name: "Odette"}

	// 1. SSRF / non-CDN URL is rejected when validateDiscordAttachmentURL is active.
	_, userErr, err := savePortraitFromURL(
		context.Background(), srv.Client(), validateDiscordAttachmentURL,
		store, blobs, campID, db.PortraitKindPersona, subj,
		attachmentInfo{URL: srv.URL + "/portrait.png", Filename: "portrait.png", Size: len(testPNGBytes)},
		"dm1", nil,
	)
	if err != nil || !strings.Contains(userErr, "Discord CDN HTTPS") {
		t.Fatalf("expected CDN URL rejection, got userErr=%q err=%v", userErr, err)
	}
	if len(blobs.objects) != 0 {
		t.Fatalf("rejected URL must not write to S3")
	}

	// 2. Valid PNG upload succeeds and persists to S3 + DB.
	saved, userErr, err := savePortraitFromURL(
		context.Background(), srv.Client(), nil,
		store, blobs, campID, db.PortraitKindPersona, subj,
		attachmentInfo{URL: srv.URL + "/portrait.png", Filename: "portrait.png", Size: len(testPNGBytes)},
		"dm1", nil,
	)
	if err != nil || userErr != "" {
		t.Fatalf("PNG save failed: userErr=%q err=%v", userErr, err)
	}
	wantPNGKey := portraitStorageKey(campID, db.PortraitKindPersona, "odette", ".png")
	if saved.StorageKey != wantPNGKey || saved.ContentType != "image/png" {
		t.Fatalf("unexpected saved portrait: %+v", saved)
	}
	if !bytes.Equal(blobs.objects[wantPNGKey], testPNGBytes) {
		t.Errorf("stored S3 bytes mismatch")
	}

	// 3. Replacing with JPEG uploads .jpg key and cleans up superseded .png key.
	saved2, userErr, err := savePortraitFromURL(
		context.Background(), srv.Client(), nil,
		store, blobs, campID, db.PortraitKindPersona, subj,
		attachmentInfo{URL: srv.URL + "/portrait.jpg", Filename: "portrait.jpg", Size: len(testJPEGBytes)},
		"dm1", nil,
	)
	if err != nil || userErr != "" {
		t.Fatalf("JPEG replace failed: userErr=%q err=%v", userErr, err)
	}
	wantJPGKey := portraitStorageKey(campID, db.PortraitKindPersona, "odette", ".jpg")
	if saved2.StorageKey != wantJPGKey || saved2.ContentType != "image/jpeg" {
		t.Fatalf("unexpected replaced portrait: %+v", saved2)
	}
	if _, stillThere := blobs.objects[wantPNGKey]; stillThere {
		t.Errorf("superseded PNG key %q was not deleted from S3", wantPNGKey)
	}

	// 4. Non-image (SVG) is rejected without overwriting stored portrait.
	_, userErr, err = savePortraitFromURL(
		context.Background(), srv.Client(), nil,
		store, blobs, campID, db.PortraitKindPersona, subj,
		attachmentInfo{URL: srv.URL + "/evil.svg", Filename: "evil.png", Size: 64},
		"dm1", nil,
	)
	if err != nil || !strings.Contains(userErr, "Unsupported file") {
		t.Fatalf("expected SVG rejection, got userErr=%q err=%v", userErr, err)
	}

	// 5. Response exceeding 5 MiB (even if att.Size lies) is rejected by io.LimitReader.
	_, userErr, err = savePortraitFromURL(
		context.Background(), srv.Client(), nil,
		store, blobs, campID, db.PortraitKindPersona, subj,
		attachmentInfo{URL: srv.URL + "/huge.png", Filename: "huge.png", Size: 100},
		"dm1", nil,
	)
	if err != nil || !strings.Contains(userErr, "maximum portrait size") {
		t.Fatalf("expected >5 MiB rejection, got userErr=%q err=%v", userErr, err)
	}
}

// TestClearPortraitRecord verifies clearing removes DB metadata and deletes the
// S3 object, and returns removed=false when no portrait exists.
func TestClearPortraitRecord(t *testing.T) {
	campID := uuid.New()
	store := newFakePortraitStore()
	blobs := newFakePortraitBlobStore()

	removed, err := clearPortraitRecord(context.Background(), store, blobs, campID, db.PortraitKindPersona, "odette", nil)
	if err != nil || removed {
		t.Fatalf("expected (false, nil) for missing portrait, got (%v, %v)", removed, err)
	}

	key := portraitStorageKey(campID, db.PortraitKindPersona, "odette", ".png")
	_, _ = blobs.Put(context.Background(), key, "image/png", bytes.NewReader(testPNGBytes))
	_, _ = store.UpsertReferencePortrait(context.Background(), db.ReferencePortrait{
		CampaignID: campID, SubjectKind: db.PortraitKindPersona, SubjectKey: "odette",
		SubjectName: "Odette", StorageKey: key, ContentType: "image/png",
	})

	removed, err = clearPortraitRecord(context.Background(), store, blobs, campID, db.PortraitKindPersona, "odette", nil)
	if err != nil || !removed {
		t.Fatalf("expected (true, nil), got (%v, %v)", removed, err)
	}
	if _, ok := blobs.objects[key]; ok {
		t.Errorf("expected S3 object %q to be deleted", key)
	}
	if _, err := store.GetReferencePortrait(context.Background(), campID, db.PortraitKindPersona, "odette"); err != db.ErrNotFound {
		t.Errorf("expected ErrNotFound after delete, got %v", err)
	}
}

// TestClearPortraitRecordNilStorageDoesNotPanic protects against Go typed-nil
// interface panics when object storage is unconfigured (*storage.Store == nil).
func TestClearPortraitRecordNilStorageDoesNotPanic(t *testing.T) {
	campID := uuid.New()
	store := newFakePortraitStore()
	key := portraitStorageKey(campID, db.PortraitKindPersona, "odette", ".png")
	_, _ = store.UpsertReferencePortrait(context.Background(), db.ReferencePortrait{
		CampaignID: campID, SubjectKind: db.PortraitKindPersona, SubjectKey: "odette",
		SubjectName: "Odette", StorageKey: key, ContentType: "image/png",
	})

	var nilStorage *storage.Store
	removed, err := clearPortraitRecord(context.Background(), store, portraitBlobStoreOrNil(nilStorage), campID, db.PortraitKindPersona, "odette", nil)
	if err != nil || !removed {
		t.Fatalf("expected (true, nil) with nil storage, got (%v, %v)", removed, err)
	}
	if _, err := store.GetReferencePortrait(context.Background(), campID, db.PortraitKindPersona, "odette"); err != db.ErrNotFound {
		t.Errorf("expected ErrNotFound after delete, got %v", err)
	}
}

// TestPortraitSubjectAutocompleteCandidates verifies kind-scoped suggestions
// and RBAC filtering (non-DMs only see their own PC; DMs see all subjects).
func TestPortraitSubjectAutocompleteCandidates(t *testing.T) {
	pc1 := db.PlayerCharacter{ID: uuid.New(), Name: "Kessa", DiscordUserID: "player1"}
	pc2 := db.PlayerCharacter{ID: uuid.New(), Name: "Throk", DiscordUserID: "player2"}
	pack := &campaignpack.Pack{
		Personas: map[string]campaignpack.Persona{
			"odette": {Name: "Odette"},
		},
	}
	ent := db.WorldEntity{ID: uuid.New(), Kind: db.KindNPC, Name: "Varek"}

	// Non-DM sees only their own PC, and no personas or world entities.
	playerPCs := portraitSubjectAutocompleteCandidates(db.PortraitKindCharacter, []db.PlayerCharacter{pc1, pc2}, pack, []db.WorldEntity{ent}, "player1", false)
	if len(playerPCs) != 1 || playerPCs[0].Name != "Kessa" || playerPCs[0].Value != pc1.ID.String() {
		t.Fatalf("non-DM character autocomplete = %+v", playerPCs)
	}
	if got := portraitSubjectAutocompleteCandidates(db.PortraitKindPersona, nil, pack, nil, "player1", false); len(got) != 0 {
		t.Errorf("non-DM persona autocomplete should be empty, got %+v", got)
	}
	if got := portraitSubjectAutocompleteCandidates(db.PortraitKindWorldEntity, nil, nil, []db.WorldEntity{ent}, "player1", false); len(got) != 0 {
		t.Errorf("non-DM world entity autocomplete should be empty, got %+v", got)
	}

	// DM sees all PCs, personas, and world entities.
	dmPCs := portraitSubjectAutocompleteCandidates(db.PortraitKindCharacter, []db.PlayerCharacter{pc2, pc1}, pack, nil, "dm1", true)
	if len(dmPCs) != 2 || dmPCs[0].Name != "Kessa" || dmPCs[1].Name != "Throk" {
		t.Errorf("DM character autocomplete = %+v", dmPCs)
	}
	dmPersonas := portraitSubjectAutocompleteCandidates(db.PortraitKindPersona, nil, pack, nil, "dm1", true)
	if len(dmPersonas) != 1 || dmPersonas[0].Value != "odette" {
		t.Errorf("DM persona autocomplete = %+v", dmPersonas)
	}
	dmEnts := portraitSubjectAutocompleteCandidates(db.PortraitKindWorldEntity, nil, nil, []db.WorldEntity{ent}, "dm1", true)
	if len(dmEnts) != 1 || dmEnts[0].Value != ent.ID.String() || !strings.Contains(dmEnts[0].Name, "Varek") {
		t.Errorf("DM world entity autocomplete = %+v", dmEnts)
	}
}

// TestFormatPortraitListEmbed verifies empty state and grouped sections.
func TestFormatPortraitListEmbed(t *testing.T) {
	empty := formatPortraitListEmbed("Starfall", nil)
	if len(empty.Fields) != 0 || !strings.Contains(empty.Description, "/portrait set") {
		t.Errorf("unexpected empty embed: %+v", empty)
	}

	e := formatPortraitListEmbed("Starfall", []db.ReferencePortrait{
		{SubjectKind: db.PortraitKindCharacter, SubjectName: "Kessa", SizeBytes: 2048, ContentType: "image/png"},
		{SubjectKind: db.PortraitKindPersona, SubjectName: "Odette", SizeBytes: 2 << 20, ContentType: "image/jpeg"},
		{SubjectKind: db.PortraitKindWorldEntity, SubjectName: "Varek", SizeBytes: 512, ContentType: "image/webp"},
	})
	if len(e.Fields) != 3 {
		t.Fatalf("got %d fields, want 3", len(e.Fields))
	}
	if e.Fields[0].Name != "Characters" || !strings.Contains(e.Fields[0].Value, "Kessa") {
		t.Errorf("field[0] = %+v", e.Fields[0])
	}
	if e.Fields[1].Name != "Personas" || !strings.Contains(e.Fields[1].Value, "Odette") {
		t.Errorf("field[1] = %+v", e.Fields[1])
	}
	if e.Fields[2].Name != "World Entities" || !strings.Contains(e.Fields[2].Value, "Varek") {
		t.Errorf("field[2] = %+v", e.Fields[2])
	}
}
