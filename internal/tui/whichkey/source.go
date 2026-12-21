package whichkey

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strings"

	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"
)

const (
	AllTables          = "all"
	notePrefixSentinel = "P "
	tmuxFormatMajor    = 3
	tmuxFormatMinor    = 7
	listKeysFields     = 5
	asciiControlLimit  = 0x20
	asciiDEL           = 0x7f
)

type TmuxSource struct {
	server *gotmux.Server
}

func NewTmuxSource(server *gotmux.Server) *TmuxSource {
	return &TmuxSource{server: server}
}

func (s *TmuxSource) ListKeyBindings(ctx context.Context, table string) ([]Binding, error) {
	if s == nil || s.server == nil {
		return nil, oops.In("tui").Code("config_invalid").Wrap(errNilSource)
	}

	queryTable := normalizedQueryTable(table)

	info, err := s.server.Info(ctx)
	if err != nil {
		return nil, oops.In("tui").
			With("operation", "probe_tmux_server", "table", table).
			Wrap(err)
	}

	var bindings []Binding
	if supportsFormattedListKeys(info.Version) {
		bindings, err = s.listFormatted(ctx, queryTable)
	} else {
		bindings, err = s.listPlain(ctx, queryTable)
	}

	if err != nil {
		return nil, err
	}

	sortBindings(bindings)

	return bindings, nil
}

func (s *TmuxSource) listFormatted(ctx context.Context, queryTable string) ([]Binding, error) {
	token := rand.Text()
	// Use printable ASCII sentinels because gotmux validates control characters on arguments.
	fieldSep := "__sesh_f_" + token + "__"
	recordSep := "__sesh_r_" + token + "__"
	format := strings.Join(
		[]string{"#{key_table}", "#{key_string}", "#{key_repeat}", "#{key_note}", "#{key_command}"},
		fieldSep,
	) + recordSep

	args := []string{"-F", format}
	if queryTable != "" {
		args = append(args, "-T", queryTable)
	}

	cmd, err := gotmux.NewCommand("list-keys", args...)
	if err != nil {
		return nil, oops.In("tui").
			With("operation", "build_list_keys", "table", queryTable).
			Wrap(err)
	}

	result, err := s.server.Run(ctx, cmd)
	if err != nil {
		if isMissingTableError(err, queryTable) {
			return []Binding{}, nil
		}

		return nil, oops.In("tui").
			With("operation", "list_key_bindings", "table", queryTable).
			Wrap(err)
	}

	return parseFormattedBindingsWithDelimiters(result.Stdout, recordSep, fieldSep), nil
}

func (s *TmuxSource) listPlain(ctx context.Context, queryTable string) ([]Binding, error) {
	var args []string
	if queryTable != "" {
		args = append(args, "-T", queryTable)
	}

	cmd, err := gotmux.NewCommand("list-keys", args...)
	if err != nil {
		return nil, oops.In("tui").
			With("operation", "build_list_keys", "table", queryTable).
			Wrap(err)
	}

	result, err := s.server.Run(ctx, cmd)
	if err != nil {
		if isMissingTableError(err, queryTable) {
			return []Binding{}, nil
		}

		return nil, oops.In("tui").
			With("operation", "list_key_bindings", "table", queryTable).
			Wrap(err)
	}

	bindings := parsePlainBindings(result.Stdout, queryTable)

	notes, err := s.loadNotes(ctx, bindings)
	if err != nil {
		return nil, err
	}

	for index := range bindings {
		if note := notes[bindings[index].Table][bindings[index].Key]; note != "" {
			bindings[index].Description = note
		}
	}

	return bindings, nil
}

func (s *TmuxSource) loadNotes(
	ctx context.Context,
	bindings []Binding,
) (map[string]map[string]string, error) {
	tables := make([]gotmux.KeyTable, 0)
	seen := make(map[string]bool)

	for _, binding := range bindings {
		if binding.Table == "" || seen[binding.Table] {
			continue
		}

		seen[binding.Table] = true
		tables = append(tables, gotmux.KeyTable(binding.Table))
	}

	notes := make(map[string]map[string]string, len(tables))

	for _, tbl := range tables {
		entries, err := s.server.BindingNotes(ctx, gotmux.BindingsOptions{
			Table:      tbl,
			Key:        "",
			FirstMatch: false,
			NotesOnly:  false,
			Prefix:     notePrefixSentinel,
		})
		if err != nil {
			return nil, oops.In("tui").
				With("operation", "list_key_binding_notes", "table", string(tbl)).
				Wrap(err)
		}

		byKey := make(map[string]string, len(entries))
		for _, entry := range entries {
			key := strings.TrimSpace(strings.TrimPrefix(entry.Key, notePrefixSentinel))
			note := strings.TrimSpace(entry.Note)

			if key != "" && note != "" {
				byKey[key] = note
			}
		}

		notes[string(tbl)] = byKey
	}

	return notes, nil
}

func supportsFormattedListKeys(version gotmux.Version) bool {
	return version.Major > tmuxFormatMajor ||
		(version.Major == tmuxFormatMajor && version.Minor >= tmuxFormatMinor)
}

func isMissingTableError(err error, queryTable string) bool {
	if queryTable == "" {
		return false
	}

	commandErr, ok := errors.AsType[*gotmux.CommandError](err)
	if !ok {
		return false
	}

	message := strings.TrimSpace(string(commandErr.Result.Stderr))

	return message == "table "+queryTable+" doesn't exist"
}

func normalizedQueryTable(table string) string {
	trimmed := strings.TrimSpace(table)
	if trimmed == "" || strings.EqualFold(trimmed, AllTables) {
		return ""
	}

	return trimmed
}

func parseFormattedBindings(stdout []byte) []Binding {
	rawLines := bytes.Split(bytes.TrimSuffix(stdout, []byte{'\n'}), []byte{'\n'})
	records := stitchTabFormattedRecords(rawLines)
	bindings := make([]Binding, 0, len(records))

	for _, record := range records {
		parts := strings.Split(record, "\t")
		if len(parts) < listKeysFields {
			continue
		}

		if binding, ok := buildFormattedBinding(
			parts[0],
			parts[1],
			parts[2],
			strings.Join(parts[3:len(parts)-1], "\t"),
			parts[len(parts)-1],
		); ok {
			bindings = append(bindings, binding)
		}
	}

	return bindings
}

func parseFormattedBindingsWithDelimiters(
	stdout []byte,
	recordSep string,
	fieldSep string,
) []Binding {
	records := strings.Split(string(stdout), recordSep)
	bindings := make([]Binding, 0, len(records))

	for _, record := range records {
		trimmed := strings.TrimPrefix(strings.TrimPrefix(record, "\r\n"), "\n")
		if trimmed == "" {
			continue
		}

		parts := strings.SplitN(trimmed, fieldSep, listKeysFields)
		if len(parts) < listKeysFields {
			continue
		}

		if binding, ok := buildFormattedBinding(
			parts[0], parts[1], parts[2], parts[3], parts[4],
		); ok {
			bindings = append(bindings, binding)
		}
	}

	return bindings
}

func stitchTabFormattedRecords(lines [][]byte) []string {
	var records []string

	for _, rawLine := range lines {
		line := strings.TrimRight(string(rawLine), "\r")
		if line == "" {
			continue
		}

		if len(records) == 0 || startsTabFormattedRecord(line) {
			records = append(records, line)
		} else {
			records[len(records)-1] += "\n" + line
		}
	}

	return records
}

func startsTabFormattedRecord(line string) bool {
	parts := strings.SplitN(line, "\t", listKeysFields)
	if len(parts) < listKeysFields {
		return false
	}

	return parts[0] != "" && !strings.ContainsAny(parts[0], " \t") && parts[1] != "" &&
		(parts[2] == "0" || parts[2] == "1")
}

func buildFormattedBinding(
	rawTable string,
	keyName string,
	rawRepeat string,
	rawNote string,
	rawCommand string,
) (Binding, bool) {
	tableName := strings.TrimSpace(rawTable)
	repeat := rawRepeat == "1"
	note := strings.TrimSpace(sanitizeBindingNote(rawNote))
	command := strings.TrimSpace(rawCommand)

	if keyName == "" || command == "" {
		return Binding{}, false
	}

	description := note
	if description == "" {
		description = strings.TrimSpace(sanitizeBindingNote(command))
	}

	return Binding{
		Table:       tableName,
		Key:         keyName,
		Description: description,
		Command:     command,
		Repeat:      repeat,
	}, true
}

func sanitizeBindingNote(value string) string {
	return strings.Map(func(r rune) rune {
		if r < asciiControlLimit || r == asciiDEL {
			return ' '
		}

		return r
	}, value)
}

func parsePlainBindings(stdout []byte, defaultTable string) []Binding {
	lines := bytes.Split(bytes.TrimSuffix(stdout, []byte{'\n'}), []byte{'\n'})
	bindings := make([]Binding, 0, len(lines))

	for _, rawLine := range lines {
		binding, ok := parseBindKeyLine(string(rawLine), defaultTable)
		if ok {
			bindings = append(bindings, binding)
		}
	}

	return bindings
}

func parseBindKeyLine(line string, defaultTable string) (Binding, bool) {
	empty := Binding{Table: "", Key: "", Description: "", Command: "", Repeat: false}

	word, rest, ok := nextTmuxToken(strings.TrimSpace(line))
	if !ok || (word != "bind-key" && word != "bind") {
		return empty, false
	}

	table, note, repeat, rest, ok := parseBindKeyFlags(rest, defaultTable)
	if !ok {
		return empty, false
	}

	keyToken, afterKey, hasKey := nextTmuxToken(rest)
	if !hasKey {
		return empty, false
	}

	key := unquoteTmuxToken(keyToken)
	command := strings.TrimSpace(afterKey)

	if key == "" || command == "" {
		return empty, false
	}

	if table == "" {
		table = string(gotmux.KeyTablePrefix)
	}

	description := note
	if description == "" {
		description = command
	}

	return Binding{
		Table:       table,
		Key:         key,
		Description: description,
		Command:     command,
		Repeat:      repeat,
	}, true
}

func parseBindKeyFlags(rest string, defaultTable string) (string, string, bool, string, bool) {
	table := defaultTable
	note := ""
	repeat := false

	for {
		flag, afterFlag, hasFlag := nextTmuxToken(rest)
		if !hasFlag {
			return "", "", false, "", false
		}

		switch flag {
		case "-r":
			repeat = true
			rest = afterFlag
		case "-n":
			table = "root"
			rest = afterFlag
		case "-T":
			arg, afterArg, hasArg := nextTmuxToken(afterFlag)
			if !hasArg {
				return "", "", false, "", false
			}

			table = unquoteTmuxToken(arg)
			rest = afterArg
		case "-N":
			arg, afterArg, hasArg := nextTmuxToken(afterFlag)
			if !hasArg {
				return "", "", false, "", false
			}

			note = unquoteTmuxToken(arg)
			rest = afterArg
		case "--":
			return table, note, repeat, afterFlag, true
		default:
			return table, note, repeat, rest, true
		}
	}
}

func unquoteTmuxToken(token string) string {
	if len(token) >= 2 && token[0] == '\'' && token[len(token)-1] == '\'' {
		return token[1 : len(token)-1]
	}

	trimmed := token
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		trimmed = trimmed[1 : len(trimmed)-1]
	}

	var out strings.Builder
	out.Grow(len(trimmed))

	escaped := false

	for i := range len(trimmed) {
		ch := trimmed[i]
		if escaped {
			out.WriteByte(ch)

			escaped = false

			continue
		}

		if ch == '\\' {
			escaped = true

			continue
		}

		out.WriteByte(ch)
	}

	return out.String()
}

func nextTmuxToken(input string) (string, string, bool) {
	trimmed := strings.TrimLeft(input, " \t")
	if trimmed == "" {
		return "", "", false
	}

	end := scanTmuxTokenEnd(trimmed)

	return trimmed[:end], trimmed[end:], true
}

func scanTmuxTokenEnd(trimmed string) int {
	var (
		quote   byte
		escaped bool
	)

	for i := range len(trimmed) {
		ch := trimmed[i]

		if escaped {
			escaped = false

			continue
		}

		if quote != 0 {
			quote, escaped = advanceQuotedToken(ch, quote)

			continue
		}

		switch ch {
		case '\\':
			escaped = true
		case '"', '\'':
			quote = ch
		case ' ', '\t':
			return i
		}
	}

	return len(trimmed)
}

func advanceQuotedToken(ch byte, quote byte) (byte, bool) {
	if ch == '\\' && quote == '"' {
		return quote, true
	}

	if ch == quote {
		return 0, false
	}

	return quote, false
}

func sortBindings(bindings []Binding) {
	slices.SortStableFunc(bindings, func(left, right Binding) int {
		if c := compareTables(left.Table, right.Table); c != 0 {
			return c
		}

		if c := cmp.Compare(strings.ToLower(left.Key), strings.ToLower(right.Key)); c != 0 {
			return c
		}

		return cmp.Compare(left.Key, right.Key)
	})
}

func compareTables(left string, right string) int {
	if c := cmp.Compare(tablePriority(left), tablePriority(right)); c != 0 {
		return c
	}

	return cmp.Compare(left, right)
}

func tablePriority(table string) int {
	switch table {
	case "prefix":
		return priorityPrefix
	case "root":
		return priorityRoot
	case "copy-mode-vi":
		return priorityCopyModeVi
	case "copy-mode":
		return priorityCopyMode
	default:
		return priorityOtherTable
	}
}
