package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yolo-labz/wa/v2/internal/adapters/primary/socket"
	"github.com/yolo-labz/wa/v2/internal/adapters/primary/socket/sockettest"
	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/memory"
	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/sqlitedrafts"
	"github.com/yolo-labz/wa/v2/internal/adapters/secondary/sqlitetokens"
	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
	"github.com/yolo-labz/wa/v2/internal/mcpbridge"
)

// Lose the acknowledgement only after the fake has recorded the send.
type lostAckSender struct{ *memory.Adapter }

func (s lostAckSender) Send(ctx context.Context, msg domain.Message) (domain.MessageID, error) {
	id, err := s.Adapter.Send(ctx, msg)
	if err != nil {
		return "", err
	}
	return "", domain.NewSendUncertain(id, context.DeadlineExceeded)
}

// Both listeners share the production dispatcher. Only the owner socket
// can decide a draft in this fixture. Neither bearer has send scope.
func draftListeners(t *testing.T, mem *memory.Adapter, sender app.MessageSender, store app.DraftStore, tokens *sqlitetokens.Store) (string, mcpbridge.Caller) {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	d := app.NewDispatcher(app.DispatcherConfig{
		Sender: sender, Events: mem, Contacts: mem, Groups: mem, Session: mem,
		Allowlist: mem, Audit: mem, History: mem, Pairer: mem, Drafts: store,
		Profile: "test", SessionCreated: time.Now().Add(-30 * 24 * time.Hour), Logger: log,
	})
	t.Cleanup(func() { _ = d.Close() })
	da := newDispatcherAdapter(t.Context(), d, nil)
	da.tokens.Store(tokens)
	t.Cleanup(da.Close)

	path := sockettest.TempSocketPath(t)
	srv := socket.NewServer(socketCaller{da, "test"}, log, socket.WithShutdownDeadline(2*time.Second))
	done := make(chan error, 1)
	go func() { done <- srv.Run(t.Context(), path) }()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Errorf("owner socket: %v", err)
		}
	})
	sockettest.WaitForSocket(t, path, 3*time.Second)
	return mcpHTTPServerStore(t, da, &tokenStoreShim{tokens}), socketRPC(path)
}

type flowDraft struct {
	ID, Target, Payload, State, DecidedBy, Outcome, MessageID, OutcomeDetail string
	ExpiresAt, AcceptedAt                                                    int64
}

func decodeFlowDraft(t *testing.T, raw []byte) flowDraft {
	t.Helper()
	var out struct{ Draft flowDraft }
	if err := json.Unmarshal(raw, &out); err != nil || out.Draft.ID == "" {
		t.Fatalf("missing draft: %s (%v)", raw, err)
	}
	return out.Draft
}

func TestMCPDraftFlow(t *testing.T) {
	// Even when send tokens can send directly, draft adds only the proposal.
	t.Setenv("WAD_MCP_SEND_MODE", "direct")
	tokens, err := sqlitetokens.Open(t.Context(), filepath.Join(t.TempDir(), "tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tokens.Close() })
	issue := func(scope sqlitetokens.Scope) string {
		tok, err := tokens.Issue(t.Context(), "fixture-"+string(scope), scope, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return tok.Raw
	}
	readToken, draftToken := issue(sqlitetokens.ScopeRead), issue(sqlitetokens.ScopeDraft)
	const (
		tool = "wa_create_message_draft"
		to   = "15550000001@s.whatsapp.net"
		body = "  Teste: \"ação\" & <texto>\nsegunda linha  "
	)
	proposal := &mcp.CallToolParams{Name: tool, Arguments: map[string]any{"to": to, "body": body}}

	for _, tc := range []struct {
		name, state, outcome string
		approveCode          int
	}{
		{"read only", "", "", 0},
		{"approve", "approved", "accepted", 0},
		{"reject", "rejected", "", -32109},
		{"expire", "expired", "", -32109},
		{"not allowlisted", "pending_review", "", -32100},
		{"lost ack", "approved", "uncertain", -32023},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, err := sqlitedrafts.Open(ctx, filepath.Join(t.TempDir(), "drafts.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			mem := memory.New(nil)
			if tc.name != "not allowlisted" {
				mem.Grant(domain.MustJID(to), domain.ActionSend)
			}
			var sender app.MessageSender = mem
			if tc.name == "lost ack" {
				sender = lostAckSender{mem}
			}
			addr, owner := draftListeners(t, mem, sender, store, tokens)
			client := connectMCP(t, addr, draftToken)
			if tc.name == "read only" {
				reader := connectMCP(t, addr, readToken)
				read := toolSet(t, reader)
				if read[tool] || read["wa_send_message"] || !read["wa_draft_review"] {
					t.Fatalf("read tools: %v", read)
				}
				read[tool] = true
				if draft := toolSet(t, client); !maps.Equal(read, draft) {
					t.Fatalf("draft tools: %v, want read plus proposal", draft)
				}
				if _, err := reader.CallTool(ctx, proposal); err == nil || !strings.Contains(err.Error(), "unknown tool") {
					t.Fatalf("read proposal: %v, want unknown tool", err)
				}
				return
			}

			res, err := client.CallTool(ctx, proposal)
			if err != nil || res.IsError {
				t.Fatalf("proposal: %v %v", res, err)
			}
			made := decodeFlowDraft(t, []byte(toolText(res)))
			local := func(method string, wantCode int) flowDraft {
				t.Helper()
				raw, refusal, err := owner(ctx, method, map[string]string{"id": made.ID, "by": "cli"})
				if err != nil || (refusal == nil) != (wantCode == 0) || (refusal != nil && refusal.Code != wantCode) {
					t.Fatalf("%s: %v %v, want code %d", method, refusal, err, wantCode)
				}
				if refusal != nil {
					return flowDraft{}
				}
				return decodeFlowDraft(t, raw)
			}
			review := local("draft.get", 0)
			var payload struct{ To, Body string }
			if review != made || review.State != "pending_review" || review.Target != to || len(mem.Sent()) != 0 ||
				json.Unmarshal([]byte(review.Payload), &payload) != nil || payload.To != to || payload.Body != body {
				t.Fatalf("proposal and local review differ or sent early: %+v %+v", made, review)
			}
			switch tc.name {
			case "reject":
				local("draft.reject", 0)
			case "expire":
				if n, err := store.ExpireDue(ctx, "test", time.Unix(review.ExpiresAt, 0)); err != nil || n != 1 {
					t.Fatalf("expire: %d %v", n, err)
				}
			}
			answer := local("draft.approve", tc.approveCode)
			if tc.state == "approved" {
				local("draft.approve", -32109)
			}
			got := local("draft.get", 0)
			if got.ID != made.ID || got.State != tc.state || got.Outcome != tc.outcome {
				t.Fatalf("stored: %+v, want %s/%s", got, tc.state, tc.outcome)
			}
			sent := mem.Sent()
			if tc.state != "approved" {
				if len(sent) != 0 || got.MessageID != "" || got.AcceptedAt != 0 {
					t.Fatalf("%d sends or false receipt: %+v", len(sent), got)
				}
				return
			}
			if len(sent) != 1 {
				t.Fatalf("%d sends after replay, want 1", len(sent))
			}
			if msg, ok := sent[0].(domain.TextMessage); !ok || msg.Recipient.String() != payload.To || msg.Body != payload.Body {
				t.Fatalf("send differs from review: %#v", sent[0])
			}
			if got.DecidedBy != "cli" || got.MessageID != "mem-msg-1" {
				t.Fatalf("wrong reviewer or message: %+v", got)
			}
			if tc.outcome == "accepted" {
				if got != answer || got.AcceptedAt <= 0 {
					t.Fatalf("receipt changed: %+v -> %+v", answer, got)
				}
			} else if got.AcceptedAt != 0 || !strings.Contains(got.OutcomeDetail, "do not resend") {
				t.Fatalf("lost acknowledgement: %+v", got)
			}
		})
	}
}
