package config

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	sessionPrefixAlt     = "alt"
	functionKeyRadix     = 10
	minFunctionKeyLen    = 2
	maxFunctionKeyLen    = 3
	maxFunctionKeyNumber = 63
)

var (
	PickerSelectKeys    = []string{"enter"}
	PickerCloseKeys     = []string{"esc", "ctrl+c", "ctrl+o"}
	PickerHandoffKeys   = []string{"ctrl+p"}
	PickerStepUpKeys    = []string{"up"}
	PickerStepDownKeys  = []string{"down", "ctrl+n"}
	PickerGroupUpKeys   = []string{"ctrl+up"}
	PickerGroupDownKeys = []string{"ctrl+down"}

	pickerModifiers = []string{"ctrl", "alt", "shift", "meta", "hyper", "super"}
	namedPickerKeys = map[string]bool{
		"enter":          true,
		"tab":            true,
		"backspace":      true,
		"esc":            true,
		"space":          true,
		"up":             true,
		"down":           true,
		"left":           true,
		"right":          true,
		"begin":          true,
		"find":           true,
		"insert":         true,
		"delete":         true,
		"select":         true,
		"pgup":           true,
		"pgdown":         true,
		"home":           true,
		"end":            true,
		"equal":          true,
		"mul":            true,
		"plus":           true,
		"comma":          true,
		"minus":          true,
		"period":         true,
		"div":            true,
		"sep":            true,
		"capslock":       true,
		"scrolllock":     true,
		"numlock":        true,
		"printscreen":    true,
		"pause":          true,
		"menu":           true,
		"mediaplay":      true,
		"mediapause":     true,
		"mediaplaypause": true,
		"mediareverse":   true,
	}
)

func ValidPickerKey(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || containsControlCharacter(trimmed) {
		return false
	}

	_, base := splitPickerModifiers(trimmed)
	if base == "" {
		return false
	}

	if utf8.RuneCountInString(base) == 1 {
		r, _ := utf8.DecodeRuneInString(base)
		return unicode.IsPrint(r) && !unicode.IsSpace(r)
	}

	lower := strings.ToLower(base)
	if namedPickerKeys[lower] {
		return true
	}

	return validFunctionKey(lower)
}

// PickerKeyName normalizes to the form the terminal reports: modifiers in the terminal's order
// and lower case, named keys lower case, and alt with a shifted letter as the upper case letter.
func PickerKeyName(value string) string {
	held, base := splitPickerModifiers(strings.TrimSpace(value))
	single := utf8.RuneCountInString(base) == 1

	switch {
	case single && len(held) == 2 && held["alt"] && held["shift"]:
		delete(held, "shift")

		base = strings.ToUpper(base)
	case single && (len(held) == 0 || (len(held) == 1 && held["alt"])):
	default:
		base = strings.ToLower(base)
	}

	var name strings.Builder

	for _, modifier := range pickerModifiers {
		if held[modifier] {
			name.WriteString(modifier)
			name.WriteString("+")
		}
	}

	name.WriteString(base)

	return name.String()
}

func PickerReservedKeys(keys KeyConfig) []string {
	reserved := []string{
		keys.Help,
		keys.CycleMode,
		keys.AgentSort,
		keys.InboxGroup,
		keys.Menu,
		keys.PageUp,
		keys.PageDown,
		keys.Top,
		keys.Bottom,
	}

	if keys.SessionKeysHoldAlt() {
		for _, letter := range keys.Sessions {
			reserved = append(reserved, keys.PickerSessionKey(letter))
		}
	} else {
		reserved = append(reserved, keys.SessionPrefix)
	}

	for _, fixed := range [][]string{
		PickerSelectKeys, PickerCloseKeys, PickerHandoffKeys,
		PickerStepUpKeys, PickerStepDownKeys, PickerGroupUpKeys, PickerGroupDownKeys,
	} {
		reserved = append(reserved, fixed...)
	}

	return reserved
}

func ValidSessionKey(key string) bool {
	return len(key) == 1 && key[0] >= 'a' && key[0] <= 'z'
}

func (keys KeyConfig) SessionKeysHoldAlt() bool {
	return PickerKeyName(keys.SessionPrefix) == sessionPrefixAlt
}

func (keys KeyConfig) PickerSessionKey(letter string) string {
	if keys.SessionKeysHoldAlt() {
		return sessionPrefixAlt + "+" + letter
	}

	return PickerKeyName(keys.SessionPrefix) + " " + letter
}

func ValidAgentKey(key rune) bool {
	return (key >= 'a' && key <= 'z') || (key >= '0' && key <= '9')
}

// PickerKeyTypes reports keys that type into the search field; binding one would make its
// character impossible to search for.
func PickerKeyTypes(key string) bool {
	if key == "space" {
		return true
	}

	character, size := utf8.DecodeRuneInString(key)

	return size == len(key) && size > 0 && unicode.IsPrint(character)
}

func validFunctionKey(lower string) bool {
	if !strings.HasPrefix(lower, "f") || len(lower) < minFunctionKeyLen ||
		len(lower) > maxFunctionKeyLen {
		return false
	}

	num := 0

	for _, r := range lower[1:] {
		if r < '0' || r > '9' {
			return false
		}

		num = num*functionKeyRadix + int(r-'0')
	}

	return num >= 1 && num <= maxFunctionKeyNumber
}

func splitPickerModifiers(value string) (map[string]bool, string) {
	held := make(map[string]bool, len(pickerModifiers))

	for {
		modifier, rest, found := strings.Cut(value, "+")
		if !found || rest == "" ||
			!slices.ContainsFunc(
				pickerModifiers,
				func(name string) bool { return strings.EqualFold(name, modifier) },
			) {
			return held, value
		}

		held[strings.ToLower(modifier)] = true
		value = rest
	}
}
