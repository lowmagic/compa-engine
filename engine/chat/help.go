package chat

import (
	"sort"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/lowmagic/compa-engine/engine/text"
)

type helpEntry struct {
	cmd, desc string
}

type helpSection struct {
	title   string
	entries []helpEntry
}

// printHelp prints a compact, workflow-ordered guide to compa and its chat
// commands and keys into the terminal's scrollback. It calls no model and may
// run while a turn is streaming.
func (m *model) printHelp() {
	m.print(helpLines(m.cols(), m.draftModeNames(), m.modelNames(), m.s.ReviewerModel() != "")...)
}

func (m *model) draftModeNames() []string {
	ins := m.s.Intentions()
	out := make([]string, 0, len(ins))
	for _, in := range ins {
		out = append(out, text.Safe(in.ID))
	}
	return out
}

func (m *model) modelNames() []string {
	models := m.s.CompanionModels()
	out := make([]string, 0, len(models))
	for name := range models {
		out = append(out, text.Safe(name))
	}
	sort.Strings(out)
	return out
}

func helpLines(width int, draftModes, models []string, hasReviewer bool) []string {
	const title = "compa — workflow & commands"
	head := h1W.Render(title)
	ruleW := ansi.StringWidth(head)
	if width > 0 {
		ruleW = min(ruleW, width)
	}
	lines := []string{
		"",
		head,
		faintW.Render(strings.Repeat("─", max(ruleW, 3))),
	}

	preamble := "compa is a read-only triage and evidence companion—it does not diagnose or change systems. " +
		"It inspects case comments and artifacts, cites every observation (" + codeW.Render("[e12:41-58]") + "), " +
		"offers leads and checks to test, and drafts comments for review; you steer the direction and draw conclusions."
	lines = append(lines, wrapHelpText(preamble, width, "", "")...)

	modesText := "none configured"
	if len(draftModes) > 0 {
		modesText = strings.Join(draftModes, ", ")
	}
	modelsText := "configured models"
	if len(models) > 0 {
		shown := models
		suffix := ""
		if len(shown) > 4 {
			shown = shown[:4]
			suffix = ", …"
		}
		modelsText = strings.Join(shown, ", ") + suffix
	}

	inspect := []helpEntry{
		{
			cmd:  helpCmd("/evidence", "[eN[:lines]]"),
			desc: "browse evidence, comments, turns, checks (" + codeW.Render("n") + "/" + codeW.Render("p") + " step cites; " + codeW.Render("v") + "+" + codeW.Render("enter") + " mark lines)",
		},
		{
			cmd:  helpCmd("/check", "[aN]"),
			desc: "judge flagged spans/claims (" + codeW.Render("y") + " supported, " + codeW.Render("x") + " wrong → model reads next turn)",
		},
	}
	if hasReviewer {
		inspect = append(inspect, helpEntry{
			cmd:  helpCmd("/review", "[--ranked] [aN|iN]"),
			desc: "adversarial 2nd opinion (" + codeW.Render("--ranked") + " adds uncited evidence; " + codeW.Render("r") + " after a draft)",
		})
	}
	inspect = append(inspect, helpEntry{
		cmd:  codeW.Render("ctrl+o"),
		desc: "expand the last turn's full tool calls and results",
	})

	sections := []helpSection{
		{
			title: "Triage & steer",
			entries: []helpEntry{
				{
					cmd:  faintW.Render("<question> or ") + optionW.Render("A, B, …"),
					desc: "ask in plain language, or run a lettered Next step (" + codeW.Render("alt+enter") + " newline)",
				},
				{
					cmd:  codeW.Render("/ledger"),
					desc: "open asks, pending commitments, and comment-by-comment history",
				},
				{
					cmd:  codeW.Render("!"),
					desc: "open your shell in the case folder (" + codeW.Render("exit") + " returns); pipe output back with " + codeW.Render(`compa in "question?" [-t tag]`),
				},
			},
		},
		{
			title:   "Inspect & verify",
			entries: inspect,
		},
		{
			title: "Draft & share",
			entries: []helpEntry{
				{
					cmd:  helpCmd("/draft", "<mode> [steering]"),
					desc: "draft comment (" + modesText + "); citations checked then stripped",
				},
				{
					cmd:  helpCmd("/copy", "[aN]") + faintW.Render(" / ") + codeW.Render("ctrl+y"),
					desc: "copy last answer or draft as Markdown to clipboard (OSC 52 over SSH)",
				},
				{
					cmd:  codeW.Render("/turns"),
					desc: "read, mouse-select (" + codeW.Render("w") + "), or copy earlier turns and raw editor steps (" + codeW.Render("o") + ")",
				},
			},
		},
		{
			title: "Session & models",
			entries: []helpEntry{
				{
					cmd:  helpCmd("/model", "[name] [effort]"),
					desc: "show or switch session model (" + modelsText + ")",
				},
				{
					cmd:  codeW.Render("/compact"),
					desc: "write a handoff and continue in a fresh linked conversation",
				},
				{
					cmd:  helpCmd("/debug", "[on|off|usage|…]"),
					desc: "inline call timings/cache, token & cost totals, experts, ranked evidence",
				},
				{
					cmd:  codeW.Render("/help") + faintW.Render(" · ") + codeW.Render("ctrl+c"),
					desc: "show this guide · stop running turn (twice, or once when idle, to quit)",
				},
			},
		},
	}

	const colWidth = 30
	for _, sec := range sections {
		lines = append(lines, "", headingW.Render(sec.title))
		for _, e := range sec.entries {
			lines = append(lines, formatHelpEntry(e, width, colWidth)...)
		}
	}
	return lines
}

func helpCmd(name, args string) string {
	if args == "" {
		return codeW.Render(name)
	}
	return codeW.Render(name) + " " + faintW.Render(args)
}

func formatHelpEntry(e helpEntry, width, colWidth int) []string {
	cmdW := ansi.StringWidth(e.cmd)
	if width > 0 && width < colWidth+20 {
		out := []string{"  " + e.cmd}
		out = append(out, wrapHelpText(e.desc, width, "    ", "    ")...)
		return out
	}
	pad := max(colWidth-2-cmdW, 2)
	first := "  " + e.cmd + strings.Repeat(" ", pad)
	hang := strings.Repeat(" ", ansi.StringWidth(first))
	return wrapHelpText(e.desc, width, first, hang)
}

func wrapHelpText(s string, width int, first, rest string) []string {
	room := width - ansi.StringWidth(first)
	if width <= 0 || room < minRoom {
		return []string{first + s}
	}
	rows := strings.Split(ansi.Wrap(s, room, ""), "\n")
	for i := range rows {
		if i == 0 {
			rows[i] = first + rows[i]
			continue
		}
		rows[i] = rest + rows[i]
	}
	return rows
}
