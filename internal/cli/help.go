package cli

import (
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/zigai/naja"

	"github.com/zigai/sesh/internal/cli/clibase"
)

const metavarPath = "<path>"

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

func configureCommandHelp(root *cobra.Command) {
	applyFlagMetavars(root)
	naja.Apply(root)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		if err != nil && err.Error() == pflag.ErrHelp.Error() {
			return NewExitError(exitCodeUsage, clibase.ErrHelpShorthand)
		}

		return err
	})
}

func applyFlagMetavars(cmd *cobra.Command) {
	visit := func(flag *pflag.Flag) {
		if mv := flagMetavar(flag); mv != "" {
			naja.SetMetavar(flag, mv)
		}
	}
	cmd.Flags().VisitAll(visit)
	cmd.PersistentFlags().VisitAll(visit)

	for _, child := range cmd.Commands() {
		applyFlagMetavars(child)
	}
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
