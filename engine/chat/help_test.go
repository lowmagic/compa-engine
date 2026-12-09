package chat

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/lowmagic/compa-engine/engine/enginetest"
)

func TestHelpCommand(t *testing.T) {
	s := session(t, "case.json")
	h := start(t, s, Options{NoOpen: true})
	callsBefore := len(h.m.records)

	// Partial /he + Enter executes the argument-free /help command immediately.
	h.say("/he")
	out := h.out()
	for _, want := range []string{
		"› /help",
		"compa — workflow & commands",
		"read-only triage and evidence companion—it does not diagnose or change systems",
		"you steer the direction and draw conclusions",
		"Triage & steer",
		"/ledger",
		"compa in",
		"Inspect & verify",
		"/evidence [eN[:lines]]",
		"/check [aN]",
		"ctrl+o",
		"Draft & share",
		"/draft <mode> [steering]",
		"customer-update",
		"/copy [aN]",
		"/turns",
		"Session & models",
		"/model [name] [effort]",
		"fixture-model, other-model",
		"/compact",
		"/debug",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("/help output missing %q:\n%s", want, out)
		}
	}
	// chatConfig configures no reviewer profile, so /review is omitted.
	if strings.Contains(out, "/review") {
		t.Errorf("/help listed /review with no reviewer profile configured:\n%s", out)
	}
	if len(h.m.records) != callsBefore {
		t.Errorf("/help made %d model calls, want 0", len(h.m.records)-callsBefore)
	}
}

func TestHelpIncludesReviewerAndRunsDuringTurn(t *testing.T) {
	cfg := strings.Replace(
		chatConfig(t, "slow.json"),
		"    ledger: {model: fixture-model, effort: high}\n",
		"    ledger: {model: fixture-model, effort: high}\n    reviewer: {model: other-model, effort: medium}\n",
		1,
	)
	s, err := enginetest.EngineWith(t, cfg).StartSession(t.Context(), "00000001", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})

	h := start(t, s, Options{NoOpen: true})
	h.typed("go slowly")
	h.press("enter")
	h.until("turn started", func() bool { return h.m.turn != nil })

	// /help does not wait for the running turn.
	h.typed("/help")
	h.press("enter")
	if got := h.m.input.Value(); got != "" {
		t.Fatalf("/help was refused while turn ran; input = %q", got)
	}
	h.until("help printed", func() bool { return strings.Contains(h.out(), "/review [--ranked] [aN|iN]") })

	h.press("ctrl+c")
	h.settle()
}

func TestHelpLinesFitWidth(t *testing.T) {
	for _, width := range []int{44, 68, 100} {
		lines := helpLines(width, []string{"internal", "update", "kcs"}, []string{"standard", "flash-3-7", "sonnet", "qwen", "nemotron"}, true)
		for i, line := range lines {
			if got := ansi.StringWidth(line); got > width {
				t.Errorf("width %d line %d (%d cols > %d): %q", width, i, got, width, ansi.Strip(line))
			}
		}
	}
}
