package logview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/rs/zerolog"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/logging"
)

const (
	logTimeLayout          = "2006-01-02 15:04:05"
	logLevelAlignmentWidth = 5
	DefaultLogLines        = 50
	MaxLogRecordBytes      = 4 << 20
	maxLogRecordBytes      = MaxLogRecordBytes

	oneSecondMs         = 1000
	oneMinuteMs         = 60_000
	oneHourMs           = 3_600_000
	oneSecondFloat      = 1000.0
	oneMinuteFloat      = 60_000.0
	oneHourFloat        = 3_600_000.0
	hoursPerDay         = 24
	minGraphicQuotedLen = 2
)

var (
	ErrLogRecordTooLong   = errors.New("log record exceeds maximum size")
	errLogRecordTooLong   = ErrLogRecordTooLong
	ErrMalformedLogRecord = errors.New("invalid diagnostic log record")
	errMalformedLogRecord = ErrMalformedLogRecord
)

type Options struct {
	Raw               bool
	Pretty            bool
	Watch             bool
	Color             bool
	Verbose           bool
	Relative          bool
	UTC               bool
	NoWrap            bool
	Width             int
	Lines             int
	All               bool
	Level             zerolog.Level
	HasLevel          bool
	Components        []string
	ExcludeComponents []string
	Fields            []logging.FieldFilter
	Since             time.Time
	HasSince          bool
	Until             time.Time
	HasUntil          bool
	Grep              *regexp.Regexp
	InvertGrep        bool
	// BackupCount is the number of rotated log files read before the active one. Without
	// HasBackupCount, the logging package's default is used.
	BackupCount    int
	HasBackupCount bool
}

type Styles struct {
	timestamp lipgloss.Style
	trace     lipgloss.Style
	debug     lipgloss.Style
	info      lipgloss.Style
	warn      lipgloss.Style
	error     lipgloss.Style
	critical  lipgloss.Style
	component lipgloss.Style
	fieldKey  lipgloss.Style
	fieldVal  lipgloss.Style
	dim       lipgloss.Style
	dimCyan   lipgloss.Style
	verbose   bool
	relative  bool
	shortTime bool
	width     int
	location  *time.Location
	now       time.Time
}

type LogStreamWriter struct {
	output      io.Writer
	diagnostics io.Writer
	options     Options
	styles      Styles
	lineNumber  int
}

type logLineWrapper struct {
	builder      strings.Builder
	continuation string
	available    int
	lineWidth    int
}

func (o Options) toLoggingFilter() logging.FilterOptions {
	return logging.FilterOptions{
		Level:             o.Level,
		HasLevel:          o.HasLevel,
		Components:        o.Components,
		ExcludeComponents: o.ExcludeComponents,
		Fields:            o.Fields,
		Since:             o.Since,
		HasSince:          o.HasSince,
		Until:             o.Until,
		HasUntil:          o.HasUntil,
		Grep:              o.Grep,
		InvertGrep:        o.InvertGrep,
	}
}

func DisplayRetainedLogs(
	ctx context.Context,
	output io.Writer, diagnostics io.Writer,
	path string,
	opts Options,
) error {
	readOpts := logging.ReadOptions{
		Lines:          opts.Lines,
		All:            opts.All,
		Follow:         opts.Watch,
		Filter:         opts.toLoggingFilter(),
		BackupCount:    opts.BackupCount,
		HasBackupCount: opts.HasBackupCount,
	}

	if !opts.Watch && !opts.All && opts.Lines > 0 && !opts.Relative && !opts.Raw {
		return displayBoundedRetainedLogs(ctx, output, diagnostics, path, readOpts, opts)
	}

	return StreamRetainedLogs(ctx, output, diagnostics, path, readOpts, opts)
}

func StreamRetainedLogs(
	ctx context.Context,
	output io.Writer, diagnostics io.Writer,
	path string,
	readOpts logging.ReadOptions,
	options Options,
) error {
	styles := NewLogStyles(options.Color, options)
	writer := NewLogStreamWriter(output, diagnostics, options, styles)

	if err := logging.StreamLogs(ctx, path, readOpts, writer); err != nil {
		return oops.In("tui").With("operation", "stream_logs").Wrap(err)
	}

	return nil
}

func NewLogStreamWriter(
	output io.Writer, diagnostics io.Writer,
	opts Options,
	styles Styles,
) *LogStreamWriter {
	return &LogStreamWriter{
		output:      output,
		diagnostics: diagnostics,
		options:     opts,
		styles:      styles,
		lineNumber:  0,
	}
}

func RenderLogLine(line []byte, styles Styles) (string, error) {
	record, err := decodeLogRecord(line)
	if err != nil {
		return "", err
	}

	return renderLogRecord(record, styles), nil
}

func NewLogStyles(color bool, extra ...any) Styles {
	var (
		isVerbose  bool
		isRelative bool
		isWatch    bool
		useUTC     bool
		noWrap     bool
		width      int
	)

	for _, arg := range extra {
		switch v := arg.(type) {
		case bool:
			isVerbose = v
		case Options:
			isVerbose = v.Verbose
			isRelative = v.Relative
			isWatch = v.Watch
			useUTC = v.UTC
			noWrap = v.NoWrap
			width = v.Width
		case *Options:
			if v != nil {
				isVerbose = v.Verbose
				isRelative = v.Relative
				isWatch = v.Watch
				useUTC = v.UTC
				noWrap = v.NoWrap
				width = v.Width
			}
		}
	}

	if noWrap {
		width = 0
	}

	currentTime := time.Now()

	loc := currentTime.Location()
	if useUTC {
		loc = time.UTC
	}

	var now time.Time
	if !isWatch {
		now = currentTime.In(loc)
	}

	if !color {
		return Styles{
			timestamp: lipgloss.Style{},
			trace:     lipgloss.Style{},
			debug:     lipgloss.Style{},
			info:      lipgloss.Style{},
			warn:      lipgloss.Style{},
			error:     lipgloss.Style{},
			critical:  lipgloss.Style{},
			component: lipgloss.Style{},
			fieldKey:  lipgloss.Style{},
			fieldVal:  lipgloss.Style{},
			dim:       lipgloss.Style{},
			dimCyan:   lipgloss.Style{},
			verbose:   isVerbose,
			relative:  isRelative,
			shortTime: false,
			width:     width,
			location:  loc,
			now:       now,
		}
	}

	return Styles{
		timestamp: lipgloss.NewStyle().Foreground(lipgloss.BrightBlack),
		trace:     lipgloss.NewStyle().Foreground(lipgloss.White).Bold(true),
		debug:     lipgloss.NewStyle().Foreground(lipgloss.Blue).Bold(true),
		info:      lipgloss.NewStyle().Foreground(lipgloss.Green).Bold(true),
		warn:      lipgloss.NewStyle().Foreground(lipgloss.Yellow).Bold(true),
		error:     lipgloss.NewStyle().Foreground(lipgloss.Red).Bold(true),
		critical:  lipgloss.NewStyle().Foreground(lipgloss.Red).Reverse(true).Bold(true),
		component: lipgloss.NewStyle().Bold(true).Faint(true),
		fieldKey:  lipgloss.NewStyle().Faint(true),
		fieldVal:  lipgloss.NewStyle(),
		dim:       lipgloss.NewStyle().Faint(true),
		dimCyan:   lipgloss.NewStyle().Foreground(lipgloss.Cyan),
		verbose:   isVerbose,
		relative:  isRelative,
		shortTime: false,
		width:     width,
		location:  loc,
		now:       now,
	}
}

func decodeLogRecord(line []byte) (map[string]any, error) {
	var record map[string]any

	trimmed := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte{'\n'}), []byte{'\r'})
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()

	if err := decoder.Decode(&record); err != nil {
		return nil, oops.In("tui").With("operation", "decode_json").Wrap(err)
	}

	if _, err := decoder.Token(); record == nil || !errors.Is(err, io.EOF) {
		return nil, oops.In("tui").With("operation", "decode_json").Wrap(errMalformedLogRecord)
	}

	return record, nil
}

func renderLogRecord(record map[string]any, styles Styles) string {
	timestamp := formatLogTimestamp(logString(record, "time"), styles)

	timestampWidth := 19
	if styles.relative {
		timestampWidth = 10
	} else if styles.shortTime {
		timestampWidth = 8
	}

	padding := max(timestampWidth-lipgloss.Width(timestamp), 0)
	paddedTimestamp := timestamp + strings.Repeat(" ", padding)

	level := strings.ToUpper(safeLogText(logString(record, "level")))
	component := safeLogText(logString(record, "component"))
	message := safeLogText(logString(record, "message"))

	if level == "" {
		level = "INFO"
	}

	if component == "" {
		component = "unknown"
	}

	paddedLevel := padShortLogLevel(level)

	levelStyle := logLevelStyle(styles, level)
	styledLevel := levelStyle.Render(paddedLevel)
	styledComponent := styles.component.Render(component + ":")

	fields := renderLogFields(record, styles)

	prefix := styles.timestamp.Render(paddedTimestamp) + " " + styledLevel + " "

	content := prefix + styledComponent + " " + message
	if len(fields) > 0 {
		content += " " + strings.Join(fields, " ")
	}

	if styles.width <= 0 || lipgloss.Width(content) <= styles.width {
		return content
	}

	tokens := append([]string{styledComponent}, strings.Fields(message)...)

	return wrapLogLine(prefix, append(tokens, fields...), styles.width)
}

func displayBoundedRetainedLogs(
	ctx context.Context,
	output io.Writer, diagnostics io.Writer,
	path string,
	readOpts logging.ReadOptions,
	options Options,
) error {
	var buf bytes.Buffer
	if err := logging.StreamLogs(ctx, path, readOpts, &buf); err != nil {
		return oops.In("tui").With("operation", "read_logs").Wrap(err)
	}

	lines := splitLogRecords(buf.Bytes())

	styles := NewLogStyles(options.Color, options)
	if !styles.relative {
		elide, err := shouldElideSameDayDate(ctx, lines, styles.now, styles.displayLocation())
		if err != nil {
			return err
		}

		styles.shortTime = elide
	}

	for i, line := range lines {
		if err := ctx.Err(); err != nil {
			return oops.In("tui").With("operation", "read_logs").Wrap(err)
		}

		record, err := decodeLogRecord(line)
		if err != nil {
			if err := writeSkippedLogRecord(diagnostics, i+1, "malformed"); err != nil {
				return err
			}

			continue
		}

		rendered := renderLogRecord(record, styles)
		if err := writeLogOutput(output, []byte(rendered+"\n")); err != nil {
			return err
		}
	}

	return nil
}

func splitLogRecords(raw []byte) [][]byte {
	if len(raw) == 0 {
		return nil
	}

	var records [][]byte

	for len(raw) > 0 {
		end := bytes.IndexByte(raw, '\n')
		if end < 0 {
			records = append(records, raw)

			break
		}

		records = append(records, raw[:end+1])
		raw = raw[end+1:]
	}

	return records
}

func (w *LogStreamWriter) Write(p []byte) (int, error) {
	if len(p) > maxLogRecordBytes {
		return 0, oops.In("tui").With("operation", "stream_logs").Wrap(errLogRecordTooLong)
	}

	w.lineNumber++
	if err := writeLogLine(
		w.output,
		w.diagnostics,
		p,
		w.options.Raw,
		w.options.Pretty,
		w.styles,
		w.lineNumber,
	); err != nil {
		return 0, err
	}

	return len(p), nil
}

func writeLogLine(
	output io.Writer, diagnostics io.Writer,
	line []byte,
	raw bool,
	pretty bool,
	styles Styles,
	lineNumber int,
) error {
	if raw {
		return writeRawLogLine(output, line, pretty)
	}

	rendered, err := RenderLogLine(line, styles)
	if err != nil {
		return writeSkippedLogRecord(diagnostics, lineNumber, "malformed")
	}

	return writeLogOutput(output, []byte(rendered+"\n"))
}

func writeRawLogLine(output io.Writer, line []byte, pretty bool) error {
	if !pretty {
		return writeLogOutput(output, line)
	}

	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return writeLogOutput(output, line)
	}

	var indented bytes.Buffer
	if err := json.Indent(&indented, trimmed, "", "  "); err != nil {
		return writeLogOutput(output, line)
	}

	return writeLogOutput(output, append(indented.Bytes(), '\n'))
}

func writeSkippedLogRecord(output io.Writer, lineNumber int, reason string) error {
	if output == nil {
		return nil
	}

	notice := fmt.Sprintf("warning: omitted %s diagnostic log record %d\n", reason, lineNumber)

	return writeLogOutput(output, []byte(notice))
}

func writeLogOutput(output io.Writer, data []byte) error {
	written, err := output.Write(data)
	if err != nil {
		return oops.In("tui").With("operation", "write_log_output").Wrap(err)
	}

	if written != len(data) {
		return oops.In("tui").With("operation", "write_log_output").Wrap(io.ErrShortWrite)
	}

	return nil
}

func logLevelStyle(styles Styles, level string) lipgloss.Style {
	switch level {
	case "TRACE":
		return styles.trace
	case "DEBUG":
		return styles.debug
	case "WARN", "WARNING":
		return styles.warn
	case "ERROR":
		return styles.error
	case "FATAL", "PANIC":
		return styles.critical
	default:
		return styles.info
	}
}

func padShortLogLevel(level string) string {
	padding := max(logLevelAlignmentWidth-lipgloss.Width(level), 0)

	return level + strings.Repeat(" ", padding)
}

func humanizeDuration(ms int64) string {
	if ms <= 0 {
		return "0ms"
	}

	if ms < oneSecondMs {
		return fmt.Sprintf("%dms", ms)
	}

	if ms < oneMinuteMs {
		seconds := float64(ms) / oneSecondFloat

		return fmt.Sprintf("%.1fs", seconds)
	}

	if ms < oneHourMs {
		minutes := float64(ms) / oneMinuteFloat

		return fmt.Sprintf("%.1fm", minutes)
	}

	hours := float64(ms) / oneHourFloat

	return fmt.Sprintf("%.1fh", hours)
}

func shouldPruneField(key string, value any, record map[string]any, verbose bool) bool {
	if verbose {
		return false
	}

	return key == "socket" ||
		key == "version" ||
		key == "commit" ||
		key == "pid" ||
		isRedundantCommandField(key, value, record) ||
		isDefaultExitCodeField(key, value, record) ||
		isDefaultNoiseBooleanField(key, value) ||
		isDefaultNoiseCountField(key, value)
}

func isRedundantCommandField(key string, value any, record map[string]any) bool {
	if key != "command" {
		return false
	}

	comp, _ := record["component"].(string)
	cmdVal, _ := value.(string)

	if comp == "command" || comp == "" || cmdVal == "" {
		return false
	}

	normComp := strings.ReplaceAll(comp, "_", ".")
	normCmd := strings.ReplaceAll(cmdVal, "_", ".")

	return normCmd == normComp || strings.HasPrefix(normCmd, normComp+".")
}

func isDefaultExitCodeField(key string, value any, record map[string]any) bool {
	if key != "exit_code" {
		return false
	}

	status, _ := record["status"].(string)

	return (status == "ok" || status == "started" || status == "") && isZeroNumber(value)
}

func isDefaultNoiseBooleanField(key string, value any) bool {
	b, ok := value.(bool)
	if !ok || b {
		return false
	}

	switch key {
	case "duplicate", "partial", "restore_partial", "boot_reconciled",
		"default_session_changed", "output_dir_explicit",
		"cross_session", "cross_window":
		return true
	default:
		return false
	}
}

func isDefaultNoiseCountField(key string, value any) bool {
	if !isZeroNumber(value) {
		return false
	}

	switch key {
	case "skipped_pane_content_count", "warning_count", "error_count":
		return true
	default:
		return false
	}
}

func isZeroNumber(value any) bool {
	switch v := value.(type) {
	case int:
		return v == 0
	case int64:
		return v == 0
	case float64:
		return v == 0
	case json.Number:
		n, err := v.Int64()

		return err == nil && n == 0
	default:
		return false
	}
}

func toInt64(value any) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		if err == nil {
			return n, true
		}
	}

	return 0, false
}

func (s Styles) displayLocation() *time.Location {
	if s.location != nil {
		return s.location
	}

	return time.Now().Location()
}

func formatLogTimestamp(value string, styles Styles) string {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339, value)
		if err != nil {
			return safeLogText(value)
		}
	}

	loc := styles.displayLocation()
	localized := parsed.In(loc)

	if styles.relative {
		now := styles.now
		if now.IsZero() {
			now = time.Now()
		}

		return formatRelativeTime(localized, now.In(loc))
	}

	if styles.shortTime {
		return localized.Format("15:04:05")
	}

	return localized.Format(logTimeLayout)
}

func formatRelativeTime(t time.Time, now time.Time) string {
	diff := max(now.Sub(t), 0)

	switch {
	case diff < 5*time.Second:
		return "just now"
	case diff < time.Minute:
		return fmt.Sprintf("%ds ago", int(diff.Seconds()))
	case diff < time.Hour:
		return fmt.Sprintf("%dm ago", int(diff.Minutes()))
	case diff < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(diff.Hours()))
	case diff < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(diff.Hours()/hoursPerDay))
	default:
		return t.Format("2006-01-02")
	}
}

func renderLogFields(record map[string]any, styles Styles) []string {
	keys := orderedLogFieldKeys(record)

	fields := make([]string, 0, len(keys))
	eq := styles.dim.Render("=")

	for _, key := range keys {
		val := record[key]
		if shouldPruneField(key, val, record, styles.verbose) {
			continue
		}

		displayKey := safeLogText(key)

		var displayVal string

		if key == "duration_ms" {
			if ms, ok := toInt64(val); ok {
				displayKey = "duration"
				displayVal = humanizeDuration(ms)
			}
		}

		if displayVal == "" {
			renderedVal, err := renderLogFieldValue(val)
			if err != nil {
				continue
			}

			displayVal = renderedVal
		}

		valStyle := styles.fieldVal

		if key == "status" {
			switch displayVal {
			case "degraded", "partial":
				valStyle = styles.warn
			case "failed":
				valStyle = styles.error
			case "skipped":
				valStyle = styles.dimCyan
			case "recovered":
				valStyle = styles.info
			}
		}

		fields = append(fields, styles.fieldKey.Render(displayKey)+eq+valStyle.Render(displayVal))
	}

	return fields
}

func orderedLogFieldKeys(record map[string]any) []string {
	priority := []string{"command", "operation", "status", "reason", "phase", "error_code"}
	keys := make([]string, 0, len(record))

	seen := make(map[string]struct{}, len(priority)+1)
	for _, key := range priority {
		if _, ok := record[key]; ok {
			keys = append(keys, key)
			seen[key] = struct{}{}
		}
	}

	rest := make([]string, 0, len(record))

	var hasDuration, hasError bool

	for key := range record {
		if isLogDisplayBaseField(key) {
			continue
		}

		if key == "duration_ms" {
			hasDuration = true

			continue
		}

		if key == "error" {
			hasError = true

			continue
		}

		if _, ok := seen[key]; ok {
			continue
		}

		rest = append(rest, key)
	}

	sort.Strings(rest)

	keys = append(keys, rest...)
	if hasDuration {
		keys = append(keys, "duration_ms")
	}

	if hasError {
		keys = append(keys, "error")
	}

	return keys
}

func isLogDisplayBaseField(key string) bool {
	switch key {
	case "time", "level", "message", "component":
		return true
	default:
		return false
	}
}

func renderLogFieldValue(value any) (string, error) {
	if text, ok := value.(string); ok {
		if text == "" || strings.ContainsAny(text, " \t\r\n\"=") ||
			strings.ContainsFunc(text, func(r rune) bool { return !strconv.IsGraphic(r) }) {
			return strconv.QuoteToGraphic(text), nil
		}

		return safeLogText(text), nil
	}

	encoded, err := json.Marshal(value)
	if err != nil {
		return "", oops.In("tui").With("operation", "encode_field_value").Wrap(err)
	}

	return escapeNonGraphic(string(encoded)), nil
}

func logString(record map[string]any, key string) string {
	value, _ := record[key].(string)

	return value
}

func safeLogText(value string) string {
	quoted := strconv.QuoteToGraphic(value)
	if len(quoted) < minGraphicQuotedLen {
		return ""
	}

	return quoted[1 : len(quoted)-1]
}

// escapeNonGraphic escapes runes a terminal could act on, such as C1 controls and bidirectional
// overrides, and keeps the quotes and backslashes of JSON text as they are.
func escapeNonGraphic(value string) string {
	if !strings.ContainsFunc(value, func(r rune) bool { return !strconv.IsGraphic(r) }) {
		return value
	}

	var builder strings.Builder

	for _, r := range value {
		if strconv.IsGraphic(r) {
			builder.WriteRune(r)

			continue
		}

		quoted := strconv.QuoteRuneToGraphic(r)
		builder.WriteString(quoted[1 : len(quoted)-1])
	}

	return builder.String()
}

// shouldElideSameDayDate reports whether every line with a usable time is from the day of now. It
// decodes only the time of each line, so the records are never all decoded at once.
func shouldElideSameDayDate(
	ctx context.Context,
	lines [][]byte,
	now time.Time,
	loc *time.Location,
) (bool, error) {
	if len(lines) == 0 {
		return false, nil
	}

	if now.IsZero() {
		now = time.Now()
	}

	if loc == nil {
		loc = now.Location()
	}

	nowY, nowM, nowD := now.In(loc).Date()
	foundAny := false

	for _, line := range lines {
		if err := ctx.Err(); err != nil {
			return false, oops.In("tui").With("operation", "read_logs").Wrap(err)
		}

		matches, ok := lineMatchesDate(line, nowY, nowM, nowD, loc)
		if !ok {
			continue
		}

		if !matches {
			return false, nil
		}

		foundAny = true
	}

	return foundAny, nil
}

func lineMatchesDate(
	line []byte,
	y int, m time.Month, d int,
	loc *time.Location,
) (bool, bool) {
	var record struct {
		Time string `json:"time"`
	}

	if err := json.Unmarshal(line, &record); err != nil || record.Time == "" {
		return false, false
	}

	t, err := parseRecordTime(record.Time)
	if err != nil {
		return false, false
	}

	ry, rm, rd := t.In(loc).Date()

	return ry == y && rm == m && rd == d, true
}

func parseRecordTime(value string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return t, nil
	}

	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing record time %q: %w", value, err)
	}

	return t, nil
}

func wrapLogLine(prefix string, tokens []string, width int) string {
	indent := lipgloss.Width(prefix)

	available := width - indent
	if available < 1 {
		return prefix + strings.Join(tokens, " ")
	}

	wrapper := &logLineWrapper{
		builder:      strings.Builder{},
		continuation: "\n" + strings.Repeat(" ", indent),
		available:    available,
		lineWidth:    0,
	}
	wrapper.builder.WriteString(prefix)

	for _, token := range tokens {
		if lipgloss.Width(token) <= available {
			wrapper.place(token)

			continue
		}

		wrapper.breakLine()

		for word := range strings.SplitSeq(token, " ") {
			wrapper.placeWord(word)
		}
	}

	return wrapper.builder.String()
}

func (w *logLineWrapper) place(token string) {
	tokenWidth := lipgloss.Width(token)

	if w.lineWidth > 0 && w.lineWidth+1+tokenWidth > w.available {
		w.breakLine()
	}

	if w.lineWidth > 0 {
		w.builder.WriteString(" ")

		w.lineWidth++
	}

	w.builder.WriteString(token)

	w.lineWidth += tokenWidth
}

func (w *logLineWrapper) placeWord(word string) {
	if lipgloss.Width(word) <= w.available {
		w.place(word)

		return
	}

	w.breakLine()

	pieces := strings.Split(ansi.Hardwrap(word, w.available, false), "\n")
	for i, piece := range pieces {
		if i > 0 {
			w.builder.WriteString(w.continuation)
		}

		w.builder.WriteString(piece)
	}

	w.lineWidth = lipgloss.Width(pieces[len(pieces)-1])
}

func (w *logLineWrapper) breakLine() {
	if w.lineWidth == 0 {
		return
	}

	w.builder.WriteString(w.continuation)

	w.lineWidth = 0
}
