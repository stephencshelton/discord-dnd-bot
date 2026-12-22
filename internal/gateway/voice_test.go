package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/audio"
	"github.com/stephencshelton/discord-dnd-bot/internal/config"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

// newAnchoredRecording builds a recording with a single pre-anchored stream so
// the pure timestamp→frame math can be exercised without a live voice conn.
func newAnchoredRecording(ssrc uint32, baseTS uint32, baseFrame int) *recording {
	r := &recording{anchor: map[uint32]streamAnchor{}}
	r.anchor[ssrc] = streamAnchor{baseTS: baseTS, baseFrame: baseFrame}
	return r
}

func TestFrameIndexAdvancesByTimestamp(t *testing.T) {
	const ssrc = uint32(42)
	r := newAnchoredRecording(ssrc, 1000, 0)

	// Consecutive 20ms frames advance the RTP timestamp by FrameSize each and
	// must map to consecutive timeline slots.
	for i := 0; i < 100; i++ {
		ts := uint32(1000 + i*audio.FrameSize)
		if got := r.frameIndexFor(ssrc, ts); got != i {
			t.Fatalf("frameIndexFor(ts=%d) = %d, want %d", ts, got, i)
		}
	}
}

func TestFrameIndexPreservesSilenceGaps(t *testing.T) {
	const ssrc = uint32(7)
	r := newAnchoredRecording(ssrc, 0, 0)

	// A speaker pauses for 5 seconds (250 frames) then resumes. Discord omits
	// packets during silence, so the next packet's RTP timestamp jumps by
	// 250*FrameSize. The old running-counter approach placed it at the next
	// slot (drift); timestamp alignment must place it 250 frames later.
	if got := r.frameIndexFor(ssrc, 0); got != 0 {
		t.Fatalf("first frame = %d, want 0", got)
	}
	gap := uint32(250 * audio.FrameSize)
	if got := r.frameIndexFor(ssrc, gap); got != 250 {
		t.Fatalf("post-gap frame = %d, want 250 (no drift)", got)
	}
}

func TestFrameIndexStreamsStayAligned(t *testing.T) {
	// Two speakers with different RTP bases but anchored to the same wall-clock
	// frame must land on the same timeline slot for simultaneous speech.
	const a, b = uint32(1), uint32(2)
	r := &recording{anchor: map[uint32]streamAnchor{
		a: {baseTS: 500000, baseFrame: 30},
		b: {baseTS: 9, baseFrame: 30},
	}}
	// 10 frames after each stream's base — both should be at frame 40.
	if got := r.frameIndexFor(a, 500000+10*audio.FrameSize); got != 40 {
		t.Fatalf("stream a = %d, want 40", got)
	}
	if got := r.frameIndexFor(b, 9+10*audio.FrameSize); got != 40 {
		t.Fatalf("stream b = %d, want 40", got)
	}
}

func TestFrameIndexHandlesTimestampWraparound(t *testing.T) {
	const ssrc = uint32(3)
	// Anchor near the top of the uint32 range so the next frames wrap past 0.
	base := uint32(0xFFFFFFFF - audio.FrameSize + 1) // one frame before wrap
	r := newAnchoredRecording(ssrc, base, 1000)

	if got := r.frameIndexFor(ssrc, base); got != 1000 {
		t.Fatalf("base frame = %d, want 1000", got)
	}
	// Advancing one frame wraps the uint32 timestamp to a small value; unsigned
	// subtraction must still yield a delta of exactly one frame.
	if got := r.frameIndexFor(ssrc, base+audio.FrameSize); got != 1001 {
		t.Fatalf("post-wrap frame = %d, want 1001", got)
	}
}

// newTrackRecording builds a recording ready to accept mixFrame calls, with an
// empty per-user track map and a Gateway carrying a config (mixFrame reads the
// session-length cap from it).
func newTrackRecording() *recording {
	return &recording{
		tracks: map[string]*userTrack{},
		g:      &Gateway{cfg: &config.Config{}},
	}
}

func TestMixFrameSeparatesUsers(t *testing.T) {
	r := newTrackRecording()
	full := make([]int16, audio.FrameSize*audio.Channels)
	for i := range full {
		full[i] = 100
	}

	// Two users speak at overlapping absolute timeline slots. Each must land in
	// its own track and NOT be summed together (that was the old bug — one mixed
	// buffer meant Whisper couldn't tell speakers apart).
	r.mixFrame("userA", 0, full)
	r.mixFrame("userB", 0, full)
	r.mixFrame("userA", 1, full)

	if len(r.tracks) != 2 {
		t.Fatalf("tracks = %d, want 2 (one per user)", len(r.tracks))
	}
	ta, tb := r.tracks["userA"], r.tracks["userB"]
	if ta == nil || tb == nil {
		t.Fatal("expected both userA and userB tracks")
	}
	if len(ta.frames) != 2 {
		t.Fatalf("userA frames = %d, want 2", len(ta.frames))
	}
	if len(tb.frames) != 1 {
		t.Fatalf("userB frames = %d, want 1", len(tb.frames))
	}
	// Each user's slot 0 holds its own single contribution (100), not the sum of
	// both users (which would be 200 in the old mixed buffer).
	if ta.frames[0][0] != 100 {
		t.Errorf("userA slot0 = %d, want 100 (not summed with userB)", ta.frames[0][0])
	}
	if tb.frames[0][0] != 100 {
		t.Errorf("userB slot0 = %d, want 100", tb.frames[0][0])
	}
}

func TestMixFrameStartSeqOffsetsChunkNumbering(t *testing.T) {
	r := newTrackRecording()
	r.startSeq = 5 // resumed session already has chunks 1..5 in storage
	frame := make([]int16, audio.FrameSize*audio.Channels)

	r.mixFrame("userA", 0, frame)
	if got := r.tracks["userA"].chunkSeq; got != 6 {
		t.Fatalf("resumed track chunkSeq = %d, want 6 (startSeq+1)", got)
	}
}

func TestResumeSessionsListErrorSkipsJoin(t *testing.T) {
	// If object storage List fails during startup resume, we must NOT fall back
	// to startSeq=0 (which would overwrite pre-restart chunk-000001.pcm). The
	// failed session is skipped for the reaper while other sessions still resume.
	vm := newVoiceManager(&Gateway{log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	failedID := uuid.New()
	healthyID := uuid.New()

	sessions := []db.Session{
		{
			ID:             failedID,
			GuildID:        "100",
			VoiceChannelID: "200",
			ChunkPrefix:    "sessions/100/" + failedID.String() + "/chunks",
		},
		{
			ID:             healthyID,
			GuildID:        "101",
			VoiceChannelID: "201",
			ChunkPrefix:    "sessions/101/" + healthyID.String() + "/chunks",
		},
	}

	type joinCall struct {
		guildID, channelID, sessionID string
		startSeq                      int
	}
	var joined []joinCall

	listFn := func(_ context.Context, prefix string) ([]string, error) {
		if prefix == sessions[0].ChunkPrefix {
			return nil, errors.New("s3 timeout")
		}
		return []string{
			prefix + "/userA/chunk-000003.pcm",
			prefix + "/userB/chunk-000007.pcm",
		}, nil
	}
	joinFn := func(guildID, channelID, sessionID string, startSeq int) error {
		joined = append(joined, joinCall{guildID, channelID, sessionID, startSeq})
		return nil
	}

	vm.resumeSessions(context.Background(), sessions, listFn, joinFn)

	if len(joined) != 1 {
		t.Fatalf("join called %d times, want 1 (failed List must skip join)", len(joined))
	}
	got := joined[0]
	if got.sessionID != healthyID.String() || got.guildID != "101" || got.channelID != "201" || got.startSeq != 7 {
		t.Fatalf("joined = %+v, want healthy session %s with startSeq=7", got, healthyID)
	}
}

func TestResumeSessionsPassesMaxChunkSeq(t *testing.T) {
	// A successful List must pass maxChunkSeq(keys) to join (including 0 when
	// no chunks exist yet), and derive the default chunk prefix when ChunkPrefix
	// is empty on the session row.
	vm := newVoiceManager(&Gateway{log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	withChunksID := uuid.New()
	emptyID := uuid.New()

	sessions := []db.Session{
		{
			ID:             withChunksID,
			GuildID:        "300",
			VoiceChannelID: "400",
		},
		{
			ID:             emptyID,
			GuildID:        "301",
			VoiceChannelID: "401",
			ChunkPrefix:    "sessions/301/" + emptyID.String() + "/chunks",
		},
	}

	var listedPrefixes []string
	type joinCall struct {
		guildID, channelID, sessionID string
		startSeq                      int
	}
	var joined []joinCall

	expectedDefaultPrefix := chunkPrefixFor("300", withChunksID.String())
	listFn := func(_ context.Context, prefix string) ([]string, error) {
		listedPrefixes = append(listedPrefixes, prefix)
		if prefix == expectedDefaultPrefix {
			return []string{
				prefix + "/userA/chunk-000002.pcm",
				prefix + "/userB/chunk-000012.pcm",
				prefix + "/userA/chunk-000005.pcm",
			}, nil
		}
		return nil, nil
	}
	joinFn := func(guildID, channelID, sessionID string, startSeq int) error {
		joined = append(joined, joinCall{guildID, channelID, sessionID, startSeq})
		return nil
	}

	vm.resumeSessions(context.Background(), sessions, listFn, joinFn)

	if len(listedPrefixes) != 2 || listedPrefixes[0] != expectedDefaultPrefix || listedPrefixes[1] != sessions[1].ChunkPrefix {
		t.Fatalf("listedPrefixes = %v, want [%s %s]", listedPrefixes, expectedDefaultPrefix, sessions[1].ChunkPrefix)
	}
	if len(joined) != 2 {
		t.Fatalf("join called %d times, want 2", len(joined))
	}
	if joined[0].sessionID != withChunksID.String() || joined[0].startSeq != 12 {
		t.Fatalf("joined[0] = %+v, want session %s startSeq=12", joined[0], withChunksID)
	}
	if joined[1].sessionID != emptyID.String() || joined[1].startSeq != 0 {
		t.Fatalf("joined[1] = %+v, want session %s startSeq=0", joined[1], emptyID)
	}
}

func TestSessionDurationUsesPersistedStartOverFallback(t *testing.T) {
	// A resumed session's in-memory capture duration only reflects time since
	// the gateway restarted, whereas sess.StartedAt holds the original session
	// start persisted in Postgres. sessionDuration must prefer startedAt.
	now := time.Date(2026, 4, 15, 22, 15, 0, 0, time.UTC)
	startedAt := now.Add(-(3*time.Hour + 15*time.Minute))
	fallback := 12 * time.Minute

	got := sessionDuration(startedAt, now, fallback)
	want := 3*time.Hour + 15*time.Minute
	if got != want {
		t.Fatalf("sessionDuration() = %v, want %v", got, want)
	}
}

func TestSessionDurationClampsClockSkewToZero(t *testing.T) {
	// Minor clock skew between Postgres and the gateway pod can place startedAt
	// slightly after time.Now(); duration must clamp to 0 rather than persist
	// or display a negative length.
	now := time.Date(2026, 4, 15, 22, 0, 0, 0, time.UTC)
	startedAt := now.Add(5 * time.Second)

	if got := sessionDuration(startedAt, now, 30*time.Second); got != 0 {
		t.Fatalf("sessionDuration() with clock skew = %v, want 0", got)
	}
}

func TestSessionDurationZeroStartUsesFallback(t *testing.T) {
	// When startedAt is zero (unset), sessionDuration must fall back to the
	// in-memory capture duration, still clamped to >= 0.
	now := time.Date(2026, 4, 15, 22, 0, 0, 0, time.UTC)

	if got := sessionDuration(time.Time{}, now, 42*time.Minute); got != 42*time.Minute {
		t.Fatalf("sessionDuration() with zero startedAt = %v, want 42m0s", got)
	}
	if got := sessionDuration(time.Time{}, now, -5*time.Second); got != 0 {
		t.Fatalf("sessionDuration() with zero startedAt and negative fallback = %v, want 0", got)
	}
}
