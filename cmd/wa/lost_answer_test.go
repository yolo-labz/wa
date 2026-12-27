package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/memory"
	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// Drop only the first response, after the in-memory daemon has accepted the send.
type lostSendReply struct{ daemon *app.Dispatcher }

func (r lostSendReply) RoundTrip(req *http.Request) (*http.Response, error) {
	defer func() { _ = req.Body.Close() }()
	var rpc struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(req.Body).Decode(&rpc); err != nil {
		return nil, err
	}
	if _, err := r.daemon.Handle(req.Context(), rpc.Method, rpc.Params); err != nil {
		return nil, err
	}
	return nil, io.EOF
}

func TestRemoteLostSendReply(t *testing.T) {
	const to = "15550100100@s.whatsapp.net"
	for method, params := range map[string]map[string]any{
		"send":      {"to": to, "body": "fixture"},
		"sendMedia": {"to": to, "bytes": []byte("fixture"), "mime": "image/png"},
	} {
		t.Run(method, func(t *testing.T) {
			a := memory.New(nil)
			a.Grant(domain.MustJID(to), domain.ActionSend)
			d := app.NewDispatcher(app.DispatcherConfig{
				Sender: a, Events: a, Allowlist: a, Audit: a, SessionCreated: time.Now().Add(-30 * 24 * time.Hour),
			})
			defer func() { _ = d.Close() }()
			old := noRedirectClient
			noRedirectClient = &http.Client{Transport: lostSendReply{d}}
			defer func() { noRedirectClient = old }()
			_, code, err := callRemote(t.Context(), "https://wa.invalid", "", method, params)
			if n := len(a.Sent()); n != 1 {
				t.Fatalf("fake sends=%d, want 1 before reply loss: %v", n, err)
			}
			if code == 10 || err == nil || !strings.Contains(strings.ToLower(err.Error()), "do not resend") {
				t.Errorf("one accepted send: exit=%d err=%v, want unknown outcome and do not resend", code, err)
			}
		})
	}
}

// Only a connection that was never made proves that nothing was sent.
func TestRemoteSendWithoutAnswer(t *testing.T) {
	t.Setenv("WA_REMOTE_INSECURE", "1")
	cutOff := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"jsonrpc"`)
	}
	badGateway := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }
	for name, tc := range map[string]struct {
		method string
		answer http.HandlerFunc // nil: nothing listens
		want   int
	}{
		"send, answer cut off":    {"send", cutOff, exitOutcomeUnknown},
		"send, proxy error":       {"send", badGateway, exitOutcomeUnknown},
		"approve, proxy error":    {"draft.approve", badGateway, exitOutcomeUnknown},
		"schedule, proxy error":   {"schedule.send", badGateway, exitOutcomeUnknown},
		"send, never connected":   {"send", nil, exitUnavailable},
		"status, proxy error":     {"status", badGateway, 70},
		"status, never connected": {"status", nil, exitUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			url := "http://127.0.0.1:1"
			if tc.answer != nil {
				srv := httptest.NewServer(tc.answer)
				defer srv.Close()
				url = srv.URL
			}
			_, code, err := callRemote(t.Context(), url, "tok", tc.method, map[string]any{})
			checkLostAnswer(t, code, err, tc.want)
		})
	}
}

// The local socket: the daemon reads the request and goes away.
func TestLocalSendWithoutAnswer(t *testing.T) {
	dir, err := os.MkdirTemp("", "wa-la-*") // short: a unix socket path is limited
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(dir, "wa.sock"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			br := bufio.NewReader(conn)
			if _, err := br.ReadString('\n'); err == nil { // system.hello
				_, _ = io.WriteString(conn, `{"jsonrpc":"2.0","id":1,"result":{}}`+"\n")
				_, _ = br.ReadString('\n')
			}
			_ = conn.Close()
		}
	}()
	defer func() { _ = ln.Close(); <-done }()
	for method, want := range map[string]int{"send": exitOutcomeUnknown, "status": exitGeneric} {
		_, code, err := callAndClose(ln.Addr().String(), method, map[string]any{})
		checkLostAnswer(t, code, err, want)
	}
}

func checkLostAnswer(t *testing.T, code int, err error, want int) {
	t.Helper()
	if code != want || err == nil || strings.Contains(err.Error(), "; check ") != (want == exitOutcomeUnknown) {
		t.Errorf("exit=%d err=%v, want exit %d", code, err, want)
	}
}
