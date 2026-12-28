package whatsmeow

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
)

func TestSlowNodeWarnings(t *testing.T) {
	var out bytes.Buffer
	logger := NewSlogLogger(slog.New(slog.NewTextHandler(&out, nil))).Sub("Client")
	node := waBinary.Node{
		Tag:     "message",
		Attrs:   waBinary.Attrs{"id": "fixture-attribute"},
		Content: []byte("fixture-body"),
	}
	logger.Warnf("Node handling took %s for %s", 5005*time.Millisecond, &node)
	logger.Warnf("Node handling is taking long for %s (started %s ago)", node, 30*time.Second)
	logs := out.String()
	if strings.Contains(logs, "fixture-") || strings.Contains(logs, "<message") {
		t.Fatal("slow-node warning exposed XML, attributes or content")
	}
	for _, want := range []string{"Node handling took 5.005s for message", "Node handling is taking long for message (started 30s ago)"} {
		if !strings.Contains(logs, want) {
			t.Errorf("missing method or duration: want %q", want)
		}
	}
}
