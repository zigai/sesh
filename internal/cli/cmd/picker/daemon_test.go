//go:build linux || darwin

package picker

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/config"
)

func TestPickerDaemonSurvivesPanickingHandler(t *testing.T) {
	var logs bytes.Buffer

	ctx := zerolog.New(&logs).WithContext(t.Context())
	daemon := &pickerDaemon{}

	daemon.goRecovered(ctx, "handle_picker_conn", func() {
		panic("token=private-payload")
	})
	daemon.wg.Wait()

	daemon.goRecovered(ctx, "handle_picker_conn", func() {
		divisor := 0

		_ = 1 / divisor
	})
	daemon.wg.Wait()

	served := false

	daemon.goRecovered(ctx, "handle_picker_conn", func() { served = true })
	daemon.wg.Wait()

	if !served {
		t.Fatal("daemon stopped running connection handlers after a panic")
	}

	if strings.Contains(logs.String(), "private-payload") {
		t.Fatalf("panic records leaked the panic payload: %s", logs.String())
	}

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("records = %s, want one per panic", logs.String())
	}

	records := make([]map[string]any, len(lines))
	for i, line := range lines {
		if err := json.Unmarshal([]byte(line), &records[i]); err != nil {
			t.Fatalf("record %q: %v", line, err)
		}

		stack, _ := records[i]["stack"].(string)
		if records[i]["reason"] != "panic" || records[i]["panic_type"] == nil ||
			!strings.Contains(stack, "TestPickerDaemonSurvivesPanickingHandler") {
			t.Errorf("panic record = %s", line)
		}
	}

	if records[0]["panic_type"] != "string" || records[0]["panic"] != nil {
		t.Errorf("string panic record = %v, want its type without its value", records[0])
	}

	if records[1]["panic"] != "runtime error: integer divide by zero" {
		t.Errorf("runtime panic record = %v, want the runtime error message", records[1])
	}
}

func TestSubscribeAgentsNoDeadlockOnConcurrentBroadcast(t *testing.T) {
	cfg := config.DefaultConfig()
	cache := newDaemonCache(app.Workspace{Config: cfg}, "", true, nil)
	cache.setAgentsWithRev(1, []agents.AgentSession{{SessionID: "s1"}})

	cache.agentsMu.Lock()

	done := make(chan struct{})

	go func() {
		defer close(done)

		_, unsubscribe := cache.subscribeAgents()
		defer unsubscribe()
	}()

	for {
		cache.agentSubMu.Lock()
		n := len(cache.agentSubs)
		cache.agentSubMu.Unlock()

		if n == 1 {
			break
		}
	}

	cache.broadcastAgents(agentWatchEvent{revision: 2})
	cache.agentsMu.Unlock()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("subscribeAgents blocked with a full channel")
	}
}
