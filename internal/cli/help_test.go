package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func TestHelpShowsFlagPlaceholderOnlyBesideFlagName(t *testing.T) {
	stdout, stderr, err := executeCommand(t, "pick", "--help")
	if err != nil || stderr != "" {
		t.Fatalf("pick help failed: %v, stderr %q", err, stderr)
	}

	for _, want := range []string{
		"--socket <path>",
		"--agent-state <path>",
		"--ui <choice>",
		"--config <path>",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("pick help lacks %q:\n%s", want, stdout)
		}
	}

	for line := range strings.SplitSeq(stdout, "\n") {
		flag, description, found := strings.Cut(strings.TrimSpace(line), "  ")
		if !found || !strings.HasPrefix(flag, "-") {
			continue
		}

		if strings.ContainsAny(description, "`\x01") || strings.Contains(description, "(<") {
			t.Fatalf("flag description repeats its placeholder: %q", line)
		}
	}
}

func TestCompletionFlagDescriptionsOmitPlaceholders(t *testing.T) {
	stdout, _, err := executeCommand(t, "__complete", "pick", "--so")
	if err != nil {
		t.Fatalf("complete pick flags: %v", err)
	}

	line, _, _ := strings.Cut(stdout, "\n")
	if line != "--socket\tSocket path of the tmux server [default: the current tmux server, "+
		"else tmux's default socket]" {
		t.Fatalf("socket completion = %q", line)
	}
}

func TestHelpFlagsKeepNonZeroDefaultsAndBooleanFlagsBare(t *testing.T) {
	stdout, _, err := executeCommand(t, "logs", "--help")
	if err != nil {
		t.Fatalf("logs help failed: %v", err)
	}

	lines := make(map[string]string)
	lastFlag := ""

	for line := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		flag, description, found := strings.Cut(trimmed, "  ")

		if found && strings.HasPrefix(flag, "-") {
			lastFlag = flag
			lines[flag] = strings.TrimSpace(description)

			continue
		}

		if lastFlag != "" && trimmed != "" && strings.HasPrefix(line, "          ") {
			lines[lastFlag] += " " + trimmed
		} else {
			lastFlag = ""
		}
	}

	for flag, want := range map[string]string{
		"-l, --level <choice>":      "Minimum log level [choices: trace, debug, info, warn, error]",
		"-n, --lines <count>":       "Most recent lines to display (0 for none, max 100000) [default: 50]",
		"-a, --all":                 "Display all historical log lines without limit",
		"-c, --component <name...>": "Include only matching components (repeatable or comma-separated)",
		"--field <key=value...>":    "Match structured field (key=value or key!=value, repeatable)",
		"-g, --grep <regex>":        "Match records against a regular expression",
		"-s, --since <time>": "Records at or after a duration (15m, 2h, 1d, 1w), " +
			"today, yesterday, or timestamp",
	} {
		if lines[flag] != want {
			t.Fatalf("logs help %q = %q, want %q", flag, lines[flag], want)
		}
	}

	for _, section := range []string{"\nFlags:\n", "\nFilter Flags:\n", "\nOutput Flags:\n"} {
		if !strings.Contains(stdout, section) {
			t.Fatalf("logs help missing section %q:\n%s", section, stdout)
		}
	}
}

func TestHelpGroupsWiringFlagsAcrossCommands(t *testing.T) {
	cases := []struct {
		args     []string
		contains []string
	}{
		{
			args: []string{"task", "new", "--help"},
			contains: []string{
				"\nFlags:\n",
				"\nContext Flags:\n",
				"\nEndpoint Flags:\n",
				"--client-width <cols>",
				"--client-height <rows>",
			},
		},
		{
			args: []string{"setup", "services", "--help"},
			contains: []string{
				"\nFlags:\n",
				"\nPath Flags:\n",
				"-f, --force",
				"--program <path>",
				"--tmux <path>",
			},
		},
		{
			args: []string{"pick", "--help"},
			contains: []string{
				"\nFlags:\n",
				"\nEndpoint Flags:\n",
			},
		},
		{
			args: []string{"snapshot", "restore", "--help"},
			contains: []string{
				"\nFlags:\n",
				"\nEndpoint Flags:\n",
				"-v, --verbose",
			},
		},
	}

	for _, tc := range cases {
		stdout, stderr, err := executeCommand(t, tc.args...)
		if err != nil || stderr != "" {
			t.Fatalf("%v failed: err=%v stderr=%q", tc.args, err, stderr)
		}

		for _, want := range tc.contains {
			if !strings.Contains(stdout, want) {
				t.Fatalf("%v help missing %q:\n%s", tc.args, want, stdout)
			}
		}
	}
}

func TestCommandAndFlagDescriptionsStartWithCapital(t *testing.T) {
	var lowercase []string

	var visit func(cmd *cobra.Command)

	visit = func(cmd *cobra.Command) {
		if startsLowercase(cmd.Short) {
			lowercase = append(lowercase, cmd.CommandPath()+": "+cmd.Short)
		}

		for _, flags := range []*pflag.FlagSet{cmd.LocalNonPersistentFlags(), cmd.PersistentFlags()} {
			flags.VisitAll(func(flag *pflag.Flag) {
				if startsLowercase(flag.Usage) {
					lowercase = append(lowercase, cmd.CommandPath()+" --"+flag.Name+": "+flag.Usage)
				}
			})
		}

		for _, child := range cmd.Commands() {
			visit(child)
		}
	}

	visit(newRootCommand())

	if len(lowercase) > 0 {
		t.Fatalf("descriptions start lowercase:\n%s", strings.Join(lowercase, "\n"))
	}
}

func startsLowercase(text string) bool {
	first, _ := utf8.DecodeRuneInString(text)

	return unicode.IsLower(first)
}

func TestFlagDescriptionsWriteDefaultsInOneForm(t *testing.T) {
	var inconsistent []string

	var visit func(cmd *cobra.Command)

	visit = func(cmd *cobra.Command) {
		for _, flags := range []*pflag.FlagSet{cmd.LocalNonPersistentFlags(), cmd.PersistentFlags()} {
			flags.VisitAll(func(flag *pflag.Flag) {
				if !defaultsUseOneForm(flag.Usage) {
					inconsistent = append(
						inconsistent,
						cmd.CommandPath()+" --"+flag.Name+": "+flag.Usage,
					)
				}
			})
		}

		for _, child := range cmd.Commands() {
			visit(child)
		}
	}

	visit(newRootCommand())

	if len(inconsistent) > 0 {
		t.Fatalf(
			"defaults must end the description as \"[default: X]\" and choices must use SetFlagChoices:\n%s",
			strings.Join(inconsistent, "\n"),
		)
	}
}

func defaultsUseOneForm(usage string) bool {
	lower := strings.ToLower(usage)
	if strings.Contains(lower, "(default") || strings.Contains(lower, "(empty") ||
		strings.Contains(lower, "[choices") {
		return false
	}

	before, after, found := strings.Cut(usage, "[default: ")

	return !found ||
		(!strings.Contains(before, "[default") && strings.HasSuffix(after, "]") && !strings.Contains(after, "[default"))
}

func TestHelpRendersLiteralDefaultsInDescriptionForm(t *testing.T) {
	for _, args := range [][]string{{"pick", "--help"}, {"logs", "--help"}, {"autosave", "final-save", "--help"}} {
		stdout, _, err := executeCommand(t, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}

		if strings.Contains(stdout, "(default") {
			t.Fatalf("%v renders a pflag-style default:\n%s", args, stdout)
		}
	}

	for args, want := range map[string]string{
		"pick":                "Picker layout [choices: auto, popup, inline, fullscreen] [default: auto]",
		"logs":                "[default: 50]",
		"autosave final-save": "[default: 20s]",
		"setup agents":        "Tracker operation [choices: enable, disable, status] [default: enable]",
	} {
		stdout, _, err := executeCommand(t, append(strings.Fields(args), "--help")...)
		normalized := strings.Join(strings.Fields(stdout), " ")

		if err != nil || !strings.Contains(normalized, want) {
			t.Fatalf("%s help lacks %q: %v\n%s", args, want, err, stdout)
		}
	}
}

func TestCompletionOffersFlagChoices(t *testing.T) {
	for _, test := range []struct {
		args []string
		want []string
	}{
		{
			args: []string{"__complete", "logs", "--level", ""},
			want: []string{"trace", "debug", "info", "warn", "error"},
		},
		{
			args: []string{"__complete", "logs", "--component", ""},
			want: []string{"agents", "cli", "daemon"},
		},
		{
			args: []string{"__complete", "pick", "--ui", ""},
			want: []string{"auto", "popup", "inline", "fullscreen"},
		},
	} {
		stdout, _, err := executeCommand(t, test.args...)
		if err != nil {
			t.Fatalf("%v: %v", test.args, err)
		}

		got := strings.Split(strings.TrimSpace(stdout), "\n")
		if len(got) < len(test.want) || !slices.Equal(got[:len(test.want)], test.want) {
			t.Fatalf("%v completions = %q, want %q", test.args, got, test.want)
		}
	}
}

func TestREADMECommandsMatchRootHelp(t *testing.T) {
	readmeBytes, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}

	stdout, stderr, err := executeCommand(t, "--help")
	if err != nil || stderr != "" {
		t.Fatalf("root --help failed: %v, stderr=%q", err, stderr)
	}

	want := extractAvailableCommandsBlock(t, stdout)
	got := extractAvailableCommandsBlock(t, string(readmeBytes))

	if !slices.Equal(got, want) {
		t.Fatalf("README commands block drifted from `sesh --help`:\ngot:  %v\nwant: %v", got, want)
	}
}

func extractAvailableCommandsBlock(t *testing.T, text string) []string {
	t.Helper()

	_, after, ok := strings.Cut(text, "Commands:\n")
	if !ok {
		t.Fatalf("missing Commands section in:\n%s", text)
	}

	block, _, ok := strings.Cut(after, "\nFlags:")
	if !ok {
		t.Fatalf("missing Flags section after Commands in:\n%s", text)
	}

	var lines []string

	for line := range strings.SplitSeq(block, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}

		if strings.HasPrefix(line, "   ") && len(lines) > 0 {
			lines[len(lines)-1] += " " + strings.Join(fields, " ")
			continue
		}

		lines = append(lines, strings.Join(fields, " "))
	}

	return lines
}
