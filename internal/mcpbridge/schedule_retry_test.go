package mcpbridge

import (
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"
)

func TestKeyedScheduleRetryAfterDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fc := &fakeCaller{result: json.RawMessage(`{"schedule":{"id":"s1","state":"pending"}}`)}
		cs := session(t, fc, Config{Scope: ScopeAdmin, SendMode: SendModeDirect})
		args := map[string]any{
			"to": keyedCalls["wa_schedule_message"].args["to"], "body": "fixture",
			"send_at": time.Now().Add(time.Minute).Format(time.RFC3339), "idempotency_key": "meeting-1",
		}
		first, _ := callTool(t, cs, "wa_schedule_message", args)
		if first.IsError || fc.last(t).params["idempotencyKey"] != "meeting-1" {
			t.Fatal("initial keyed schedule was not accepted")
		}
		// The caller lost that answer. The same key is still within the 24 h replay window.
		<-time.After(2 * time.Minute)
		again, _ := callTool(t, cs, "wa_schedule_message", args)
		fc.mu.Lock()
		calls := len(fc.calls)
		fc.mu.Unlock()
		if again.IsError || calls != 2 || resultText(again) != resultText(first) {
			t.Errorf("daemon calls=%d, want two lookups and the same receipt; retry: %s", calls, resultText(again))
		}
	})
}
