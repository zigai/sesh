package doctor

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	errUnknownCommand = errors.New("unknown command")
	errUnknownFlag    = errors.New("unknown flag")
)

func commandLineValidator(root *cobra.Command) func(args []string) error {
	return func(args []string) error {
		target, rest, err := root.Find(args)
		if err != nil {
			return fmt.Errorf("%w", err)
		}

		positionals, flagErr := commandPositionals(target, rest)

		if target.HasAvailableSubCommands() && len(positionals) > 0 {
			return fmt.Errorf(
				"%w %q for %q",
				errUnknownCommand,
				positionals[0],
				target.CommandPath(),
			)
		}

		if !target.Runnable() {
			return fmt.Errorf("%w: %q needs a subcommand", errUnknownCommand, target.CommandPath())
		}

		if flagErr != nil {
			return flagErr
		}

		return target.ValidateArgs(positionals)
	}
}

func commandPositionals(target *cobra.Command, args []string) ([]string, error) {
	var (
		positionals []string
		flagErr     error
	)

	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" {
			return append(positionals, args[index+1:]...), flagErr
		}

		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)

			continue
		}

		if body, long := strings.CutPrefix(arg, "--"); long {
			consumesNext, err := parseLongFlag(target, body)
			if err != nil && flagErr == nil {
				flagErr = err
			}

			if consumesNext {
				index++
			}

			continue
		}

		consumesNext, err := parseShortFlags(target, arg)
		if err != nil && flagErr == nil {
			flagErr = err
		}

		if consumesNext {
			index++
		}
	}

	return positionals, flagErr
}

// parseLongFlag reports whether the flag takes the next argument as its value.
func parseLongFlag(target *cobra.Command, body string) (bool, error) {
	name, _, inline := strings.Cut(body, "=")

	flag := lookupFlag(target, name, true)
	if flag == nil {
		return false, fmt.Errorf("%w: --%s", errUnknownFlag, name)
	}

	return !inline && flag.NoOptDefVal == "", nil
}

// parseShortFlags walks a short flag cluster the way pflag does: a flag with a value takes the rest
// of the token, or the next token when nothing follows.
func parseShortFlags(target *cobra.Command, arg string) (bool, error) {
	shorthands := strings.TrimPrefix(arg, "-")

	for len(shorthands) > 0 {
		flag := lookupFlag(target, shorthands[:1], false)
		if flag == nil {
			return false, fmt.Errorf("%w: %s", errUnknownFlag, arg)
		}

		switch {
		case len(shorthands) > 2 && shorthands[1] == '=':
			return false, nil
		case flag.NoOptDefVal != "":
			shorthands = shorthands[1:]
		case len(shorthands) > 1:
			return false, nil
		default:
			return true, nil
		}
	}

	return false, nil
}

func lookupFlag(target *cobra.Command, name string, long bool) *pflag.Flag {
	if name == "help" || (!long && name == "h") {
		return &pflag.Flag{Name: "help", NoOptDefVal: "true"}
	}

	for _, set := range []*pflag.FlagSet{target.Flags(), target.InheritedFlags()} {
		if long {
			if flag := set.Lookup(name); flag != nil {
				return flag
			}

			continue
		}

		if len(name) == 1 {
			if flag := set.ShorthandLookup(name); flag != nil {
				return flag
			}
		}
	}

	return nil
}
