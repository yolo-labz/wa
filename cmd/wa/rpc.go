// Package main is the wa CLI client.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"

	"github.com/yolo-labz/wa/v2/internal/app"
	"github.com/yolo-labz/wa/v2/internal/domain"
)

// sendHello performs the FR-012 handshake the daemon enforces since
// v2.0.0: every connection's first frame must be a system.hello with
// protoVersion == domain.ProtoVersion, else the daemon rejects with
// -32008 protocol_mismatch. callAndClose must call this immediately
// after dial, before the user's method, or all CLI commands fail.
func sendHello(conn net.Conn) error {
	params, err := json.Marshal(struct {
		ProtoVersion int `json:"protoVersion"`
	}{ProtoVersion: domain.ProtoVersion})
	if err != nil {
		return fmt.Errorf("marshal hello params: %w", err)
	}
	if _, rpcErr, err := call(conn, "system.hello", json.RawMessage(params)); err != nil {
		return fmt.Errorf("system.hello: %w", err)
	} else if rpcErr != nil {
		return rpcErr
	}
	return nil
}

// sendHelloOn performs the FR-012 handshake over an existing connection using
// the supplied persistent reader. Unlike sendHello (which calls the one-shot
// call() with its own throwaway reader), this keeps the entire connection
// lifecycle — handshake plus every subsequent request — reading through the
// same *bufio.Reader, so no response bytes can be stranded in a reader that
// is discarded after the handshake. Used by the media.fetchBytes chunk loop.
func sendHelloOn(conn net.Conn, br *bufio.Reader) error {
	params, err := json.Marshal(struct {
		ProtoVersion int `json:"protoVersion"`
	}{ProtoVersion: domain.ProtoVersion})
	if err != nil {
		return fmt.Errorf("marshal hello params: %w", err)
	}
	if _, rpcErr, err := callOn(conn, br, "system.hello", json.RawMessage(params)); err != nil {
		return fmt.Errorf("system.hello: %w", err)
	} else if rpcErr != nil {
		return rpcErr
	}
	return nil
}

// rpcRequest is a JSON-RPC 2.0 request.
type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// rpcResponse is a JSON-RPC 2.0 response.
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// rpcError is the error object in a JSON-RPC response.
type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message)
}

// nextID is a process-global monotonic counter for JSON-RPC request IDs.
var nextID atomic.Int64

// dial connects to the daemon's unix socket. Uses context.Background()
// because the wa CLI is a short-lived invocation; the dial isn't
// expected to be cancelled mid-call.
func dial(socketPath string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(context.Background(), "unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", socketPath, err)
	}
	return conn, nil
}

// call sends one JSON-RPC request on conn and reads the answer.
func call(conn net.Conn, method string, params any) (json.RawMessage, *rpcError, error) {
	return callOn(conn, bufio.NewReader(conn), method, params)
}

// maxResponseBytes bounds one answer of the daemon, the same on the socket and
// over HTTP.
const maxResponseBytes = 16 << 20 // 16 MiB

// readFrame reads one '\n'-terminated answer. It gives up as soon as the answer
// is larger than maxResponseBytes, so a broken peer cannot fill the memory.
func readFrame(br *bufio.Reader) ([]byte, error) {
	var frame []byte
	for {
		part, err := br.ReadSlice('\n')
		if len(frame)+len(part) > maxResponseBytes {
			return nil, fmt.Errorf("the answer exceeds the %d-byte limit", maxResponseBytes)
		}
		frame = append(frame, part...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return frame, err
		}
	}
}

// callOn sends one JSON-RPC request on an already-dialled, already-handshaked
// connection and reads exactly one '\n'-delimited response frame from br. br
// MUST be the only reader over conn so no pipelined response bytes are lost
// between successive calls.
//
// Returns (result, rpcError, transportError): a non-nil rpcError is a
// well-formed JSON-RPC error from the daemon; a non-nil transportError is a
// connection/parse failure.
func callOn(conn net.Conn, br *bufio.Reader, method string, params any) (json.RawMessage, *rpcError, error) {
	// json.Marshal would base64-encode raw []byte params; embed them verbatim.
	if b, ok := params.([]byte); ok {
		params = json.RawMessage(b)
	}
	req := rpcRequest{
		JSONRPC: "2.0",
		ID:      nextID.Add(1),
		Method:  method,
		Params:  params,
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal request: %w", err)
	}
	data = append(data, '\n')
	if _, err := conn.Write(data); err != nil {
		return nil, nil, fmt.Errorf("write request: %w", err)
	}

	line, err := readFrame(br)
	if errors.Is(err, io.EOF) && len(line) == 0 {
		return nil, nil, errors.New("read response: connection closed")
	}
	if err != nil && len(line) == 0 {
		return nil, nil, fmt.Errorf("read response: %w", err)
	}
	var resp rpcResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, nil, fmt.Errorf("unmarshal response: %w", err)
	}
	if resp.Error != nil {
		return nil, resp.Error, nil
	}
	return resp.Result, nil, nil
}

// callAndClose dials, calls, closes, and maps errors to exit codes.
// Returns: result JSON, exit code, error (for transport failures).
//
// Spec 110c v0: when --remote is set globally, the call is routed
// over HTTP instead of the unix socket. socketPath is ignored in
// that mode. The token is read from the WA_TOKEN env var only —
// per Codex review §HIGH on PR #111, accepting it via --token would
// leak the secret through argv (visible to other users via /proc
// and ps).
func callAndClose(socketPath, method string, params any) (json.RawMessage, int, error) {
	if app.IsSendClass(method) {
		// A send promoted past the return deadline answers a job envelope:
		// follow it with jobs.get and print the send's own result, never
		// call the method again (p8 L1). Derived from the class table.
		return callJob(context.Background(), socketPath, method, params, sendJobBudget)
	}
	return callAndCloseCtx(context.Background(), socketPath, method, params)
}

// interruptNote is what an interrupt did to the call. A send is never
// cancelled by a hang-up (the daemon detaches it), so it may still complete;
// every other method is cancelled with the request, which is `other`.
func interruptNote(method, other string) string {
	if app.IsSendClass(method) {
		return "the daemon keeps the send running and it may still complete: do not resend; check the thread"
	}
	return other
}

// lostAnswer is the result of a request that may have reached the daemon but
// got no usable answer. A send may then have gone out, or a message may be
// scheduled, so it must not end like "the daemon is not running", which invites
// the caller to repeat it.
func lostAnswer(method string, code int, err error) (json.RawMessage, int, error) {
	note := "the send may still complete: do not resend; check the thread"
	switch {
	case method == "schedule.send":
		note = "the message may be scheduled: do not schedule it again; check `wa schedule list`"
	case !app.IsSendClass(method):
		return nil, code, err
	}
	return nil, exitOutcomeUnknown, fmt.Errorf("%w; %s", err, note)
}

// callAndCloseCtx is callAndClose that an interrupt can end: when ctx is
// done before the answer, the socket closes, which cancels the daemon's
// call, and the result is exit 130. A remote call is abandoned the same way.
func callAndCloseCtx(ctx context.Context, socketPath, method string, params any) (json.RawMessage, int, error) {
	if flagRemote != "" {
		res, code, err := callRemote(ctx, flagRemote, os.Getenv("WA_TOKEN"), method, params)
		if err != nil && errors.Is(ctx.Err(), context.Canceled) {
			return nil, 130, fmt.Errorf("interrupted; %s", interruptNote(method, fmt.Sprintf("the request to %s was abandoned", method)))
		}
		return res, code, err
	}

	conn, err := dial(socketPath)
	if err != nil {
		return nil, 10, err // service unavailable
	}
	defer func() { _ = conn.Close() }()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()

	if err := sendHello(conn); err != nil {
		return nil, 1, err
	}

	result, rpcErr, err := call(conn, method, params)
	if ctx.Err() != nil && (err != nil || rpcErr != nil) {
		return nil, 130, fmt.Errorf("interrupted; %s", interruptNote(method, fmt.Sprintf("the daemon cancels %s when the connection closes", method)))
	}
	if err != nil {
		return lostAnswer(method, 1, err)
	}
	if rpcErr != nil {
		return nil, rpcCodeToExit(rpcErr.Code), rpcErr
	}
	return result, 0, nil
}
