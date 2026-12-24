package cli

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/zigai/sesh/internal/cli/clibase"
)

const (
	metavarMarker = "\x01"
	metavarPath   = "<path>"
)

var flagMetavars = map[string]string{
	"config":            metavarPath,
	"socket":            metavarPath,
	"repository":        metavarPath,
	"history":           metavarPath,
	"lease-root":        metavarPath,
	"status-file":       metavarPath,
	"state":             metavarPath,
	"dir":               metavarPath,
	"tmux-config":       metavarPath,
	"file":              metavarPath,
	"output":            metavarPath,
	"path":              metavarPath,
	"origin-socket":     metavarPath,
	"agent-state":       metavarPath,
	"program":           metavarPath,
	"tmux":              metavarPath,
	"target-binary":     metavarPath,
	"ipc-socket":        metavarPath,
	"client-width":      "<cols>",
	"client-height":     "<rows>",
	"generation":        "<id>",
	"operation":         "<id>",
	"target-pane":       "<id>",
	"current-pane":      "<id>",
	"pane":              "<id>",
	"max-bytes":         "<bytes>",
	"max-generations":   "<count>",
	"max-count":         "<count>",
	"limit":             "<count>",
	"lines":             "<count>",
	"retention-days":    "<days>",
	"component":         "<name...>",
	"exclude-component": "<name...>",
	"field":             "<key=value...>",
	"since":             "<time>",
	"until":             "<time>",
	"grep":              "<regex>",
}

type defaultlessValue struct {
	pflag.Value
}

type flagGroup struct {
	name  string
	flags []*pflag.Flag
}

func configureCommandHelp(root *cobra.Command) {
	root.SetUsageFunc(writeCommandUsage)
	addHelpFlags(root)
}

func configureCompletionHelp(root *cobra.Command) {
	completion, _, err := root.Find([]string{"completion"})
	if err != nil || completion == root {
		return
	}

	for _, shell := range completion.Commands() {
		if flag := shell.Flags().Lookup("no-descriptions"); flag != nil {
			flag.Usage = "Disable completion descriptions"
		}
	}
}

func addHelpFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("help", false, "Show help for this command")

	for _, child := range cmd.Commands() {
		addHelpFlags(child)
	}
}

func writeCommandUsage(cmd *cobra.Command) error {
	var out strings.Builder

	writeUsageHeader(&out, cmd)
	writeUsageCommands(&out, cmd)
	writeUsageFlags(&out, cmd)
	writeUsageHelpTopics(&out, cmd)

	if cmd.HasAvailableSubCommands() {
		fmt.Fprintf(
			&out,
			"\n\nUse \"%s [command] --help\" for more information about a command.",
			cmd.CommandPath(),
		)
	}

	out.WriteString("\n")

	_, err := io.WriteString(cmd.OutOrStderr(), out.String())

	return err
}

func writeUsageHeader(out *strings.Builder, cmd *cobra.Command) {
	out.WriteString("Usage:")

	if cmd.Runnable() {
		out.WriteString("\n  ")
		out.WriteString(cmd.UseLine())
	}

	if cmd.HasAvailableSubCommands() {
		fmt.Fprintf(out, "\n  %s [command]", cmd.CommandPath())
	}

	if cmd.HasExample() {
		out.WriteString("\n\nExamples:\n")
		out.WriteString(cmd.Example)
	}
}

func writeUsageCommands(out *strings.Builder, cmd *cobra.Command) {
	if !cmd.HasAvailableSubCommands() {
		return
	}

	out.WriteString("\n\nAvailable Commands:")

	for _, child := range cmd.Commands() {
		if child.IsAvailableCommand() || child.Name() == "help" {
			fmt.Fprintf(out, "\n  %-*s %s", child.NamePadding(), child.Name(), child.Short)
		}
	}
}

func writeUsageFlags(out *strings.Builder, cmd *cobra.Command) {
	if cmd.HasAvailableLocalFlags() {
		writeLocalFlagUsages(out, cmd)
	}

	if cmd.HasAvailableInheritedFlags() {
		out.WriteString("\n\nGlobal Flags:\n")
		out.WriteString(strings.TrimRight(flagUsages(cmd.InheritedFlags()), " \t\n"))
	}
}

func writeLocalFlagUsages(out *strings.Builder, cmd *cobra.Command) {
	local := cmd.LocalFlags()
	local.SortFlags = cmd.Flags().SortFlags

	groups := collectFlagGroups(local)
	if len(groups) == 0 {
		return
	}

	if len(groups) == 1 && groups[0].name == "" {
		out.WriteString("\n\nFlags:\n")
		out.WriteString(strings.TrimRight(flagUsages(local), " \t\n"))

		return
	}

	rendered := pflag.NewFlagSet(local.Name(), pflag.ContinueOnError)
	rendered.SortFlags = false

	var inline []string

	for _, group := range groups {
		for _, flag := range group.flags {
			rendered.AddFlag(prepareDisplayFlag(flag, &inline))
		}
	}

	entries := splitFlagUsageEntries(renderFlagSet(rendered, inline))

	offset := 0

	for _, group := range groups {
		heading := "Flags:"
		if group.name != "" {
			heading = group.name + " Flags:"
		}

		end := min(offset+len(group.flags), len(entries))
		if offset >= end {
			continue
		}

		out.WriteString("\n\n")
		out.WriteString(heading)
		out.WriteString("\n")
		out.WriteString(strings.Join(entries[offset:end], "\n"))

		offset = end
	}
}

func collectFlagGroups(flags *pflag.FlagSet) []flagGroup {
	var (
		groups []flagGroup
		index  = make(map[string]int)
	)

	flags.VisitAll(func(flag *pflag.Flag) {
		if flag.Hidden {
			return
		}

		name := clibase.FlagGroup(flag)

		pos, ok := index[name]
		if !ok {
			pos = len(groups)
			index[name] = pos
			groups = append(groups, flagGroup{name: name, flags: nil})
		}

		groups[pos].flags = append(groups[pos].flags, flag)
	})

	if pos, ok := index[""]; ok && pos > 0 {
		ungrouped := groups[pos]
		copy(groups[1:pos+1], groups[0:pos])
		groups[0] = ungrouped
	}

	return groups
}

func splitFlagUsageEntries(usages string) []string {
	trimmed := strings.TrimRight(usages, " \t\n")
	if trimmed == "" {
		return nil
	}

	var entries []string

	for line := range strings.SplitSeq(trimmed, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " "), "-") || len(entries) == 0 {
			entries = append(entries, line)

			continue
		}

		entries[len(entries)-1] += "\n" + line
	}

	return entries
}

func writeUsageHelpTopics(out *strings.Builder, cmd *cobra.Command) {
	if !cmd.HasHelpSubCommands() {
		return
	}

	out.WriteString("\n\nAdditional help topics:")

	for _, child := range cmd.Commands() {
		if child.IsAdditionalHelpTopicCommand() {
			fmt.Fprintf(
				out,
				"\n  %-*s %s",
				child.CommandPathPadding(),
				child.CommandPath(),
				child.Short,
			)
		}
	}
}

func flagUsages(flags *pflag.FlagSet) string {
	rendered := pflag.NewFlagSet(flags.Name(), pflag.ContinueOnError)
	rendered.SortFlags = flags.SortFlags

	var inline []string

	flags.VisitAll(func(flag *pflag.Flag) {
		rendered.AddFlag(prepareDisplayFlag(flag, &inline))
	})

	return renderFlagSet(rendered, inline)
}

func prepareDisplayFlag(flag *pflag.Flag, inline *[]string) *pflag.Flag {
	display := *flag
	// Hiding the concrete value type keeps pflag from appending a default of its own.
	display.Value = defaultlessValue{Value: flag.Value}
	display.DefValue = ""

	if choices := clibase.FlagChoices(flag); len(choices) > 0 {
		display.Usage += " [choices: " + strings.Join(choices, ", ") + "]"
	}

	if value, ok := flagDefault(flag); ok {
		display.Usage += " [default: " + value + "]"
	}

	// pflag also keeps a back-quoted placeholder in the description; the marked copy is removed.
	if metavar := flagMetavar(flag); metavar != "" {
		display.Usage = "`" + metavar + "`" + metavarMarker + display.Usage
		*inline = append(*inline, metavar+metavarMarker)
	}

	return &display
}

func renderFlagSet(rendered *pflag.FlagSet, inline []string) string {
	usages := rendered.FlagUsages()
	for _, duplicate := range inline {
		usages = strings.ReplaceAll(usages, duplicate, "")
	}

	return usages
}

func flagDefault(flag *pflag.Flag) (string, bool) {
	var zero []string

	switch kind := flag.Value.Type(); {
	case kind == "bool" || kind == "boolfunc":
		zero = []string{"false", ""}
	case kind == "duration":
		zero = []string{"0", "0s", ""}
	case strings.HasPrefix(kind, "int") || strings.HasPrefix(kind, "uint") ||
		strings.HasPrefix(kind, "float") || kind == "count":
		zero = []string{"0", ""}
	case strings.HasSuffix(kind, "Slice") || strings.HasSuffix(kind, "Array"):
		zero = []string{"[]", ""}
	default:
		zero = []string{""}
	}

	if slices.Contains(zero, flag.DefValue) {
		return "", false
	}

	return flag.DefValue, true
}

func flagMetavar(flag *pflag.Flag) string {
	if flag.Value.Type() == "bool" || flag.Value.Type() == "boolfunc" {
		return ""
	}

	if len(clibase.FlagChoices(flag)) > 0 {
		return "<choice>"
	}

	if flag.Name == "session" || flag.Name == "client" {
		if flag.Value.Type() == "stringSlice" {
			return "<id...>"
		}

		return "<name>"
	}

	if metavar, ok := flagMetavars[flag.Name]; ok {
		return metavar
	}

	switch flag.Value.Type() {
	case "duration":
		return "<duration>"
	case "int", "int64", "uint", "uint64":
		return "<number>"
	case "stringSlice", "stringArray":
		return "<string...>"
	default:
		return "<string>"
	}
}
