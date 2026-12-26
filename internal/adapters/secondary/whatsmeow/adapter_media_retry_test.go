package whatsmeow

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	waClient "go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

const (
	expiredMediaPath   = "/old?media=fixture"
	refreshedMediaPath = "/new?media=fixture"
)

func retryImageProto(t *testing.T) []byte {
	t.Helper()
	sha := sha256.Sum256(png)
	raw, err := proto.Marshal(&waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		FileSHA256: sha[:], FileLength: proto.Uint64(uint64(len(png))), Mimetype: proto.String("image/png"),
		MediaKey: make([]byte, 32), DirectPath: proto.String(expiredMediaPath),
	}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mediaRetryFixture(t *testing.T, dlErr error) (*MediaAdapter, *fakeWhatsmeowClient, domain.JID) {
	t.Helper()
	chat := domain.MustJID("12345678@s.whatsapp.net")
	m, fc, _ := mediaFixture(t, &mediaHistory{chatJID: chat.String(), rawProto: retryImageProto(t)})
	fc.DownloadAnyFn = func(_ context.Context, msg *waE2E.Message) ([]byte, error) {
		switch msg.GetImageMessage().GetDirectPath() {
		case expiredMediaPath:
			return nil, dlErr
		case refreshedMediaPath:
			return png, nil
		default:
			return nil, errors.New("unexpected media path")
		}
	}
	return m, fc, chat
}

func retryEvent(info *waTypes.MessageInfo) *events.MediaRetry {
	return &events.MediaRetry{
		MessageID: info.ID, ChatID: info.Chat, SenderID: info.Sender,
		FromMe: info.IsFromMe, Timestamp: time.Now(),
	}
}

func fakeRefreshedPath(path string) mediaRetryDecoder {
	return func(evt *events.MediaRetry, _ []byte) (*waMmsRetry.MediaRetryNotification, error) {
		if evt.Error != nil {
			return waClient.DecryptMediaRetryNotification(evt, nil)
		}
		return &waMmsRetry.MediaRetryNotification{
			Result:   waMmsRetry.MediaRetryNotification_SUCCESS.Enum(),
			StanzaID: &evt.MessageID, DirectPath: &path,
		}, nil
	}
}

func TestDownloadExpiredMediaRefreshes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"403", waClient.ErrMediaDownloadFailedWith403},
		{"404", waClient.ErrMediaDownloadFailedWith404},
		{"410", waClient.ErrMediaDownloadFailedWith410},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, fc, chat := mediaRetryFixture(t, fmt.Errorf("CDN: %w", tc.err))
			m.decodeMediaRetry = fakeRefreshedPath(refreshedMediaPath)
			download := fc.DownloadAnyFn
			downloads, receipts := 0, 0
			fc.DownloadAnyFn = func(ctx context.Context, msg *waE2E.Message) ([]byte, error) {
				downloads++
				return download(ctx, msg)
			}
			fc.SendMediaRetryFn = func(_ context.Context, info *waTypes.MessageInfo, key []byte) error {
				receipts++
				if info.ID != "M1" || info.Chat.String() != chat.String() || info.IsFromMe || len(key) != 32 {
					t.Errorf("bad retry receipt addressing: %+v", info)
				}
				fc.dispatch(retryEvent(info)) // A reply can arrive before Send returns.
				return nil
			}
			got, err := m.Download(t.Context(), chat, "M1", false)
			if err != nil || got.BytesFetched != int64(len(png)) || got.Cached {
				t.Fatalf("first download: %+v, %v", got, err)
			}
			cached, err := m.Download(t.Context(), chat, "M1", false)
			if err != nil || !cached.Cached || cached.BytesFetched != 0 {
				t.Fatalf("cached download: %+v, %v", cached, err)
			}
			if downloads != 2 || receipts != 1 {
				t.Fatalf("downloads=%d receipts=%d, want 2 and 1", downloads, receipts)
			}
		})
	}
}

func TestDownloadMediaRetryGone(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%t", encrypted), func(t *testing.T) {
			m, fc, chat := mediaRetryFixture(t, waClient.ErrMediaDownloadFailedWith410)
			if encrypted {
				m.decodeMediaRetry = func(*events.MediaRetry, []byte) (*waMmsRetry.MediaRetryNotification, error) {
					return &waMmsRetry.MediaRetryNotification{Result: waMmsRetry.MediaRetryNotification_NOT_FOUND.Enum()}, nil
				}
			}
			fc.SendMediaRetryFn = func(_ context.Context, info *waTypes.MessageInfo, _ []byte) error {
				evt := retryEvent(info)
				if !encrypted {
					evt.Error = &events.MediaRetryError{Code: 2}
				}
				fc.dispatch(evt)
				return nil
			}
			if _, err := m.Download(t.Context(), chat, "M1", false); !errors.Is(err, domain.ErrMediaGone) {
				t.Fatalf("got %v, want media gone", err)
			}
		})
	}
}

func TestDownloadMediaRetryTimeoutAndLateReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, fc, chat := mediaRetryFixture(t, waClient.ErrMediaDownloadFailedWith403)
		m.decodeMediaRetry = fakeRefreshedPath(refreshedMediaPath)
		var late *events.MediaRetry
		fc.SendMediaRetryFn = func(_ context.Context, info *waTypes.MessageInfo, _ []byte) error {
			late = retryEvent(info)
			late.Error = &events.MediaRetryError{Code: 2}
			return nil
		}
		start := time.Now()
		if _, err := m.Download(t.Context(), chat, "M1", false); !errors.Is(err, domain.ErrMediaRetryUnavailable) || !strings.Contains(err.Error(), "phone did not answer") {
			t.Fatalf("got %v, want no-answer error", err)
		}
		if elapsed := time.Since(start); elapsed != mediaRetryTimeout {
			t.Fatalf("waited %s, want %s", elapsed, mediaRetryTimeout)
		}
		fc.dispatch(late) // No flight remains.
		fc.SendMediaRetryFn = func(_ context.Context, info *waTypes.MessageInfo, _ []byte) error {
			fc.dispatch(late) // Old timestamp, even with the same message key.
			wrongChat := retryEvent(info)
			wrongChat.ChatID.User = "99999999"
			wrongChat.Error = late.Error
			fc.dispatch(wrongChat)
			wrongDirection := retryEvent(info)
			wrongDirection.FromMe = !info.IsFromMe
			wrongDirection.Error = late.Error
			fc.dispatch(wrongDirection)
			fc.dispatch(retryEvent(info))
			return nil
		}
		if _, err := m.Download(t.Context(), chat, "M1", false); err != nil {
			t.Fatalf("late or mismatched reply interfered with a fresh request: %v", err)
		}
	})
}

func TestDownloadMediaRetrySharesFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, fc, chat := mediaRetryFixture(t, waClient.ErrMediaDownloadFailedWith404)
		m.decodeMediaRetry = fakeRefreshedPath(refreshedMediaPath)
		requests := make(chan *waTypes.MessageInfo, 4)
		fc.SendMediaRetryFn = func(_ context.Context, info *waTypes.MessageInfo, _ []byte) error {
			requests <- info
			return nil
		}
		results := make(chan error, 2)
		run := func(ctx context.Context, out chan<- error) {
			got, err := m.Download(ctx, chat, "M1", false)
			if err == nil && got.BytesFetched != int64(len(png)) {
				err = fmt.Errorf("unexpected shared report: %+v", got)
			}
			out <- err
		}
		go run(t.Context(), results)
		info := <-requests
		go run(t.Context(), results)
		short, cancel := context.WithCancel(t.Context())
		defer cancel()
		stopped := make(chan error, 1)
		go run(short, stopped)
		synctest.Wait()
		cancel()
		if err := <-stopped; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled follower returned %v", err)
		}
		fc.dispatch(retryEvent(info))
		for range 2 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		if len(requests) != 0 {
			t.Fatal("overlapping downloads sent more than one receipt")
		}
	})
}

func TestDownloadMediaRetryWaiterTakesOver(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, fc, chat := mediaRetryFixture(t, waClient.ErrMediaDownloadFailedWith403)
				m.decodeMediaRetry = fakeRefreshedPath(refreshedMediaPath)
				sent := make(chan struct{})
				calls := 0
				fc.SendMediaRetryFn = func(_ context.Context, info *waTypes.MessageInfo, _ []byte) error {
					calls++
					if calls == 1 {
						close(sent)
					} else {
						fc.dispatch(retryEvent(info))
					}
					return nil
				}

				var first context.Context
				var cancel context.CancelFunc
				if errors.Is(want, context.Canceled) {
					first, cancel = context.WithCancel(t.Context())
				} else {
					first, cancel = context.WithTimeout(t.Context(), time.Second)
				}
				defer cancel()
				leader := make(chan error, 1)
				go func() {
					_, err := m.Download(first, chat, "M1", false)
					leader <- err
				}()
				<-sent
				waiter := make(chan error, 1)
				go func() {
					got, err := m.Download(t.Context(), chat, "M1", false)
					if err == nil && got.BytesFetched != int64(len(png)) {
						err = fmt.Errorf("unexpected download report: %+v", got)
					}
					waiter <- err
				}()
				synctest.Wait() // The waiter is already sharing the first flight.
				if errors.Is(want, context.Canceled) {
					cancel()
				}
				if err := <-leader; !errors.Is(err, want) {
					t.Fatalf("leader got %v, want %v", err, want)
				}
				if err := <-waiter; err != nil {
					t.Fatalf("live waiter did not take over: %v", err)
				}
				if calls != 2 {
					t.Fatalf("got %d receipts, want one per active caller", calls)
				}
			})
		})
	}
}

func TestDownloadMediaRetryCancelledCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, fc, chat := mediaRetryFixture(t, waClient.ErrMediaDownloadFailedWith403)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fc.SendMediaRetryFn = func(context.Context, *waTypes.MessageInfo, []byte) error {
			cancel()
			return nil
		}
		if _, err := m.Download(ctx, chat, "M1", false); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want cancellation", err)
		}
		if len(m.retries.flights) != 0 {
			t.Fatal("cancelled flight was retained")
		}
	})
}

func TestDownloadMediaRetryBoundsBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, fc, chat := mediaRetryFixture(t, waClient.ErrMediaDownloadFailedWith403)
		calls := 0
		fc.SendMediaRetryFn = func(_ context.Context, info *waTypes.MessageInfo, _ []byte) error {
			calls++
			evt := retryEvent(info)
			evt.Error = &events.MediaRetryError{Code: 2}
			fc.dispatch(evt)
			return nil
		}
		for i := range mediaRetryBurst + 7 {
			_, err := m.Download(t.Context(), chat, domain.MessageID(fmt.Sprintf("M%d", i)), false)
			if i < mediaRetryBurst {
				if !errors.Is(err, domain.ErrMediaGone) {
					t.Fatalf("request %d got %v, want gone", i, err)
				}
			} else if !errors.Is(err, domain.ErrMediaRetryUnavailable) || !strings.Contains(err.Error(), "limit reached") {
				t.Fatalf("request %d got %v, want limit", i, err)
			}
		}
		if calls != mediaRetryBurst {
			t.Fatalf("sent %d receipts, want %d", calls, mediaRetryBurst)
		}
		<-time.After(mediaRetryInterval)
		if _, err := m.Download(t.Context(), chat, "LATER", false); !errors.Is(err, domain.ErrMediaGone) || calls != mediaRetryBurst+1 {
			t.Fatalf("refilled slot: %v; %d receipts", err, calls)
		}
	})
}

func TestDownloadMediaRetryGroupParticipant(t *testing.T) {
	chat := domain.MustJID("120363000000000001@g.us")
	sender := "12345678@lid"
	m, fc, _ := mediaFixture(t, &mediaHistory{
		chatJID: chat.String(), rawProto: retryImageProto(t), sender: sender, fromMe: true,
	})
	m.decodeMediaRetry = fakeRefreshedPath(refreshedMediaPath)
	fc.DownloadAnyFn = func(_ context.Context, msg *waE2E.Message) ([]byte, error) {
		if msg.GetImageMessage().GetDirectPath() == refreshedMediaPath {
			return png, nil
		}
		return nil, waClient.ErrMediaDownloadFailedWith404
	}
	fc.SendMediaRetryFn = func(_ context.Context, info *waTypes.MessageInfo, _ []byte) error {
		if !info.IsGroup || !info.IsFromMe || info.Sender.String() != sender {
			t.Errorf("bad group retry addressing: %+v", info)
		}
		wrong := retryEvent(info)
		wrong.SenderID.User = "99999999"
		wrong.Error = &events.MediaRetryError{Code: 2}
		fc.dispatch(wrong)
		fc.dispatch(retryEvent(info))
		return nil
	}
	if _, err := m.Download(t.Context(), chat, "GROUP", false); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadMediaRetryRefusesRevoked(t *testing.T) {
	chat := domain.MustJID("12345678@s.whatsapp.net")
	hist := &mediaHistory{chatJID: chat.String(), rawProto: retryImageProto(t)}
	m, fc, _ := mediaFixture(t, hist)
	m.decodeMediaRetry = fakeRefreshedPath(refreshedMediaPath)
	downloads := 0
	fc.DownloadAnyFn = func(_ context.Context, _ *waE2E.Message) ([]byte, error) {
		downloads++
		return nil, waClient.ErrMediaDownloadFailedWith410
	}
	fc.SendMediaRetryFn = func(_ context.Context, info *waTypes.MessageInfo, _ []byte) error {
		hist.err = os.ErrNotExist // Revoked after the first scoped read.
		fc.dispatch(retryEvent(info))
		return nil
	}
	if _, err := m.Download(t.Context(), chat, "REVOKED", false); !errors.Is(err, app.ErrMessageNotFound) {
		t.Fatalf("got %v, want message not found", err)
	}
	if downloads != 1 {
		t.Fatalf("revoked media reached the CDN again: %d downloads", downloads)
	}
}

func TestDownloadMediaRetryNoSecondReceipt(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		first, second, want         error
		path                        string
		wantReceipts, wantDownloads int
	}{
		{"other error", errors.New("CDN offline"), nil, nil, "", 0, 1},
		{"refreshed link expired", waClient.ErrMediaDownloadFailedWith410, waClient.ErrMediaDownloadFailedWith410, domain.ErrMediaRetryUnavailable, refreshedMediaPath, 1, 2},
		{"invalid path", waClient.ErrMediaDownloadFailedWith403, nil, domain.ErrMediaRetryUnavailable, "//example.invalid/media", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, fc, chat := mediaRetryFixture(t, tc.first)
			m.decodeMediaRetry = fakeRefreshedPath(tc.path)
			receipts, downloads := 0, 0
			fc.DownloadAnyFn = func(_ context.Context, msg *waE2E.Message) ([]byte, error) {
				downloads++
				if msg.GetImageMessage().GetDirectPath() == expiredMediaPath {
					return nil, tc.first
				}
				return nil, tc.second
			}
			fc.SendMediaRetryFn = func(_ context.Context, info *waTypes.MessageInfo, _ []byte) error {
				receipts++
				fc.dispatch(retryEvent(info))
				return nil
			}
			want := tc.want
			if want == nil {
				want = tc.first
			}
			if _, err := m.Download(t.Context(), chat, "M1", false); !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
			if receipts != tc.wantReceipts || downloads != tc.wantDownloads {
				t.Fatalf("got %d receipts and %d downloads, want %d and %d", receipts, downloads, tc.wantReceipts, tc.wantDownloads)
			}
		})
	}
}
