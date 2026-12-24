package setup

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/samber/oops"
	"golang.org/x/sys/unix"
)

const (
	ExistingTmuxServiceName = "tmux.service"

	maxExistingUnitBytes = 64 << 10
	systemdExecPrefixes  = "-@:+!|"
	tmuxArgv0Override    = 1
)

var (
	errExistingUnitTooLarge = errors.New("systemd unit file exceeds size limit")
	errExistingUnitRead     = errors.New("read systemd unit file")

	existingTmuxExecKeys = []string{
		"ExecStart",
		"ExecStartPost",
		"ExecStop",
	}
)

type ExistingTmuxService struct {
	UnitPath   string
	SocketPath string
}

type unitExecWords struct {
	words   []string
	current strings.Builder
	quote   rune
	inWord  bool
	escaped bool
}

func DetectExistingTmuxService(
	dirs []string,
	defaultSocket string,
) (ExistingTmuxService, bool, error) {
	return detectTmuxUnitService(dirs, ExistingTmuxServiceName, defaultSocket)
}

func DetectManagedTmuxService(
	dirs []string,
	defaultSocket string,
) (ExistingTmuxService, bool, error) {
	return detectTmuxUnitService(dirs, TmuxServiceName, defaultSocket)
}

func detectTmuxUnitService(
	dirs []string,
	unitName string,
	defaultSocket string,
) (ExistingTmuxService, bool, error) {
	unitPath, found, err := findExistingTmuxUnit(dirs, unitName)
	if err != nil || !found {
		return ExistingTmuxService{}, false, err
	}

	dropIns, err := findExistingTmuxDropIns(dirs, unitName)
	if err != nil {
		return ExistingTmuxService{}, false, err
	}

	files := make([]string, 0, 1+len(dropIns))
	files = append(files, unitPath)
	files = append(files, dropIns...)

	execs, err := parseUnitExecCommands(files)
	if err != nil {
		return ExistingTmuxService{}, false, err
	}

	socketDir := resolveTmuxSocketDir()

	socketPath := extractTmuxSocket(execs, socketDir)
	if socketPath == "" {
		socketPath = defaultSocket
	}

	if socketPath == "" {
		socketPath = filepath.Join(socketDir, "default")
	}

	return ExistingTmuxService{
		UnitPath:   unitPath,
		SocketPath: socketPath,
	}, true, nil
}

func findExistingTmuxUnit(dirs []string, unitName string) (string, bool, error) {
	for _, dir := range dirs {
		if dir == "" {
			continue
		}

		unitPath := filepath.Join(dir, unitName)

		masked, ok, err := inspectUnitCandidate(unitPath)
		if err != nil {
			return "", false, err
		}

		if masked {
			return "", false, nil
		}

		if ok {
			return unitPath, true, nil
		}
	}

	return "", false, nil
}

func inspectUnitCandidate(unitPath string) (bool, bool, error) {
	info, err := os.Lstat(unitPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
			return false, false, nil
		}

		return false, false, oops.In("setup").
			Code("setup_service_failed").
			With("operation", "inspect_existing_tmux_unit", "path", unitPath).
			Wrap(err)
	}

	if info.Mode()&os.ModeSymlink != 0 {
		return inspectUnitSymlink(unitPath)
	}

	if !info.Mode().IsRegular() {
		return true, false, nil
	}

	return false, true, nil
}

func inspectUnitSymlink(unitPath string) (bool, bool, error) {
	target, err := os.Readlink(unitPath)
	if err != nil {
		return false, false, oops.In("setup").
			Code("setup_service_failed").
			With("operation", "read_existing_tmux_symlink", "path", unitPath).
			Wrap(err)
	}

	if filepath.Clean(target) == "/dev/null" {
		return true, false, nil
	}

	statInfo, err := os.Stat(unitPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, nil
		}

		return false, false, oops.In("setup").
			Code("setup_service_failed").
			With("operation", "stat_existing_tmux_unit", "path", unitPath).
			Wrap(err)
	}

	if !statInfo.Mode().IsRegular() {
		return true, false, nil
	}

	return false, true, nil
}

func findExistingTmuxDropIns(dirs []string, unitName string) ([]string, error) {
	byName := make(map[string]string)

	for _, dir := range dirs {
		if dir == "" {
			continue
		}

		dropInDir := filepath.Join(dir, unitName+".d")

		entries, err := os.ReadDir(dropInDir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
				continue
			}

			return nil, oops.In("setup").
				Code("setup_service_failed").
				With("operation", "read_existing_tmux_dropins", "path", dropInDir).
				Wrap(err)
		}

		if err := collectDropInEntries(dropInDir, entries, byName); err != nil {
			return nil, err
		}
	}

	files := make([]string, 0, len(byName))
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		if path := byName[name]; path != "" {
			files = append(files, path)
		}
	}

	return files, nil
}

func collectDropInEntries(
	dropInDir string,
	entries []fs.DirEntry,
	byName map[string]string,
) error {
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".conf") {
			continue
		}

		if _, shadowed := byName[name]; shadowed {
			continue
		}

		path := filepath.Join(dropInDir, name)

		masked, ok, err := inspectDropInFile(path)
		if err != nil {
			return err
		}

		if masked {
			byName[name] = ""

			continue
		}

		if ok {
			byName[name] = path
		}
	}

	return nil
}

func inspectDropInFile(path string) (bool, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, nil
		}

		return false, false, oops.In("setup").
			Code("setup_service_failed").
			With("operation", "inspect_existing_tmux_dropin", "path", path).
			Wrap(err)
	}

	if info.Mode()&os.ModeSymlink != 0 {
		return inspectUnitSymlink(path)
	}

	if !info.Mode().IsRegular() {
		return true, false, nil
	}

	return false, true, nil
}

func parseUnitExecCommands(files []string) (map[string][][]string, error) {
	execs := make(map[string][][]string, len(existingTmuxExecKeys))

	for _, file := range files {
		lines, err := readExistingUnitLines(file)
		if err != nil {
			return nil, err
		}

		applyUnitLines(lines, execs)
	}

	return execs, nil
}

func applyUnitLines(lines []string, execs map[string][][]string) {
	section := ""

	for _, line := range lines {
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line

			continue
		}

		if section != "" && section != "[Service]" {
			continue
		}

		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}

		key = strings.TrimSpace(key)
		if !slices.Contains(existingTmuxExecKeys, key) {
			continue
		}

		argv := splitSystemdExecLine(value)
		if len(argv) == 0 {
			execs[key] = nil

			continue
		}

		execs[key] = append(execs[key], argv)
	}
}

func readExistingUnitLines(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, oops.In("setup").
			Code("setup_service_failed").
			With("operation", "open_existing_tmux_unit", "path", path).
			Wrap(errors.Join(errExistingUnitRead, err))
	}

	data, readErr := io.ReadAll(io.LimitReader(file, maxExistingUnitBytes+1))
	if err := errors.Join(readErr, file.Close()); err != nil {
		return nil, oops.In("setup").
			Code("setup_service_failed").
			With("operation", "read_existing_tmux_unit", "path", path).
			Wrap(errors.Join(errExistingUnitRead, err))
	}

	if len(data) > maxExistingUnitBytes {
		return nil, oops.In("setup").
			Code("setup_service_failed").
			With("operation", "read_existing_tmux_unit", "path", path).
			Wrap(errExistingUnitTooLarge)
	}

	return splitSystemdUnitLines(data), nil
}

func splitSystemdUnitLines(data []byte) []string {
	var (
		lines   []string
		pending strings.Builder
	)

	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, maxExistingUnitBytes), maxExistingUnitBytes)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}

		if continued, ok := strings.CutSuffix(line, `\`); ok {
			pending.WriteString(continued)
			pending.WriteByte(' ')

			continue
		}

		if pending.Len() == 0 && line == "" {
			continue
		}

		pending.WriteString(line)
		lines = append(lines, strings.TrimSpace(pending.String()))
		pending.Reset()
	}

	if pending.Len() > 0 {
		lines = append(lines, strings.TrimSpace(pending.String()))
	}

	return lines
}

func splitSystemdExecLine(value string) []string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}

	prefixLen := len(trimmed) - len(strings.TrimLeft(trimmed, systemdExecPrefixes))
	prefix := trimmed[:prefixLen]

	rest := strings.TrimSpace(trimmed[prefixLen:])
	if rest == "" {
		return nil
	}

	var words unitExecWords
	for _, r := range rest {
		words.add(r)
	}

	words.endWord()

	for index, word := range words.words {
		words.words[index] = expandSystemdWord(word)
	}

	if strings.Contains(prefix, "@") && len(words.words) > tmuxArgv0Override {
		return slices.Delete(words.words, tmuxArgv0Override, tmuxArgv0Override+1)
	}

	return words.words
}

func (w *unitExecWords) add(r rune) {
	switch {
	case w.escaped:
		w.escaped = false
		w.write(r)
	case r == '\\':
		w.escaped, w.inWord = true, true
	case w.quote != 0:
		w.addQuoted(r)
	case r == '"' || r == '\'':
		w.quote, w.inWord = r, true
	case r == ' ' || r == '\t':
		w.endWord()
	default:
		w.write(r)
	}
}

func (w *unitExecWords) addQuoted(r rune) {
	if r == w.quote {
		w.quote = 0

		return
	}

	w.write(r)
}

func (w *unitExecWords) write(r rune) {
	w.current.WriteRune(r)
	w.inWord = true
}

func (w *unitExecWords) endWord() {
	if !w.inWord {
		return
	}

	w.words = append(w.words, w.current.String())
	w.current.Reset()
	w.inWord = false
}

func expandSystemdWord(word string) string {
	if !strings.ContainsAny(word, "%$") {
		return word
	}

	var out strings.Builder
	out.Grow(len(word))

	skip := false

	for i := range len(word) {
		if skip {
			skip = false

			continue
		}

		if word[i] == '%' && i+1 < len(word) {
			if expanded, ok := expandSystemdPercent(word[i+1]); ok {
				out.WriteString(expanded)

				skip = true

				continue
			}
		}

		if word[i] == '$' && i+1 < len(word) && word[i+1] == '$' {
			out.WriteByte('$')

			skip = true

			continue
		}

		out.WriteByte(word[i])
	}

	return out.String()
}

func expandSystemdPercent(specifier byte) (string, bool) {
	switch specifier {
	case '%':
		return "%", true
	case 't':
		return systemdRuntimeDir(), true
	case 'h':
		return systemdHomeDir(), true
	default:
		return "", false
	}
}

func systemdRuntimeDir() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" && filepath.IsAbs(dir) {
		return dir
	}

	return "/run/user/" + strconv.Itoa(os.Getuid())
}

func systemdHomeDir() string {
	if home := os.Getenv("HOME"); home != "" {
		return home
	}

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home
	}

	return "/"
}

func resolveTmuxSocketDir() string {
	dir := os.Getenv("TMUX_TMPDIR")
	if dir == "" || !filepath.IsAbs(dir) {
		dir = "/tmp"
	}

	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}

	return filepath.Join(dir, "tmux-"+strconv.Itoa(os.Getuid()))
}

func extractTmuxSocket(execs map[string][][]string, socketDir string) string {
	for _, cmd := range execs["ExecStart"] {
		if socket := extractSocketFromExecStart(cmd, socketDir); socket != "" {
			return socket
		}
	}

	for _, key := range []string{"ExecStartPost", "ExecStop"} {
		for _, cmd := range execs[key] {
			if len(cmd) <= 1 {
				continue
			}

			if socket := extractSocketFlag(cmd[1:]); socket != "" {
				return socket
			}
		}
	}

	return ""
}

func extractSocketFromExecStart(cmd []string, socketDir string) string {
	if len(cmd) <= 1 {
		return ""
	}

	args := cmd[1:]
	if socket := extractSocketFlag(args); socket != "" {
		return socket
	}

	if filepath.Base(cmd[0]) != "tmux" {
		return ""
	}

	return extractTmuxServerFlags(args, socketDir)
}

func extractSocketFlag(args []string) string {
	for index, arg := range args {
		if arg == "--" {
			break
		}

		if arg == "--socket" {
			if index+1 < len(args) && args[index+1] != "" {
				return filepath.Clean(args[index+1])
			}

			continue
		}

		if value, ok := strings.CutPrefix(arg, "--socket="); ok && value != "" {
			return filepath.Clean(value)
		}
	}

	return ""
}

func extractTmuxServerFlags(args []string, socketDir string) string {
	socket := ""

	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" || !strings.HasPrefix(arg, "-") || arg == "-" {
			break
		}

		if strings.HasPrefix(arg, "--") {
			continue
		}

		parsed, advance := parseTmuxShortOption(arg[1:], args[index+1:], socketDir)
		if parsed != "" {
			socket = parsed
		}

		index += advance
	}

	return socket
}

func parseTmuxShortOption(flags string, rest []string, socketDir string) (string, int) {
	for pos := range len(flags) {
		switch flags[pos] {
		case 'S':
			value, advance := shortOptionValue(flags[pos+1:], rest)
			if value != "" {
				return filepath.Clean(value), advance
			}

			return "", advance
		case 'L':
			value, advance := shortOptionValue(flags[pos+1:], rest)
			if value != "" {
				return filepath.Join(socketDir, value), advance
			}

			return "", advance
		case 'c', 'f', 'T':
			if pos+1 == len(flags) && len(rest) > 0 {
				return "", 1
			}

			return "", 0
		}
	}

	return "", 0
}

func shortOptionValue(inline string, rest []string) (string, int) {
	if inline != "" {
		return inline, 0
	}

	if len(rest) > 0 {
		return rest[0], 1
	}

	return "", 0
}
