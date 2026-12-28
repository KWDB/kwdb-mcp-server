package tools

import (
	"testing"

	mcpserver "github.com/mark3labs/mcp-go/server"
)

func TestToolsAdvertiseAccurateAnnotations(t *testing.T) {
	s := mcpserver.NewMCPServer("test", "1.0", mcpserver.WithToolCapabilities(false))
	RegisterToolsWithConfig(s, Config{})

	type expected struct {
		readOnly    bool
		destructive bool
		idempotent  bool
		openWorld   bool
	}
	want := map[string]expected{
		"read-query":     {readOnly: false, destructive: true, idempotent: false, openWorld: true},
		"write-query":    {readOnly: false, destructive: true, idempotent: false, openWorld: true},
		"query-metrics":  {readOnly: true, destructive: false, idempotent: true, openWorld: true},
		"query-slow-sql": {readOnly: true, destructive: false, idempotent: true, openWorld: true},
	}

	tools := s.ListTools()
	for name, wantAnnotations := range want {
		serverTool, ok := tools[name]
		if !ok {
			t.Fatalf("tool %q is not registered", name)
		}
		got := serverTool.Tool.Annotations
		values := map[string]*bool{
			"readOnlyHint":    got.ReadOnlyHint,
			"destructiveHint": got.DestructiveHint,
			"idempotentHint":  got.IdempotentHint,
			"openWorldHint":   got.OpenWorldHint,
		}
		wants := map[string]bool{
			"readOnlyHint":    wantAnnotations.readOnly,
			"destructiveHint": wantAnnotations.destructive,
			"idempotentHint":  wantAnnotations.idempotent,
			"openWorldHint":   wantAnnotations.openWorld,
		}
		for field, wantValue := range wants {
			value := values[field]
			if value == nil {
				t.Errorf("tool %q %s is nil, want %v", name, field, wantValue)
				continue
			}
			if *value != wantValue {
				t.Errorf("tool %q %s = %v, want %v", name, field, *value, wantValue)
			}
		}
	}
}
