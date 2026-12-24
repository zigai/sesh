//go:build linux || darwin

package picker

import (
	"bytes"
	"context"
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

func TestResolveRemoteUsesMatchingConfigSnapshot(t *testing.T) {
	cfgV2 := config.DefaultConfig()
	cfgV3 := config.DefaultConfig()
	cfgV2.Remote.Connections = []config.RemoteConnectionConfig{{ID: "v2", Host: "h2"}}
	cfgV3.Remote.Connections = []config.RemoteConnectionConfig{{ID: "v3", Host: "h3"}}

	cache := newDaemonCache(app.Workspace{Config: cfgV2}, "", true, nil)
	built := make([]string, 0, 2)
	daemon := &pickerDaemon{
		cache: cache,
		remoteFactory: func(_ context.Context, cfg *config.Config, _ string) (RemoteServices, error) {
			if len(cfg.Remote.Connections) > 0 {
				built = append(built, cfg.Remote.Connections[0].ID)
			}

			return RemoteServices{}, nil
		},
	}

	cache.cfgMu.Lock()
	cache.cfg = cfgV3
	cache.cfgGen = 2
	cache.cfgMu.Unlock()

	if _, err := daemon.resolveRemote(t.Context()); err != nil {
		t.Fatalf("resolveRemote(1): %v", err)
	}

	if _, err := daemon.resolveRemote(t.Context()); err != nil {
		t.Fatalf("resolveRemote(2): %v", err)
	}

	if len(built) != 1 || built[0] != "v3" {
		t.Fatalf("resolveRemote built %v, want [v3]", built)
	}
}
