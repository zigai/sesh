package clibase

import (
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/zigai/naja"
)

const (
	FlagChoicesAnnotation = "choices"
	FlagGroupAnnotation   = "group"
)

// SetFlagChoices only feeds help and shell completion; the command still validates the value.
func SetFlagChoices(cmd *cobra.Command, name string, choices ...string) {
	flags := cmd.Flags()
	if flags.Lookup(name) == nil && cmd.PersistentFlags().Lookup(name) != nil {
		flags = cmd.PersistentFlags()
	}

	_ = flags.SetAnnotation(name, FlagChoicesAnnotation, choices)
	naja.SetFlagChoices(cmd, name, choices...)
}

func FlagChoices(flag *pflag.Flag) []string {
	return flag.Annotations[FlagChoicesAnnotation]
}

// SetFlagGroup assigns flags to a named help section rendered under "<group> Flags:".
func SetFlagGroup(cmd *cobra.Command, group string, names ...string) {
	for _, name := range names {
		_ = cmd.Flags().SetAnnotation(name, FlagGroupAnnotation, []string{group})
		naja.SetFlagGroup(cmd.Flags().Lookup(name), group+" Flags")
	}
}

func FlagGroup(flag *pflag.Flag) string {
	if values := flag.Annotations[FlagGroupAnnotation]; len(values) > 0 {
		return values[0]
	}

	return ""
}
