package whichkey

import (
	"slices"
	"strings"
	"testing"

	gotmux "github.com/zigai/gotmux/tmux"
	"github.com/zigai/gotmux/tmuxtest"
)

func TestParseBindKeyLineExtractsBindingsIncludingBracedCommands(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
		want Binding
	}{
		{
			name: "prefix binding",
			raw:  `bind-key    -T prefix       %                  split-window -h -c "#{pane_current_path}"`,
			want: Binding{
				Table:       "prefix",
				Key:         "%",
				Description: `split-window -h -c "#{pane_current_path}"`,
				Command:     `split-window -h -c "#{pane_current_path}"`,
				Repeat:      false,
			},
		},
		{
			name: "repeatable binding",
			raw:  `bind-key -r -T prefix       W                  resize-pane -U`,
			want: Binding{
				Table:       "prefix",
				Key:         "W",
				Description: "resize-pane -U",
				Command:     "resize-pane -U",
				Repeat:      true,
			},
		},
		{
			name: "escaped punctuation key",
			raw:  `bind-key    -T prefix       \"                 split-window -v`,
			want: Binding{
				Table:       "prefix",
				Key:         `"`,
				Description: "split-window -v",
				Command:     "split-window -v",
				Repeat:      false,
			},
		},
		{
			name: "braced command prompt",
			raw:  `bind-key    -T prefix       ,                  command-prompt -I "#W" { rename-window -- "%%" }`,
			want: Binding{
				Table:       "prefix",
				Key:         ",",
				Description: `command-prompt -I "#W" { rename-window -- "%%" }`,
				Command:     `command-prompt -I "#W" { rename-window -- "%%" }`,
				Repeat:      false,
			},
		},
		{
			name: "noted binding",
			raw:  `bind-key    -T root -N "Open session picker" C-o display-popup -E`,
			want: Binding{
				Table:       "root",
				Key:         "C-o",
				Description: "Open session picker",
				Command:     "display-popup -E",
				Repeat:      false,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := parseBindKeyLine(tc.raw, "")
			if !ok {
				t.Fatalf("parseBindKeyLine(%q) returned false, want true", tc.raw)
			}

			if got != tc.want {
				t.Fatalf("parseBindKeyLine(%q) = %+v, want %+v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestTmuxSourceLoadsAllTablesNotesAndBracedBindings(t *testing.T) {
	server := tmuxtest.NewServer(t)
	ctx := t.Context()

	cmd, err := gotmux.NewCommand("display-message", "hello")
	if err != nil {
		t.Fatal(err)
	}

	seq, err := gotmux.Sequence(cmd)
	if err != nil {
		t.Fatal(err)
	}

	if err := server.Bind(ctx, gotmux.KeyTable("root"), "M-9", seq, gotmux.BindOptions{
		Note: "Custom root note",
	}); err != nil {
		t.Fatal(err)
	}

	if err := server.Bind(ctx, gotmux.KeyTablePrefix, "K", seq, gotmux.BindOptions{
		Repeat: true,
		Note:   "Custom prefix note",
	}); err != nil {
		t.Fatal(err)
	}

	source := NewTmuxSource(server)

	bindings, err := source.ListKeyBindings(ctx, "")
	if err != nil {
		t.Fatalf("ListKeyBindings() error = %v", err)
	}

	rootIdx := slices.IndexFunc(bindings, func(b Binding) bool {
		return b.Table == "root" && b.Key == "M-9"
	})
	if rootIdx < 0 {
		t.Fatalf("missing root M-9 binding in %d loaded bindings", len(bindings))
	}

	if got := bindings[rootIdx]; got.Description != "Custom root note" || got.Command == "" {
		t.Fatalf("root M-9 = %+v, want Description='Custom root note' and non-empty Command", got)
	}

	prefixIdx := slices.IndexFunc(bindings, func(b Binding) bool {
		return b.Table == "prefix" && b.Key == "K"
	})
	if prefixIdx < 0 {
		t.Fatalf("missing prefix K binding in %d loaded bindings", len(bindings))
	}

	if got := bindings[prefixIdx]; got.Description != "Custom prefix note" || !got.Repeat {
		t.Fatalf("prefix K = %+v, want Description='Custom prefix note' and Repeat=true", got)
	}

	// Built-in tmux prefix bindings with brace blocks (e.g. `,` rename-window) must be preserved with notes.
	renameIdx := slices.IndexFunc(bindings, func(b Binding) bool {
		return b.Table == "prefix" && b.Key == ","
	})
	if renameIdx < 0 {
		t.Fatalf("missing built-in braced prefix ',' binding in %d loaded bindings", len(bindings))
	}

	if got := bindings[renameIdx]; got.Description == got.Command || got.Description == "" {
		t.Fatalf("prefix ',' = %+v, want human note distinct from raw command", got)
	}
}

func TestFormattedNoteTabAndNewlinePreservesBindingAndCommand(t *testing.T) {
	stdout := []byte("prefix\tx\t0\tKill (name=a\tb\nc)\trun-shell true\n")
	bindings := parseFormattedBindings(stdout)

	if len(bindings) != 1 || bindings[0].Command != "run-shell true" {
		t.Fatalf("corrupted bindings: %+v", bindings)
	}

	if !strings.Contains(bindings[0].Description, "Kill (name=a b c)") {
		t.Fatalf("description = %q, want full note", bindings[0].Description)
	}
}

func TestTmuxSourcePreservesTabsAndNewlinesInRealNotesAndCommands(t *testing.T) {
	server := tmuxtest.NewServer(t)
	ctx := t.Context()

	cmd, err := gotmux.NewCommand("display-message", "ok")
	if err != nil {
		t.Fatal(err)
	}

	seq, err := gotmux.Sequence(cmd)
	if err != nil {
		t.Fatal(err)
	}

	if err := server.Bind(ctx, gotmux.KeyTablePrefix, "Z", seq, gotmux.BindOptions{
		Note: "Note with\ttab\nand newline",
	}); err != nil {
		t.Fatal(err)
	}

	source := NewTmuxSource(server)

	bindings, err := source.ListKeyBindings(ctx, "prefix")
	if err != nil {
		t.Fatal(err)
	}

	idx := slices.IndexFunc(bindings, func(b Binding) bool { return b.Key == "Z" })
	if idx < 0 {
		t.Fatalf("missing Z binding in %d loaded bindings", len(bindings))
	}

	if bindings[idx].Command == "" ||
		bindings[idx].Description != "Note with tab and newline" {
		t.Fatalf("unexpected Z binding: %+v", bindings[idx])
	}
}
