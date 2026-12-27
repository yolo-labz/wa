package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestBusinessForLabels(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	calls := 0
	probe := func(context.Context) (bool, error) {
		calls++
		return true, nil
	}
	if businessForLabels(false, true, probe, log) || businessForLabels(true, false, probe, log) || calls != 0 {
		t.Fatal("unpaired or labels disabled: must not query the profile or enable labels")
	}
	if !businessForLabels(true, true, probe, log) || calls != 1 {
		t.Fatal("expected one successful business probe")
	}

	logs.Reset()
	unknown := func(context.Context) (bool, error) {
		return false, errors.New("missing jid in business profile")
	}
	if businessForLabels(true, true, unknown, log) {
		t.Fatal("indeterminate profile must not enable labels")
	}
	out := logs.String()
	if !strings.Contains(out, "business account unknown; labels disabled") || strings.Contains(out, "personal") || strings.Contains(out, "is_business=") {
		t.Fatalf("expected an unknown account, got %s", out)
	}
}
