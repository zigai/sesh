package display

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/zigai/sesh/internal/display/layout"
)

const (
	fractionPrefixWidth = 6
	widgetCountCap      = 99
	widgetPercentMax    = 100
	barSubcells         = 8
)

func renderWidget(
	item token,
	resolver Resolver,
	value string,
	state layout.State,
) (string, string, layout.State) {
	if state == layout.StateUnsupported {
		return "", "", state
	}

	switch item.widget {
	case "bar":
		return renderBarWidget(item, value, state)
	case "todo_progress":
		return renderTodoWidget(item, resolver, value, state)
	case "spinner":
		return renderSpinnerWidget(item, resolver)
	case "badge":
		return renderBadgeWidget(item, value, state)
	default:
		return value, item.role, state
	}
}

func renderBarWidget(item token, value string, state layout.State) (string, string, layout.State) {
	if state == layout.StatePending {
		return strings.Repeat("░", item.width), "muted", state
	}

	if state != layout.StatePresent {
		return "", "", state
	}

	percent, err := strconv.Atoi(value)
	if err != nil {
		return "", "", layout.StateAbsent
	}

	return percentageBar(percent, item.width), item.role, layout.StatePresent
}

func renderTodoWidget(
	item token,
	resolver Resolver,
	value string,
	state layout.State,
) (string, string, layout.State) {
	other, otherState := resolver.ResolveSessionFormatCell(item.secondary)
	if otherState == layout.StateUnsupported {
		return "", "", layout.StateUnsupported
	}

	barWidth := item.width - fractionPrefixWidth
	if state == layout.StatePending || otherState == layout.StatePending {
		return "--/-- " + strings.Repeat("▱", barWidth), "muted", layout.StatePending
	}

	done, doneErr := strconv.Atoi(value)

	total, totalErr := strconv.Atoi(other)
	if doneErr != nil || totalErr != nil || total <= 0 {
		return "", "", layout.StateAbsent
	}

	done = min(max(done, 0), widgetCountCap)
	total = min(max(total, 0), widgetCountCap)
	filled := min(barWidth, done*barWidth/total)

	return fmt.Sprintf(
		"%2d/%2d ",
		done,
		total,
	) + strings.Repeat(
		"▰",
		filled,
	) + strings.Repeat(
		"▱",
		barWidth-filled,
	), item.role, layout.StatePresent
}

func renderSpinnerWidget(item token, resolver Resolver) (string, string, layout.State) {
	if !resolver.WidgetWorking() {
		return "", "", layout.StateAbsent
	}

	frame := resolver.WidgetFrame()
	frames := []string{"⠋", "⠙", "⠹", "⠸"}

	return frames[((frame%len(frames))+len(frames))%len(frames)], item.role, layout.StatePresent
}

func renderBadgeWidget(
	item token,
	value string,
	state layout.State,
) (string, string, layout.State) {
	if state != layout.StatePresent {
		return "", "", state
	}

	count, err := strconv.Atoi(value)
	if err != nil || count <= 0 {
		return "", "", layout.StateAbsent
	}

	role := ""
	if count > item.threshold {
		role = item.role
	}

	if count > widgetCountCap {
		return "99+", role, layout.StatePresent
	}

	return strconv.Itoa(count), role, layout.StatePresent
}

func percentageBar(percent int, width int) string {
	percent = min(max(percent, 0), widgetPercentMax)
	units := percent * width * barSubcells / widgetPercentMax
	full, partial := units/barSubcells, units%barSubcells

	var out strings.Builder
	out.WriteString(strings.Repeat("█", full))

	if partial > 0 {
		pieces := []string{"", "▏", "▎", "▍", "▌", "▋", "▊", "▉"}
		out.WriteString(pieces[partial])
	}

	out.WriteString(strings.Repeat("░", width-full-boolInt(partial > 0)))

	return out.String()
}

func boolInt(value bool) int {
	if value {
		return 1
	}

	return 0
}
