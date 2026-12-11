//go:build linux || darwin

package remote

import (
	"context"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/logging"
)

const remoteOpenWaitDelay = 250 * time.Millisecond

type OpenTarget struct {
	Target string `json:"target"`
	Line   int    `json:"line,omitzero"`
	Column int    `json:"column,omitzero"`
}

func ValidateOpenTarget(target OpenTarget) error {
	if !ValidText(target.Target) || target.Target == "" {
		return ErrBridgeInvalidFrame
	}

	if target.Line < 0 || target.Column < 0 || (target.Column > 0 && target.Line == 0) {
		return ErrBridgeInvalidFrame
	}

	if isWebURL(target.Target) {
		return nil
	}

	if !strings.HasPrefix(target.Target, "/") && !strings.HasPrefix(target.Target, "~/") {
		return ErrBridgeInvalidFrame
	}

	return nil
}

func FormatSFTPURL(host string, remotePath string) (string, error) {
	user, hostPart, ok := parseRemoteDestination(host)
	if !ok || !strings.HasPrefix(remotePath, "/") || !ValidText(remotePath) {
		return "", ErrBridgeInvalidFrame
	}

	var userinfo *url.Userinfo
	if user != "" {
		userinfo = url.User(user)
	}

	urlHost := hostPart
	if strings.Contains(urlHost, ":") {
		urlHost = "[" + urlHost + "]"
	}

	uri := url.URL{
		Scheme:      "sftp",
		Opaque:      "",
		User:        userinfo,
		Host:        urlHost,
		Path:        remotePath,
		RawPath:     "",
		OmitHost:    false,
		ForceQuery:  false,
		RawQuery:    "",
		Fragment:    "",
		RawFragment: "",
	}

	return uri.String(), nil
}

func OpenCommand(
	host string,
	target OpenTarget,
	lookPath func(string) (string, error),
) (string, []string, error) {
	if err := ValidateOpenTarget(target); err != nil {
		return "", nil, err
	}

	if isWebURL(target.Target) {
		return "xdg-open", []string{target.Target}, nil
	}

	if !validRemoteHost(host) {
		return "", nil, ErrBridgeInvalidFrame
	}

	if lookPath == nil {
		lookPath = exec.LookPath
	}

	if opener, err := lookPath("open-remote"); err == nil && opener != "" {
		args := []string{host, target.Target}
		if target.Line > 0 {
			args = append(args, strconv.Itoa(target.Line))
			if target.Column > 0 {
				args = append(args, strconv.Itoa(target.Column))
			}
		}

		return opener, args, nil
	}

	if !strings.HasPrefix(target.Target, "/") {
		return "", nil, ErrBridgeInvalidFrame
	}

	sftpURI, err := FormatSFTPURL(host, target.Target)
	if err != nil {
		return "", nil, err
	}

	return "xdg-open", []string{sftpURI}, nil
}

func OpenRemoteTarget(ctx context.Context, host string, target OpenTarget) error {
	program, args, err := OpenCommand(host, target, exec.LookPath)
	if err != nil {
		return oops.In("remote").With("operation", "open_remote_target").Wrap(err)
	}

	command := exec.CommandContext(context.WithoutCancel(ctx), program, args...)

	command.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1", "GIT_TERMINAL_PROMPT=0")
	command.WaitDelay = remoteOpenWaitDelay

	if err := command.Start(); err != nil {
		return oops.In("remote").
			With("operation", "open_remote_target").
			With("command", filepath.Base(program)).
			Wrap(err)
	}

	logger := *zerolog.Ctx(ctx)

	go func() {
		if err := command.Wait(); err != nil {
			logger.Warn().
				Str("component", "remote").
				Str("operation", "open_target").
				Str("status", "degraded").
				Str("command", filepath.Base(program)).
				Func(logging.Cause(err)).
				Msg("remote opener exited with an error")
		}
	}()

	return nil
}

func isWebURL(value string) bool {
	return strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://")
}

func validRemoteHost(destination string) bool {
	_, _, ok := parseRemoteDestination(destination)

	return ok
}

func parseRemoteDestination(destination string) (string, string, bool) {
	if destination == "" || !ValidText(destination) || strings.HasPrefix(destination, "-") {
		return "", "", false
	}

	user := ""
	host := destination

	if parsedUser, parsedHost, hasAt := strings.CutLast(destination, "@"); hasAt {
		user = parsedUser
		host = parsedHost

		if !validRemoteUser(user) {
			return "", "", false
		}
	}

	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		unbracketed := host[1 : len(host)-1]
		if !validIPv6Host(unbracketed) {
			return "", "", false
		}

		return user, unbracketed, true
	}

	if strings.Contains(host, ":") {
		if !validIPv6Host(host) {
			return "", "", false
		}

		return user, host, true
	}

	if !validHostname(host) {
		return "", "", false
	}

	return user, host, true
}

func validRemoteUser(user string) bool {
	if user == "" || strings.HasPrefix(user, "-") {
		return false
	}

	for _, r := range user {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '-', r == '_':
		default:
			return false
		}
	}

	return true
}

func validIPv6Host(host string) bool {
	addr, err := netip.ParseAddr(host)

	return err == nil && addr.Is6()
}

func validHostname(host string) bool {
	if host == "" || strings.HasPrefix(host, "-") {
		return false
	}

	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '-', r == '_':
		default:
			return false
		}
	}

	return true
}
