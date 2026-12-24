package apps

import (
	"slices"
	"strconv"
	"strings"

	"github.com/zigai/sesh/internal/snapshot/model"
)

var validTopSortFields = map[string]struct{}{
	"PID": {}, "PPID": {}, "UID": {}, "USER": {}, "RUID": {}, "RUSER": {},
	"SUID": {}, "SUSER": {}, "GID": {}, "GROUP": {}, "PGRP": {}, "TTY": {},
	"TPGID": {}, "SID": {}, "PR": {}, "NI": {}, "nTH": {}, "P": {},
	"%CPU": {}, "TIME": {}, "TIME+": {}, "%MEM": {}, "VIRT": {}, "SWAP": {},
	"RES": {}, "CODE": {}, "DATA": {}, "SHR": {}, "nMaj": {}, "nMin": {},
	"nDRT": {}, "S": {}, "COMMAND": {}, "WCHAN": {}, "Flags": {}, "CGROUPS": {},
	"SUPGIDS": {}, "SUPGRPS": {}, "TGID": {}, "OOMa": {}, "OOMs": {}, "ENVIRON": {},
	"vMj": {}, "vMn": {}, "USED": {}, "nsIPC": {}, "nsMNT": {}, "nsNET": {},
	"nsPID": {}, "nsUSER": {}, "nsUTS": {}, "LXC": {}, "RSan": {}, "RSfd": {},
	"RSlk": {}, "RSsh": {}, "CGNAME": {}, "NU": {}, "LOGID": {}, "EXE": {},
	"RSS": {}, "PSS": {}, "PSan": {}, "PSfd": {}, "PSsh": {}, "USS": {},
	"ioR": {}, "ioRop": {}, "ioW": {}, "ioWop": {}, "AGID": {}, "AGNI": {},
	"STARTED": {}, "ELAPSED": {}, "%CUU": {}, "%CUC": {}, "nsCGROUP": {}, "nsTIME": {},
	"CLS": {}, "Docker": {}, "nFD": {},
}

var validHtopSortFields = map[string]struct{}{
	"AUTOGROUP_ID":       {},
	"AUTOGROUP_NICE":     {},
	"CCGROUP":            {},
	"CGROUP":             {},
	"CMAJFLT":            {},
	"CMINFLT":            {},
	"CNCLWB":             {},
	"COMM":               {},
	"CONTAINER":          {},
	"CSTIME":             {},
	"CTXT":               {},
	"CUTIME":             {},
	"CWD":                {},
	"Command":            {},
	"ELAPSED":            {},
	"EXE":                {},
	"GPU_PERCENT":        {},
	"GPU_TIME":           {},
	"IO_PRIORITY":        {},
	"IO_RATE":            {},
	"IO_READ_RATE":       {},
	"IO_WRITE_RATE":      {},
	"ISCONTAINER":        {},
	"MAJFLT":             {},
	"MINFLT":             {},
	"M_DRS":              {},
	"M_EPSS":             {},
	"M_LRS":              {},
	"M_PRIV":             {},
	"M_PSS":              {},
	"M_PSSWP":            {},
	"M_RESIDENT":         {},
	"M_SHARE":            {},
	"M_SWAP":             {},
	"M_TRS":              {},
	"M_VIRT":             {},
	"NICE":               {},
	"NLWP":               {},
	"OOM":                {},
	"PERCENT_CPU":        {},
	"PERCENT_CPU_DELAY":  {},
	"PERCENT_IO_DELAY":   {},
	"PERCENT_MEM":        {},
	"PERCENT_NORM_CPU":   {},
	"PERCENT_SWAP_DELAY": {},
	"PGRP":               {},
	"PID":                {},
	"PPID":               {},
	"PRIORITY":           {},
	"PROCESSOR":          {},
	"RBYTES":             {},
	"RCHAR":              {},
	"SCHEDULERPOLICY":    {},
	"SECATTR":            {},
	"SESSION":            {},
	"STARTTIME":          {},
	"STATE":              {},
	"STIME":              {},
	"ST_UID":             {},
	"SYSCR":              {},
	"SYSCW":              {},
	"TGID":               {},
	"TIME":               {},
	"TPGID":              {},
	"TTY":                {},
	"USER":               {},
	"UTIME":              {},
	"WBYTES":             {},
	"WCHAR":              {},
}

type argCursor struct {
	args []string
	pos  int
	argv []string
}

func newArgCursor(name string, args []string) *argCursor {
	return &argCursor{
		args: args,
		pos:  0,
		argv: []string{name},
	}
}

func (c *argCursor) arg() string {
	return c.args[c.pos]
}

func (c *argCursor) matchFlagValue(short string, long string) (string, int, bool, bool) {
	return matchFlagValue(c.args, c.pos, short, long)
}

func (c *argCursor) appendHtopParam(nextI int, short string, value string) {
	if strings.HasPrefix(c.args[c.pos], "--") {
		c.argv = append(c.argv, c.args[c.pos:nextI+1]...)

		return
	}

	c.argv = append(c.argv, short, value)
}

func (c *argCursor) appendBtopParam(short string, long string, value string) {
	if strings.HasPrefix(c.arg(), "--") {
		c.argv = append(c.argv, long, value)

		return
	}

	c.argv = append(c.argv, short, value)
}

func (c *argCursor) appendSpan(nextI int) {
	c.argv = append(c.argv, c.args[c.pos:nextI+1]...)
}

func (c *argCursor) parseTop() ([]string, bool) {
	hasEUser := false
	hasAnyUser := false

	for c.pos < len(c.args) {
		nextI, ok := c.stepTopArgument(&hasEUser, &hasAnyUser)
		if !ok {
			return nil, false
		}

		c.pos = nextI
	}

	return c.argv, true
}

func (c *argCursor) stepTopArgument(hasEUser *bool, hasAnyUser *bool) (int, bool) {
	if matched, nextI := c.consumeTopToggle(); matched {
		return nextI, true
	}

	if matched, nextI, ok := c.consumeTopUser(hasEUser, hasAnyUser); matched {
		if !ok {
			return c.pos, false
		}

		return nextI, true
	}

	if matched, nextI, ok := c.consumeTopParam(); matched {
		if !ok {
			return c.pos, false
		}

		return nextI, true
	}

	return c.pos, false
}

func (c *argCursor) consumeTopToggle() (bool, int) {
	arg := c.arg()
	if isTopToggle(arg) {
		c.argv = append(c.argv, arg)

		return true, c.pos + 1
	}

	return false, c.pos
}

func (c *argCursor) consumeTopUser(hasEUser *bool, hasAnyUser *bool) (bool, int, bool) {
	if val, nextI, matched, ok := c.matchFlagValue("-u", "--filter-only-euser"); matched {
		if !ok || *hasAnyUser || !validTopUser(val) {
			return true, c.pos, false
		}

		*hasEUser = true

		c.appendSpan(nextI)

		return true, nextI + 1, true
	}

	if val, nextI, matched, ok := c.matchFlagValue("-U", "--filter-any-user"); matched {
		if !ok || *hasEUser || !validTopUser(val) {
			return true, c.pos, false
		}

		*hasAnyUser = true

		c.appendSpan(nextI)

		return true, nextI + 1, true
	}

	return false, c.pos, false
}

func (c *argCursor) consumeTopParam() (bool, int, bool) {
	if val, nextI, matched, ok := c.matchFlagValue("-d", "--delay"); matched {
		if !ok || !validTopDelay(val) {
			return true, c.pos, false
		}

		c.appendSpan(nextI)

		return true, nextI + 1, true
	}

	if val, nextI, matched, ok := c.matchFlagValue("-o", "--sort-override"); matched {
		if !ok || !validTopSort(val) {
			return true, c.pos, false
		}

		c.appendSpan(nextI)

		return true, nextI + 1, true
	}

	if handled, nextI, ok := c.consumeTopScale(); handled {
		return handled, nextI, ok
	}

	return c.consumeTopWidth()
}

func (c *argCursor) consumeTopScale() (bool, int, bool) {
	if val, nextI, matched, ok := c.matchFlagValue("-E", "--scale-summary-mem"); matched {
		if !ok || !validTopScaleSummary(val) {
			return true, c.pos, false
		}

		c.appendSpan(nextI)

		return true, nextI + 1, true
	}

	if val, nextI, matched, ok := c.matchFlagValue("-e", "--scale-task-mem"); matched {
		if !ok || !validTopScaleTask(val) {
			return true, c.pos, false
		}

		c.appendSpan(nextI)

		return true, nextI + 1, true
	}

	return false, c.pos, false
}

func (c *argCursor) consumeTopWidth() (bool, int, bool) {
	arg := c.arg()
	if arg == "-w" || arg == "--width" {
		if c.pos+1 < len(c.args) && validTopWidth(c.args[c.pos+1]) {
			c.argv = append(c.argv, arg, c.args[c.pos+1])

			const flagAndValueOffset = 2

			return true, c.pos + flagAndValueOffset, true
		}

		c.argv = append(c.argv, arg)

		return true, c.pos + 1, true
	}

	if val, nextI, matched, ok := c.matchFlagValue("-w", "--width"); matched {
		if !ok || !validTopWidth(val) {
			return true, c.pos, false
		}

		c.appendSpan(nextI)

		return true, nextI + 1, true
	}

	return false, c.pos, false
}

func (c *argCursor) parseHtop() ([]string, bool) {
	for c.pos < len(c.args) {
		nextI, ok := c.stepHtopArgument()
		if !ok {
			return nil, false
		}

		c.pos = nextI
	}

	return c.argv, true
}

func (c *argCursor) stepHtopArgument() (int, bool) {
	if matched, nextI := c.consumeHtopToggle(); matched {
		return nextI, true
	}

	if matched, nextI, ok := c.consumeHtopParam(); matched {
		if !ok {
			return c.pos, false
		}

		return nextI, true
	}

	if matched, nextI, ok := c.consumeHtopView(); matched {
		if !ok {
			return c.pos, false
		}

		return nextI, true
	}

	return c.pos, false
}

func (c *argCursor) consumeHtopToggle() (bool, int) {
	arg := c.arg()
	if isHtopToggle(arg) {
		c.argv = append(c.argv, arg)

		return true, c.pos + 1
	}

	return false, c.pos
}

func (c *argCursor) consumeHtopParam() (bool, int, bool) {
	if val, nextI, matched, ok := c.matchFlagValue("-d", "--delay"); matched {
		if !ok || !validHtopDelay(val) {
			return true, c.pos, false
		}

		c.appendHtopParam(nextI, "-d", val)

		return true, nextI + 1, true
	}

	if val, nextI, matched, ok := c.matchFlagValue("-F", "--filter"); matched {
		if !ok || !isSafeFilterText(val) {
			return true, c.pos, false
		}

		c.appendHtopParam(nextI, "-F", val)

		return true, nextI + 1, true
	}

	return c.consumeHtopFilterUser()
}

func (c *argCursor) consumeHtopFilterUser() (bool, int, bool) {
	if val, nextI, matched, ok := c.matchFlagValue("-u", "--user"); matched {
		if !ok || !validUsernameOrUID(val) {
			return true, c.pos, false
		}

		c.appendHtopParam(nextI, "-u", val)

		return true, nextI + 1, true
	}

	if val, nextI, matched, ok := c.matchFlagValue("-s", "--sort-key"); matched {
		if !ok || !validHtopSort(val) {
			return true, c.pos, false
		}

		c.appendHtopParam(nextI, "-s", val)

		return true, nextI + 1, true
	}

	return false, c.pos, false
}

func (c *argCursor) consumeHtopView() (bool, int, bool) {
	if handled, nextI, ok := c.consumeHtopTree(); handled {
		if !ok {
			return true, c.pos, false
		}

		return true, nextI, true
	}

	if handled, nextI, ok := c.consumeHtopHighlight(); handled {
		if !ok {
			return true, c.pos, false
		}

		return true, nextI, true
	}

	return false, c.pos, false
}

func (c *argCursor) consumeHtopTree() (bool, int, bool) {
	arg := c.arg()
	if arg == "-t" || arg == "--tree" {
		c.argv = append(c.argv, arg)

		return true, c.pos + 1, true
	}

	if strings.HasPrefix(arg, "-t=") {
		return true, c.pos, false
	}

	if val, ok := strings.CutPrefix(arg, "-t"); ok {
		if !validTreeMode(val) {
			return true, c.pos, false
		}

		c.argv = append(c.argv, arg)

		return true, c.pos + 1, true
	}

	if val, ok := strings.CutPrefix(arg, "--tree="); ok {
		if !validTreeMode(val) {
			return true, c.pos, false
		}

		c.argv = append(c.argv, arg)

		return true, c.pos + 1, true
	}

	return false, c.pos, false
}

func (c *argCursor) consumeHtopHighlight() (bool, int, bool) {
	arg := c.arg()
	if arg == "-H" || arg == "--highlight-changes" {
		if c.pos+1 < len(c.args) && isPositiveInt(c.args[c.pos+1]) {
			c.argv = append(c.argv, arg, c.args[c.pos+1])

			const flagAndValueOffset = 2

			return true, c.pos + flagAndValueOffset, true
		}

		c.argv = append(c.argv, arg)

		return true, c.pos + 1, true
	}

	if strings.HasPrefix(arg, "-H=") {
		return true, c.pos, false
	}

	if val, ok := strings.CutPrefix(arg, "-H"); ok {
		if !isPositiveInt(val) {
			return true, c.pos, false
		}

		c.argv = append(c.argv, arg)

		return true, c.pos + 1, true
	}

	if val, ok := strings.CutPrefix(arg, "--highlight-changes="); ok {
		if !isPositiveInt(val) {
			return true, c.pos, false
		}

		c.argv = append(c.argv, arg)

		return true, c.pos + 1, true
	}

	return false, c.pos, false
}

func (c *argCursor) parseBtop() ([]string, bool) {
	for c.pos < len(c.args) {
		nextI, ok := c.stepBtopArgument()
		if !ok {
			return nil, false
		}

		c.pos = nextI
	}

	return c.argv, true
}

func (c *argCursor) stepBtopArgument() (int, bool) {
	arg := c.arg()
	if isBtopToggle(arg) {
		c.argv = append(c.argv, arg)

		return c.pos + 1, true
	}

	if val, nextI, matched, ok := c.matchFlagValue("-p", "--preset"); matched {
		if !ok || !validPreset(val) {
			return c.pos, false
		}

		c.appendBtopParam("-p", "--preset", val)

		return nextI + 1, true
	}

	if val, nextI, matched, ok := c.matchFlagValue("-f", "--filter"); matched {
		if !ok || !isSafeFilterText(val) {
			return c.pos, false
		}

		c.appendBtopParam("-f", "--filter", val)

		return nextI + 1, true
	}

	if val, nextI, matched, ok := c.matchFlagValue("-u", "--update"); matched {
		if !ok || !validUpdateRate(val) {
			return c.pos, false
		}

		c.appendBtopParam("-u", "--update", val)

		return nextI + 1, true
	}

	return c.pos, false
}

func validHtopSort(sortField string) bool {
	_, ok := validHtopSortFields[sortField]

	return ok
}

func prepareMonitor(observed model.Launch, name string) (model.Launch, Reason) {
	rawArgs, ok := cleanArguments(observed.Arguments)
	if !ok {
		return observed, ReasonUnsafeArguments
	}

	if len(rawArgs) == 1 {
		return restartLaunch(observed, []string{name}), ReasonMonitorRestart
	}

	cursor := newArgCursor(name, rawArgs[1:])

	var argv []string

	switch name {
	case "top":
		argv, ok = cursor.parseTop()
	case "htop":
		argv, ok = cursor.parseHtop()
	case "btop":
		argv, ok = cursor.parseBtop()
	default:
		return observed, ReasonUnsupportedApplication
	}

	if !ok {
		return observed, ReasonUnsafeArguments
	}

	return restartLaunch(observed, argv), ReasonMonitorRestart
}

func isTopToggle(arg string) bool {
	return arg == "-c" || arg == "--cmdline-toggle" ||
		arg == "-i" || arg == "--idle-toggle" ||
		arg == "-H" || arg == "--threads-show" ||
		arg == "-1" || arg == "--single-cpu-toggle" ||
		arg == "-S" || arg == "--accum-time-toggle" ||
		arg == "-s" || arg == "--secure-mode"
}

func validTopWidth(width string) bool {
	n, err := strconv.Atoi(width)

	return err == nil && n >= 1 && n <= 512
}

func validTopDelay(delay string) bool {
	f, err := strconv.ParseFloat(delay, 64)

	return err == nil && f > 0 && f <= 3600
}

func validTopUser(user string) bool {
	target := strings.TrimPrefix(user, "!")

	return validUsernameOrUID(target)
}

func validTopSort(sortField string) bool {
	field := strings.TrimPrefix(strings.TrimPrefix(sortField, "+"), "-")
	_, ok := validTopSortFields[field]

	return ok
}

func validTopScaleSummary(scale string) bool {
	if len(scale) != 1 {
		return false
	}

	return strings.ContainsRune("kmgtpeKMGTPE", rune(scale[0]))
}

func validTopScaleTask(scale string) bool {
	if len(scale) != 1 {
		return false
	}

	return strings.ContainsRune("kmgtpKMGTP", rune(scale[0]))
}

func isHtopToggle(arg string) bool {
	return arg == "-C" || arg == "--no-color" ||
		arg == "-M" || arg == "--no-mouse" ||
		arg == "-U" || arg == "--no-unicode" ||
		arg == "--no-function-bar" ||
		arg == "--no-meters" ||
		arg == "--readonly"
}

func validHtopDelay(delay string) bool {
	n, err := strconv.Atoi(delay)

	return err == nil && n > 0 && n <= 36000
}

func isBtopToggle(arg string) bool {
	return arg == "-l" || arg == "--low-color" ||
		arg == "-t" || arg == "--tty" ||
		arg == "--no-tty" ||
		arg == "--force-utf"
}

func matchFlagValue(args []string, i int, short string, long string) (string, int, bool, bool) {
	arg := args[i]

	if arg == short || (long != "" && arg == long) {
		if i+1 >= len(args) {
			return "", i, true, false
		}

		return args[i+1], i + 1, true, true
	}

	if short != "" {
		if rest, ok := strings.CutPrefix(arg, short+"="); ok {
			return rest, i, true, true
		}

		if strings.HasPrefix(arg, short) && len(arg) > len(short) {
			return strings.TrimPrefix(arg, short), i, true, true
		}
	}

	if long != "" {
		if rest, ok := strings.CutPrefix(arg, long+"="); ok {
			return rest, i, true, true
		}
	}

	return "", i, false, false
}

func isPositiveInt(raw string) bool {
	n, err := strconv.Atoi(raw)

	return err == nil && n > 0 && n <= 1000000
}

func isSafeFilterText(text string) bool {
	if text == "" || len(text) > 256 || text[0] == '-' {
		return false
	}

	for i := range len(text) {
		b := text[i]
		if b < 0x20 || b == 0x7f {
			return false
		}
	}

	return true
}

func validUsernameOrUID(user string) bool {
	if user == "" || len(user) > 32 {
		return false
	}

	for i := range len(user) {
		if !isUserChar(user[i]) {
			return false
		}
	}

	return true
}

func isUserChar(b byte) bool {
	return isAlphaNum(b) || b == '_' || b == '-' || b == '.'
}

func validTreeMode(mode string) bool {
	lower := strings.ToLower(mode)

	return slices.Contains([]string{"classic", "soft", "hard"}, lower)
}

func validPreset(preset string) bool {
	if len(preset) != 1 {
		return false
	}

	return preset[0] >= '0' && preset[0] <= '9'
}

func validUpdateRate(rate string) bool {
	n, err := strconv.Atoi(rate)

	return err == nil && n >= 100 && n <= 60000
}
