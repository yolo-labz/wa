package whatsmeow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	waClient "go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/mediafs"
	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// mimeOctetStream is the MIME type of bytes with no better detection.
const mimeOctetStream = "application/octet-stream"

const errMediaFmt = "mediaadapter: %s: %w"

// MediaAdapter satisfies app.MediaStore against the whatsmeow client and
// the local history store (raw_proto column). Storage is content-addressed
// on the filesystem; there is no in-memory index because the directory
// layout is itself the index.
//
// FR-050 requires Resolve to be pure (no network). Download is the only
// method that may hit whatsmeow. FR-051 requires Download to be idempotent:
// a cached payload returns Cached=true with BytesFetched=0.
type MediaAdapter struct {
	client           whatsmeowClient
	history          historyContainer
	root             string
	nowFn            func() time.Time
	retries          *mediaRetryState
	decodeMediaRetry mediaRetryDecoder
}

// NewMediaAdapter returns a MediaAdapter rooted at root (created if absent).
// root is typically $XDG_CACHE_HOME/wa/media/sha256 shared across profiles.
func (a *Adapter) NewMediaAdapter(root string) (*MediaAdapter, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("mediaadapter: root is empty")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("mediaadapter: mkdir %s: %w", root, err)
	}
	nowFn := a.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	return &MediaAdapter{
		client:           a.client,
		history:          a.history,
		root:             root,
		nowFn:            nowFn,
		retries:          &a.mediaRetries,
		decodeMediaRetry: waClient.DecryptMediaRetryNotification,
	}, nil
}

// Resolve implements app.MediaStore. FR-050: pure filesystem lookup.
func (m *MediaAdapter) Resolve(ctx context.Context, sha [32]byte) (domain.MediaObject, error) {
	if err := ctx.Err(); err != nil {
		return domain.MediaObject{}, err
	}
	path, err := m.findBySHA(sha)
	if err != nil {
		return domain.MediaObject{}, err
	}
	return m.loadObject(path, sha, "", 0)
}

// Download implements app.MediaStore. Reconstructs the encrypted hints from
// raw_proto, tries the cache first, otherwise asks whatsmeow to decrypt.
// The pipeline reads as: load the advertised hints, answer from the cache,
// then fetch + verify + persist. Each step is its own helper so an error
// sentinel stays next to the branch that decides it.
func (m *MediaAdapter) Download(ctx context.Context, chat domain.JID, messageID domain.MessageID, transcribe bool) (app.DownloadReport, error) {
	if err := ctx.Err(); err != nil {
		return app.DownloadReport{}, err
	}
	if messageID == "" {
		return app.DownloadReport{}, errors.New("mediaadapter: empty messageID")
	}

	selected, msg, err := m.loadAdvertisedProto(ctx, chat, messageID)
	if err != nil {
		return app.DownloadReport{}, err
	}

	sha, advertisedMime, advertisedSize, duration, mediaPresent := extractMediaHints(msg)
	if !mediaPresent {
		// Permanent — message is text / reaction / revoke / view-once /
		// poll / quoted-only. Caller MUST NOT retry. Issue #102.
		return app.DownloadReport{}, fmt.Errorf(errMediaFmt, messageID, domain.ErrMediaUnsupported)
	}

	if report, cached := m.cachedDownloadReport(sha, advertisedMime, duration, selected, messageID); cached {
		_ = transcribe // transcription handled by a higher layer
		return report, nil
	}

	key := mediaFlightKey{selected, messageID}
	return m.retries.do(ctx, key, func(f *mediaDownloadFlight) (app.DownloadReport, error) {
		// The prior flight may have written the file after our first cache check.
		if report, cached := m.cachedDownloadReport(sha, advertisedMime, duration, selected, messageID); cached {
			return report, nil
		}

		payload, gotSHA, err := m.fetchVerifiedPayload(ctx, f, msg, sha, advertisedSize)
		if err != nil {
			return app.DownloadReport{}, err
		}

		ref := domain.MediaRef{
			SHA256: gotSHA,
			Mime:   sniffMime(payload, advertisedMime),
			Size:   int64(len(payload)),
			Ext:    sniffExt(payload, advertisedMime),
		}
		obj, err := m.Write(ctx, ref, payload, advertisedMime, duration)
		if err != nil {
			return app.DownloadReport{}, err
		}
		return app.DownloadReport{Object: obj, BytesFetched: int64(len(payload)), Chat: selected, MessageID: messageID}, nil
	})
}

// loadAdvertisedProto reads the stored raw proto for one message and decodes
// it into a *waE2E.Message. selected is the chat JID the history row recorded,
// which may differ from the caller's descriptor for a re-addressed JID.
func (m *MediaAdapter) loadAdvertisedProto(ctx context.Context, chat domain.JID, messageID domain.MessageID) (domain.JID, *waE2E.Message, error) {
	selectedChat, rawProto, err := m.history.GetRawProto(ctx, chat.String(), string(messageID))
	if err != nil {
		// No such row at all — the id names nothing this daemon has ever
		// stored. That is a bad INPUT, not a cache miss: -32117
		// message_not_found, exit 64, hint "list them with `wa thread get`".
		//
		// It used to answer ErrMediaNotCached (-32301, documented
		// "recoverable via re-sync"), which reads as "WhatsApp expired the
		// media" and sent a real triage session chasing a resend for a file
		// that had never existed. A miss and a typo must not look alike.
		if errors.Is(err, os.ErrNotExist) {
			return domain.JID{}, nil, fmt.Errorf(errMediaFmt, messageID, app.ErrMessageNotFound)
		}
		return domain.JID{}, nil, fmt.Errorf("mediaadapter: lookup proto: %w", err)
	}
	selected, err := domain.Parse(selectedChat)
	if err != nil {
		return domain.JID{}, nil, fmt.Errorf("mediaadapter: selected chat: %w", err)
	}
	if len(rawProto) == 0 {
		// Row exists but raw_proto column is empty — pre-v3 schema legacy
		// row. Recoverable via `wa migrate` + chat re-sync. Issue #102.
		return domain.JID{}, nil, fmt.Errorf(errMediaFmt, messageID, domain.ErrMediaNotCached)
	}

	msg := &waE2E.Message{}
	if err := proto.Unmarshal(rawProto, msg); err != nil {
		return domain.JID{}, nil, fmt.Errorf("mediaadapter: unmarshal proto: %w", err)
	}
	// History-sync rows store the envelope; media inside a view-once or
	// documentWithCaption wrapper is only reachable after unwrapping, the
	// same step messageContent took when it advertised the media_type.
	return selected, unwrapMessage(msg), nil
}

// cachedDownloadReport answers Download from the content-addressed cache.
// cached=false means the payload still has to be fetched from WhatsApp; a
// load failure is treated as a miss, never as an error.
func (m *MediaAdapter) cachedDownloadReport(sha [32]byte, advertisedMime string, duration int64, selected domain.JID, messageID domain.MessageID) (app.DownloadReport, bool) {
	if sha == ([32]byte{}) {
		return app.DownloadReport{}, false
	}
	path, findErr := m.findBySHA(sha)
	if findErr != nil {
		return app.DownloadReport{}, false
	}
	obj, loadErr := m.loadObject(path, sha, advertisedMime, duration)
	if loadErr != nil {
		return app.DownloadReport{}, false
	}
	return app.DownloadReport{Object: obj, Cached: true, BytesFetched: 0, Chat: selected, MessageID: messageID}, true
}

// fetchVerifiedPayload downloads the payload through whatsmeow and enforces
// the advertised and actual byte ceiling and the sender-advertised SHA-256.
// An expired link can be refreshed once before the payload checks run.
func (m *MediaAdapter) fetchVerifiedPayload(ctx context.Context, f *mediaDownloadFlight, msg *waE2E.Message, sha [32]byte, advertisedSize int64) ([]byte, [32]byte, error) {
	if advertisedSize > 0 && advertisedSize > domain.MaxInboundMediaBytes {
		return nil, [32]byte{}, fmt.Errorf("mediaadapter: advertised size %d exceeds %d: %w",
			advertisedSize, domain.MaxInboundMediaBytes, domain.ErrMessageTooLarge)
	}

	payload, err := m.client.DownloadAny(ctx, msg)
	if mediaLinkExpired(err) {
		if err := m.refreshMedia(ctx, f, msg); err != nil {
			return nil, [32]byte{}, err
		}
		// A message may have been revoked while the phone was uploading.
		if _, _, err := m.loadAdvertisedProto(ctx, f.key.chat, f.key.id); err != nil {
			return nil, [32]byte{}, err
		}
		payload, err = m.client.DownloadAny(ctx, msg)
		if mediaLinkExpired(err) {
			return nil, [32]byte{}, fmt.Errorf("%w: refreshed link expired; try again later", domain.ErrMediaRetryUnavailable)
		}
	}
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("mediaadapter: download: %w", err)
	}
	if int64(len(payload)) > domain.MaxInboundMediaBytes {
		return nil, [32]byte{}, fmt.Errorf("mediaadapter: payload %d exceeds %d: %w",
			len(payload), domain.MaxInboundMediaBytes, domain.ErrMessageTooLarge)
	}

	gotSHA := sha256.Sum256(payload)
	if sha != ([32]byte{}) && gotSHA != sha {
		return nil, [32]byte{}, fmt.Errorf("mediaadapter: sha256 mismatch: want %x got %x", sha, gotSHA)
	}
	return payload, gotSHA, nil
}

// Write implements app.MediaStore. Atomic tmp+rename, 0600 perms.
func (m *MediaAdapter) Write(ctx context.Context, ref domain.MediaRef, payload []byte, advertisedMime string, duration int64) (domain.MediaObject, error) {
	if err := mediafs.ValidateWrite(ctx, ref, payload, "mediaadapter"); err != nil {
		return domain.MediaObject{}, err
	}

	// Dedup here is a directory probe, not a map lookup: the layout is the
	// index, so an object written by a previous process is still a hit.
	if existingPath, err := m.findBySHA(ref.SHA256); err == nil {
		return m.loadObject(existingPath, ref.SHA256, advertisedMime, duration)
	}

	return mediafs.WriteObject(m.root, "mediaadapter", ref, payload, advertisedMime, duration, m.nowFn().Unix())
}

// GC implements app.MediaStore. Walks the content-addressed tree and
// removes files whose mtime predates cutoff (mtime doubles as
// last-access-at, bumped by Resolve via os.Chtimes).
func (m *MediaAdapter) GC(ctx context.Context, cutoff time.Time, dryRun bool) (app.GCReport, error) {
	if err := ctx.Err(); err != nil {
		return app.GCReport{}, err
	}
	report := app.GCReport{DryRun: dryRun}
	w := &gcWalk{report: &report, cutoff: cutoff, now: m.nowFn(), dryRun: dryRun}
	walkErr := filepath.WalkDir(m.root, w.visit)
	if walkErr != nil && !errors.Is(walkErr, fs.ErrNotExist) {
		return report, fmt.Errorf("mediaadapter: walk: %w", walkErr)
	}
	return report, nil
}

// gcWalk is the WalkDir visitor for GC: it decides, one file at a time,
// whether the entry is a candidate and then reports or deletes it.
type gcWalk struct {
	report *app.GCReport
	cutoff time.Time
	now    time.Time
	dryRun bool
}

func (w *gcWalk) visit(path string, d fs.DirEntry, walkErr error) error {
	if walkErr != nil {
		if errors.Is(walkErr, fs.ErrNotExist) {
			return nil
		}
		return walkErr
	}
	if !isCacheFile(d) {
		return nil
	}
	info, ok := statEntry(d)
	if !ok {
		return nil
	}
	if !info.ModTime().Before(w.cutoff) {
		return nil
	}
	w.report.Candidates++
	w.report.BytesFreed += info.Size()
	if w.dryRun {
		w.report.Files = append(w.report.Files, app.GCCandidate{
			SHA256:     shaFromPath(path),
			Path:       path,
			Size:       info.Size(),
			AgeSeconds: int64(w.now.Sub(info.ModTime()).Seconds()),
		})
		return nil
	}
	return w.remove(path)
}

// isCacheFile reports whether d is a stored object rather than a directory or
// one of the in-flight .tmp- files that Write renames into place.
func isCacheFile(d fs.DirEntry) bool {
	return !d.IsDir() && !strings.HasPrefix(d.Name(), ".tmp-")
}

// statEntry stats one walked entry, reporting ok=false when it vanished
// between the readdir and the stat — a transient race that GC simply skips.
func statEntry(d fs.DirEntry) (fs.FileInfo, bool) {
	info, err := d.Info()
	if err != nil {
		return nil, false
	}
	return info, true
}

// remove deletes one collected cache file and counts it in the report.
func (w *gcWalk) remove(path string) error {
	// The walk descends only paths under m.root, which we mkdir'd with
	// 0700 at construction time. We don't follow symlinks (WalkDir
	// default) and only Remove files whose path was produced by
	// WalkDir's own traversal of that private root. A TOCTOU attacker
	// would need write access to the 0700 dir, at which point they
	// already own the data.
	if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return fmt.Errorf("mediaadapter: remove %s: %w", path, rmErr)
	}
	w.report.Deleted++
	return nil
}

// MediaInfo is the per-message media metadata surfaced by media.list:
// content hash plus the advertised MIME/size/duration parsed from the raw
// proto envelope (the messages table stores none of these), and—when the
// payload is on disk—the cached path and its actual byte size. Issue #173.
type MediaInfo struct {
	MessageID       string
	SHA256          string // lowercase hex; "" when the proto carries no media
	AdvertisedMime  string
	AdvertisedSize  int64
	DurationSeconds int64
	// PTT marks an audio message the sender recorded as a push-to-talk
	// voice note. WhatsApp advertises voice notes and attached audio files
	// with the same audio/ogg MIME, so the proto flag is the only thing
	// that tells them apart without fetching and inspecting the payload.
	// Always false for non-audio media. Mirrors the outbound `ptt` on
	// sendMedia and the PTT already captured on live events
	// (translate_event.go).
	PTT        bool
	Cached     bool
	Path       string // set only when Cached
	CachedSize int64  // on-disk size; set only when Cached
}

// InspectMedia resolves media metadata for one stored message. It re-reads
// the message's raw proto (the messages table has no sha/size/duration
// columns) and probes the content-addressed cache WITHOUT bumping access
// time, so listing media does not defeat GC. present=false means the
// message carries no downloadable media (text / reaction / view-once /
// missing or legacy-empty proto); the caller should still list the row by
// its DB-side media_type. Issue #173.
func (m *MediaAdapter) InspectMedia(ctx context.Context, chatJID, messageID string) (info MediaInfo, present bool, err error) {
	if err := ctx.Err(); err != nil {
		return MediaInfo{}, false, err
	}
	_, raw, err := m.history.GetRawProto(ctx, chatJID, messageID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return MediaInfo{MessageID: messageID}, false, nil
		}
		return MediaInfo{}, false, fmt.Errorf("mediaadapter: inspect proto: %w", err)
	}
	if len(raw) == 0 {
		return MediaInfo{MessageID: messageID}, false, nil
	}
	msg := &waE2E.Message{}
	if err := proto.Unmarshal(raw, msg); err != nil {
		return MediaInfo{}, false, fmt.Errorf("mediaadapter: inspect unmarshal: %w", err)
	}
	sha, mimeType, size, duration, ok := extractMediaHints(msg)
	if !ok {
		return MediaInfo{MessageID: messageID}, false, nil
	}
	info = MediaInfo{
		MessageID:       messageID,
		SHA256:          hex.EncodeToString(sha[:]),
		AdvertisedMime:  mimeType,
		AdvertisedSize:  size,
		DurationSeconds: duration,
		// GetAudioMessage/GetPTT are both nil-safe generated getters, so
		// this reads false for every non-audio sub-message.
		PTT: msg.GetAudioMessage().GetPTT(),
	}
	if sha != ([32]byte{}) {
		if path, onDisk, found := m.statBySHA(sha); found {
			info.Cached = true
			info.Path = path
			info.CachedSize = onDisk
		}
	}
	return info, true, nil
}

// statBySHA reports the cached path and size for a content hash without
// touching access time (unlike Resolve, whose os.Chtimes would make a
// listing operation keep media alive across GC). ok=false on a cache miss.
func (m *MediaAdapter) statBySHA(sha [32]byte) (path string, size int64, ok bool) {
	p, err := m.findBySHA(sha)
	if err != nil {
		return "", 0, false
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", 0, false
	}
	return p, info.Size(), true
}

// shaFromPath reconstructs the 64-hex content hash from a cache file path.
// Layout is root/<h[:2]>/<h[2:]>.<ext>, so the hash is the parent dir name
// concatenated with the filename minus its extension. Returns "" if the
// result is not 64 hex chars (e.g. a stray file under the root).
func shaFromPath(path string) string {
	base := filepath.Base(path)
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	h := filepath.Base(filepath.Dir(path)) + base
	if len(h) != 64 {
		return ""
	}
	return h
}

// findBySHA returns the on-disk path keyed by sha256. Returns a wrapped
// os.ErrNotExist on miss.
func (m *MediaAdapter) findBySHA(sha [32]byte) (string, error) {
	if sha == ([32]byte{}) {
		return "", fmt.Errorf("mediaadapter: zero sha256: %w", os.ErrNotExist)
	}
	h := hex.EncodeToString(sha[:])
	pattern := filepath.Join(m.root, h[:2], h[2:]+".*")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return "", fmt.Errorf("mediaadapter: glob: %w", err)
	}
	for _, p := range matches {
		if !strings.HasPrefix(filepath.Base(p), ".tmp-") {
			return p, nil
		}
	}
	return "", fmt.Errorf("mediaadapter: %x: %w", sha, os.ErrNotExist)
}

// loadObject builds a MediaObject from an on-disk file and bumps its
// access time so GC treats it as recently used.
func (m *MediaAdapter) loadObject(path string, sha [32]byte, advertisedMime string, duration int64) (domain.MediaObject, error) {
	info, err := os.Stat(path)
	if err != nil {
		return domain.MediaObject{}, fmt.Errorf("mediaadapter: stat: %w", err)
	}
	head, err := readHead(path)
	if err != nil {
		return domain.MediaObject{}, err
	}
	detected := http.DetectContentType(head)
	ext := strings.TrimPrefix(filepath.Ext(path), ".")
	if ext == "" {
		ext = "bin"
	}
	ref := domain.MediaRef{
		SHA256: sha,
		Mime:   detected,
		Size:   info.Size(),
		Ext:    ext,
	}
	now := m.nowFn()
	_ = os.Chtimes(path, now, now)
	return domain.MediaObject{
		Ref:             ref,
		Path:            path,
		MimeAdvertised:  advertisedMime,
		MimeDetected:    detected,
		DurationSeconds: duration,
		FetchedAt:       info.ModTime().Unix(),
		LastAccessAt:    now.Unix(),
	}, nil
}

func readHead(path string) ([]byte, error) {
	// path is always produced by findBySHA (filepath.Glob under m.root) or
	// by WalkDir traversal of the same 0700 root. Callers never forward
	// attacker-controlled input here.
	f, err := os.Open(path) //nolint:gosec // G304: path is walk-produced under 0700 media root
	if err != nil {
		return nil, fmt.Errorf("mediaadapter: open: %w", err)
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 512)
	n, err := f.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("mediaadapter: read: %w", err)
	}
	return buf[:n], nil
}

// extractMediaHints pulls the downloadable fields off whichever media
// sub-message is present. mediaPresent=false means the message is
// text-only / reaction / etc.
func extractMediaHints(msg *waE2E.Message) (sha [32]byte, advertisedMime string, size int64, duration int64, mediaPresent bool) {
	if img := msg.GetImageMessage(); img != nil {
		copyShaBytes(&sha, img.GetFileSHA256())
		return sha, img.GetMimetype(), int64(img.GetFileLength()), 0, true //nolint:gosec // G115: advertised length only; actual fetch capped by MaxInboundMediaBytes
	}
	if vid := msg.GetVideoMessage(); vid != nil {
		copyShaBytes(&sha, vid.GetFileSHA256())
		return sha, vid.GetMimetype(), int64(vid.GetFileLength()), int64(vid.GetSeconds()), true //nolint:gosec // G115: advertised length only; actual fetch capped by MaxInboundMediaBytes
	}
	if aud := msg.GetAudioMessage(); aud != nil {
		copyShaBytes(&sha, aud.GetFileSHA256())
		return sha, aud.GetMimetype(), int64(aud.GetFileLength()), int64(aud.GetSeconds()), true //nolint:gosec // G115: advertised length only; actual fetch capped by MaxInboundMediaBytes
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		copyShaBytes(&sha, doc.GetFileSHA256())
		return sha, doc.GetMimetype(), int64(doc.GetFileLength()), 0, true //nolint:gosec // G115: advertised length only; actual fetch capped by MaxInboundMediaBytes
	}
	if stk := msg.GetStickerMessage(); stk != nil {
		copyShaBytes(&sha, stk.GetFileSHA256())
		return sha, stk.GetMimetype(), int64(stk.GetFileLength()), 0, true //nolint:gosec // G115: advertised length only; actual fetch capped by MaxInboundMediaBytes
	}
	return [32]byte{}, "", 0, 0, false
}

func copyShaBytes(dst *[32]byte, src []byte) {
	if len(src) != 32 {
		return
	}
	copy(dst[:], src)
}

func sniffMime(payload []byte, advertised string) string {
	detected := http.DetectContentType(payload)
	if detected != "" && !strings.HasPrefix(detected, mimeOctetStream) {
		return detected
	}
	if advertised != "" {
		return advertised
	}
	return mimeOctetStream
}

// extsByType is mime.ExtensionsByType; a variable so tests need not depend
// on the host's /etc/mime.types.
var extsByType = mime.ExtensionsByType

// sniffExt mirrors sniffMime: a specific sniffed type names the extension;
// a generic one (application/octet-stream) defers to the advertised type.
func sniffExt(payload []byte, advertisedMime string) string {
	candidates := []string{http.DetectContentType(payload), advertisedMime}
	if strings.HasPrefix(candidates[0], mimeOctetStream) {
		candidates = candidates[1:]
	}
	for _, c := range candidates {
		if exts, err := extsByType(stripMimeParams(c)); err == nil && len(exts) > 0 {
			return strings.TrimPrefix(exts[0], ".")
		}
	}
	return "bin"
}

func stripMimeParams(s string) string {
	if i := strings.Index(s, ";"); i > 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

// Compile-time assertion that MediaAdapter satisfies app.MediaStore.
var _ app.MediaStore = (*MediaAdapter)(nil)
