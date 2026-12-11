package capture

import (
	"context"
	"slices"
	"strings"

	"github.com/rs/zerolog"
	"github.com/samber/oops"

	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/snapshot/model"
)

type optionLister interface {
	ListWith(ctx context.Context, opts gotmux.ListOptionOptions) ([]gotmux.OptionEntry, error)
}

func options(ctx context.Context, scope string, source optionLister) ([]model.Option, error) {
	inherited := scope == "server" || scope == "global-session" || scope == "global-window"

	entries, err := source.ListWith(
		ctx,
		gotmux.ListOptionOptions{Inherited: inherited, Hooks: true},
	)
	if err != nil {
		return nil, oops.In("snapshot.capture").
			With("operation", "observe_scoped_options").
			Wrapf(err, "observe scoped options")
	}

	return convertOptionEntries(scope, entries), nil
}

func convertOptionEntries(scope string, entries []gotmux.OptionEntry) []model.Option {
	result := make([]model.Option, 0, len(entries))
	for _, entry := range entries {
		if scope == "server" && (strings.HasPrefix(entry.Name, "@sesh_origin_") ||
			strings.HasPrefix(entry.Name, "@sesh_popup_")) {
			continue
		}

		value, present := entry.Value.Get()
		result = append(
			result,
			model.Option{
				Scope:     scope,
				Name:      model.Bytes(entry.Name),
				Value:     model.Bytes(value),
				Present:   present,
				Inherited: entry.Inherited,
			},
		)
	}

	return result
}

func environment(
	ctx context.Context,
	scope gotmux.EnvironmentScope,
) ([]model.Variable, []string, error) {
	visible, err := scope.ListWith(ctx, gotmux.ListEnvironmentOptions{Hidden: false})
	if err != nil {
		return nil, nil, oops.In("snapshot.capture").
			With("operation", "enumerate_environment").
			Wrapf(err, "enumerate environment")
	}

	hidden, err := scope.ListWith(ctx, gotmux.ListEnvironmentOptions{Hidden: true})
	if err != nil {
		return nil, nil, oops.In("snapshot.capture").
			With("operation", "enumerate_environment").
			Wrapf(err, "enumerate environment")
	}

	return mergeEnvironmentEntries(visible, hidden)
}

func mergeEnvironmentEntries(
	visible []gotmux.EnvironmentEntry,
	hiddenEntries []gotmux.EnvironmentEntry,
) ([]model.Variable, []string, error) {
	var (
		result  []model.Variable
		skipped []string
	)

	seen := make(map[string]bool, len(visible)+len(hiddenEntries))

	for _, batch := range []struct {
		entries []gotmux.EnvironmentEntry
		hidden  bool
	}{
		{entries: visible, hidden: false},
		{entries: hiddenEntries, hidden: true},
	} {
		for _, entry := range batch.entries {
			// tmux lists names such as exported bash functions (BASH_FUNC_name%%) that restore cannot set again.
			if !shellName(entry.Name) {
				skipped = append(skipped, entry.Name)

				continue
			}

			if seen[entry.Name] {
				if batch.hidden {
					continue
				}

				return nil, nil, environmentUnsupported("ambiguous_enumeration")
			}

			variable, err := environmentEntry(entry, batch.hidden)
			if err != nil {
				return nil, nil, err
			}

			seen[entry.Name] = true

			result = append(result, variable)
		}
	}

	slices.SortFunc(
		result,
		func(a, b model.Variable) int { return strings.Compare(string(a.Name), string(b.Name)) },
	)

	return result, skipped, nil
}

func environmentUnsupported(reason string) error {
	return oops.In("snapshot.capture").
		Code("capture_unsupported").
		With("operation", "observe_environment", "domain", "S05", "reason", reason).
		Wrap(ErrUnsupported)
}

func environmentEntry(entry gotmux.EnvironmentEntry, hidden bool) (model.Variable, error) {
	content, present := entry.Value.Value.Get()

	state := "set"
	if entry.Value.Unset {
		state = "removed"
	} else if !present {
		return model.Variable{}, environmentUnsupported("value_unavailable")
	}

	return model.Variable{
		Name:   model.Bytes(entry.Name),
		Value:  model.Bytes(content),
		State:  state,
		Hidden: hidden,
	}, nil
}

func shellName(name string) bool {
	if name == "" {
		return false
	}

	for i, c := range []byte(name) {
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
		if !letter && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}

	return true
}

func logSkippedEnvironment(ctx context.Context, names []string) {
	names = slices.Compact(slices.Sorted(slices.Values(names)))
	if len(names) == 0 {
		return
	}

	zerolog.Ctx(ctx).Debug().
		Str("component", "snapshot").
		Str("operation", "observe_environment").
		Strs("variables", names).
		Msg("skipped environment variables that restore cannot set")
}
