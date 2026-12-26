package main

import (
	"bufio"
	"encoding/json"
	"strings"
	"testing"
)

// An answer above 64 KiB, the default token limit of bufio.Scanner, must reach
// the CLI and `wa mcp`.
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

func TestCall_AnswerOverLimitIsRefused(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.on("thread", func(json.RawMessage) (any, *rpcError) { return strings.Repeat("x", maxResponseBytes), nil })
	raw, code, err := callAndClose(fd.path(), "thread", nil)
	if err == nil || code == 0 || !strings.Contains(err.Error(), "limit") {
		t.Errorf("callAndClose = %d bytes, exit %d, err %v; want a size error", len(raw), code, err)
	}
}

func TestReadFrame_LimitIsExact(t *testing.T) {
	for size, fits := range map[int]bool{maxResponseBytes: true, maxResponseBytes + 1: false} {
		in := strings.Repeat("x", size-1) + "\n"
		frame, err := readFrame(bufio.NewReader(strings.NewReader(in)))
		if (err == nil) != fits || (fits && string(frame) != in) {
			t.Errorf("a frame of %d bytes: got %d bytes, err %v; fits = %v", size, len(frame), err, fits)
		}
	}
}
