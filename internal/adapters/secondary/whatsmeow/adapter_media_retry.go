package whatsmeow

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	waClient "go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"golang.org/x/time/rate"

	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// Three refreshes can start together. Refill one per five seconds per paired
// client so a bulk read cannot turn into a burst of phone uploads. Do not queue
// above this budget. The receipt and response together have a 15-second limit.
const (
	mediaRetryBurst    = 3
	mediaRetryInterval = 5 * time.Second
	mediaRetryTimeout  = 15 * time.Second
)

type mediaFlightKey struct {
	chat domain.JID
	id   domain.MessageID
}

type mediaDownloadFlight struct {
	key  mediaFlightKey
	done chan struct{}
	out  app.DownloadReport
	err  error

	// Protected by mediaRetryState.mu. A nil reply means no receipt has
	// been admitted. The event handler never closes the buffered channel.
	info    waTypes.MessageInfo
	started time.Time
	reply   chan *events.MediaRetry
}

type mediaRetryDecoder func(*events.MediaRetry, []byte) (*waMmsRetry.MediaRetryNotification, error)

type mediaRetryState struct {
	mu      sync.Mutex
	flights map[mediaFlightKey]*mediaDownloadFlight
	limit   *rate.Limiter
}

// do shares the whole cold download, not just the phone response. Otherwise
// a second stale CDN response can race the first refresh and start another
// receipt. Followers can stop waiting without cancelling the active caller.
// If that caller's context ends, a live follower can claim the next flight.
func (s *mediaRetryState) do(ctx context.Context, key mediaFlightKey, fn func(*mediaDownloadFlight) (app.DownloadReport, error)) (app.DownloadReport, error) {
	for {
		s.mu.Lock()
		f := s.flights[key]
		if f == nil {
			break // Keep the lock through registration.
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return app.DownloadReport{}, ctx.Err()
		case <-f.done:
			if err := ctx.Err(); err != nil {
				return app.DownloadReport{}, err
			}
			if !errors.Is(f.err, context.Canceled) && !errors.Is(f.err, context.DeadlineExceeded) {
				return f.out, f.err
			}
			// Reacquire the lock so exactly one live caller takes over.
		}
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return app.DownloadReport{}, err
	}
	f := &mediaDownloadFlight{key: key, done: make(chan struct{}), err: errors.New("mediaadapter: download interrupted")}
	if s.flights == nil {
		s.flights = make(map[mediaFlightKey]*mediaDownloadFlight)
	}
	s.flights[key] = f
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.flights, key)
		close(f.done)
		s.mu.Unlock()
	}()
	f.out, f.err = fn(f)
	return f.out, f.err
}

func (s *mediaRetryState) admit(f *mediaDownloadFlight, info waTypes.MessageInfo) <-chan *events.MediaRetry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limit == nil {
		s.limit = rate.NewLimiter(rate.Every(mediaRetryInterval), mediaRetryBurst)
	}
	now := time.Now()
	if !s.limit.AllowN(now, 1) {
		return nil
	}
	f.info = info
	f.started = now.Truncate(time.Second) // WhatsApp response timestamps have second precision.
	f.reply = make(chan *events.MediaRetry, 1)
	return f.reply
}

func (s *mediaRetryState) deliver(evt *events.MediaRetry) {
	chat, err := domain.Parse(evt.ChatID.ToNonAD().String())
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.flights[mediaFlightKey{chat, domain.MessageID(evt.MessageID)}]
	if f == nil || f.reply == nil || evt.FromMe != f.info.IsFromMe || evt.Timestamp.Before(f.started) {
		return
	}
	if f.info.IsGroup && evt.SenderID.ToNonAD() != f.info.Sender {
		return
	}
	select {
	case f.reply <- evt:
	default: // duplicate or late response; never block the event handler
	}
}

func mediaLinkExpired(err error) bool {
	return errors.Is(err, waClient.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, waClient.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, waClient.ErrMediaDownloadFailedWith410)
}

// refreshTarget follows DownloadAny's sub-message order. Only the path is
// replaced; the stored key, hashes, length and MIME survive the retry.
func refreshTarget(msg *waE2E.Message) (key []byte, path **string) {
	switch {
	case msg.ImageMessage != nil:
		return msg.ImageMessage.MediaKey, &msg.ImageMessage.DirectPath
	case msg.VideoMessage != nil:
		return msg.VideoMessage.MediaKey, &msg.VideoMessage.DirectPath
	case msg.AudioMessage != nil:
		return msg.AudioMessage.MediaKey, &msg.AudioMessage.DirectPath
	case msg.DocumentMessage != nil:
		return msg.DocumentMessage.MediaKey, &msg.DocumentMessage.DirectPath
	case msg.StickerMessage != nil:
		return msg.StickerMessage.MediaKey, &msg.StickerMessage.DirectPath
	default:
		return nil, nil
	}
}

func (m *MediaAdapter) refreshInfo(ctx context.Context, key mediaFlightKey) (waTypes.MessageInfo, error) {
	chat, err := waTypes.ParseJID(key.chat.String())
	if err != nil {
		return waTypes.MessageInfo{}, err
	}
	sender, fromMe, _, err := m.history.GetMessageIdentity(ctx, key.chat, key.id)
	if err != nil {
		return waTypes.MessageInfo{}, err
	}
	source := waTypes.MessageSource{Chat: chat, IsFromMe: fromMe, IsGroup: chat.Server == waTypes.GroupServer}
	if source.IsGroup {
		participant, err := waTypes.ParseJID(sender)
		if err != nil {
			return waTypes.MessageInfo{}, err
		}
		source.Sender = participant.ToNonAD()
		jid, err := domain.Parse(source.Sender.String())
		if err != nil || !jid.IsAddressable() || jid.IsGroup() {
			return waTypes.MessageInfo{}, errors.New("invalid group participant")
		}
	}
	return waTypes.MessageInfo{MessageSource: source, ID: key.id.String()}, nil
}

func (m *MediaAdapter) refreshMedia(ctx context.Context, f *mediaDownloadFlight, msg *waE2E.Message) error {
	key, path := refreshTarget(msg)
	if len(key) != 32 || path == nil {
		return fmt.Errorf("%w: message lacks a media key", domain.ErrMediaRetryUnavailable)
	}
	info, err := m.refreshInfo(ctx, f.key)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("%w: message addressing is unavailable", domain.ErrMediaRetryUnavailable)
	}
	ch := m.retries.admit(f, info)
	if ch == nil {
		return fmt.Errorf("%w: phone refresh limit reached; try again later", domain.ErrMediaRetryUnavailable)
	}
	wait, cancel := context.WithTimeout(ctx, mediaRetryTimeout)
	defer cancel()
	if wait.Err() != nil {
		return mediaRetryWaitError(ctx)
	}
	if err := m.client.SendMediaRetryReceipt(wait, &info, key); err != nil {
		if wait.Err() != nil {
			return mediaRetryWaitError(ctx)
		}
		return fmt.Errorf("%w: could not ask the phone; try again later", domain.ErrMediaRetryUnavailable)
	}
	select {
	case <-wait.Done():
		return mediaRetryWaitError(ctx)
	case evt := <-ch:
		if wait.Err() != nil {
			return mediaRetryWaitError(ctx)
		}
		newPath, err := m.refreshedPath(evt, key)
		if err != nil {
			return err
		}
		*path = &newPath
		return nil
	}
}

func mediaRetryWaitError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("%w: phone did not answer in time; try again later", domain.ErrMediaRetryUnavailable)
}

func (m *MediaAdapter) refreshedPath(evt *events.MediaRetry, key []byte) (string, error) {
	notif, err := m.decodeMediaRetry(evt, key)
	if errors.Is(err, waClient.ErrMediaNotAvailableOnPhone) || (err == nil && notif != nil && notif.GetResult() == waMmsRetry.MediaRetryNotification_NOT_FOUND) {
		return "", domain.ErrMediaGone
	}
	if err != nil || notif == nil || notif.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS {
		return "", fmt.Errorf("%w: phone did not return a usable upload; try again later", domain.ErrMediaRetryUnavailable)
	}
	if id := notif.GetStanzaID(); id != "" && id != evt.MessageID {
		return "", fmt.Errorf("%w: phone returned a different message id; try again later", domain.ErrMediaRetryUnavailable)
	}
	path := notif.GetDirectPath()
	u, err := url.ParseRequestURI(path)
	if err != nil || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || u.Host != "" {
		return "", fmt.Errorf("%w: phone returned an invalid media path; try again later", domain.ErrMediaRetryUnavailable)
	}
	return path, nil
}
