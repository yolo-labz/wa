package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// The daemon can answer with up to 1 MiB. An answer above 64 KiB, the default
// token limit of bufio.Scanner, must reach the CLI and `wa mcp`.
func TestCall_AnswerOver64KiB(t *testing.T) {
	body := strings.Repeat("x", 300<<10)
	want := len(body) + len(`""`)
	fd := newFakeDaemon(t)
	fd.on("thread", func(json.RawMessage) (any, *rpcError) { return body, nil })

	raw, code, err := callAndClose(fd.path(), "thread", nil)
	if err != nil || code != 0 || len(raw) != want {
		t.Errorf("callAndClose = %d bytes, exit %d, err %v; want %d bytes", len(raw), code, err, want)
	}
	raw, rpcErr, err := socketCaller(fd.path())(t.Context(), "thread", nil)
	if err != nil || rpcErr != nil || len(raw) != want {
		t.Errorf("socketCaller = %d bytes, rpc error %v, err %v; want %d bytes", len(raw), rpcErr, err, want)
	}
}
