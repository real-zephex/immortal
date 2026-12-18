package utils

import (
	"strings"
	"testing"
)

func TestExecuteBashHasNoTerminal(t *testing.T) {
	result, err := ExecuteTool("bash_tool", map[string]any{
		"command": `if (exec 3</dev/tty) 2>/dev/null; then echo HAS_TTY; else echo NO_TTY; fi; if [ -t 0 ]; then echo STDIN_TTY; else echo STDIN_NOT_TTY; fi`,
		"reason":  "verify bash tool is non-interactive",
	})
	if err != nil {
		t.Fatalf("bash tool failed: %v", err)
	}
	if !strings.Contains(result, "NO_TTY") || strings.Contains(result, "HAS_TTY") {
		t.Fatalf("expected no controlling terminal, got: %q", result)
	}
	if !strings.Contains(result, "STDIN_NOT_TTY") || strings.Contains(result, "STDIN_TTY") {
		t.Fatalf("expected non-tty stdin, got: %q", result)
	}
}

func TestExecuteBashDrainsLargeStderrWithoutDeadlock(t *testing.T) {
	result, err := ExecuteTool("bash_tool", map[string]any{
		"command": `echo done; head -c 200000 /dev/zero | tr '\0' 'e' >&2`,
		"reason":  "verify stdout and stderr are drained concurrently",
	})
	if err != nil {
		t.Fatalf("bash tool failed: %v", err)
	}
	if !strings.Contains(result, "done") {
		t.Fatalf("expected stdout to be captured, got prefix: %.40q", result)
	}
}
