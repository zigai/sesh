//go:build linux || darwin

package remote

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/rs/zerolog"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/privatefs"
)

const (
	bridgeInitialFrameCapacity = 256
	BridgeMaxFrameBytes        = 1 << 20
	bridgeHandshakeTimeout     = 5 * time.Second
	bridgeRequestTimeout       = 30 * time.Second
	bridgeMaxConnections       = 8
	bridgeMaxHandshakes        = 2
	bridgeMaxRequests          = 64
)

const (
	MessageTypeAuthRequest     MessageType = "auth_req"
	MessageTypeAuthResponse    MessageType = "auth_resp"
	MessageTypeCatalogRequest  MessageType = "catalog_req"
	MessageTypeCatalogResponse MessageType = "catalog_resp"
	MessageTypeSwitchRequest   MessageType = "switch_req"
	MessageTypeSwitchResponse  MessageType = "switch_resp"
	MessageTypeOpenRequest     MessageType = "open_req"
	MessageTypeOpenResponse    MessageType = "open_resp"
)

var (
	ErrBridgeFrameTooLarge  = errors.New("bridge frame exceeds size limit")
	ErrBridgeInvalidFrame   = errors.New("invalid bridge frame")
	ErrBridgeAuthFailed     = errors.New("bridge authentication failed")
	ErrBridgeSwitchRejected = errors.New("bridge switch rejected")
	ErrBridgeOpenRejected   = errors.New("bridge open rejected")
	ErrBridgeSocketRequired = errors.New("bridge socket path and capability are required")
	ErrBridgeSocketExists   = errors.New("bridge socket path already exists")
)

type BridgeServerConfig struct {
	SocketPath   string
	Token        string
	ExpiresAt    time.Time
	OriginID     string
	OriginLabel  string
	ListSessions func() ([]OriginSession, error)
	OpenTarget   func(OpenTarget) error
	Now          func() time.Time
}

type BridgeServer struct {
	listener     net.Listener
	dir          *privatefs.Dir
	socketPath   string
	socketName   string
	token        string
	expiresAt    time.Time
	originID     string
	originLabel  string
	listSessions func() ([]OriginSession, error)
	openTarget   func(OpenTarget) error
	now          func() time.Time
	//exhaustruct:optional
	switchTarget atomic.Pointer[OriginSession]
	switchNotify chan struct{}
	//exhaustruct:optional
	switchOnce sync.Once
	//exhaustruct:optional
	generation atomic.Uint64
	//exhaustruct:optional
	closed     atomic.Bool
	handshakes chan struct{}
	//exhaustruct:optional
	connectionsMu sync.Mutex
	connections   map[net.Conn]struct{}
	//exhaustruct:optional
	wg sync.WaitGroup
	//exhaustruct:optional
	closeOnce sync.Once
	logger    zerolog.Logger
	closeErr  error
}

type MessageType string

type OriginSession struct {
	ID                  string    `json:"id"`
	Name                string    `json:"name"`
	WindowCount         int       `json:"windowCount"`
	Attached            bool      `json:"attached"`
	AgentTotal          int       `json:"agentTotal"`
	AgentActive         int       `json:"agentActive"`
	AgentWaiting        int       `json:"agentWaiting"`
	TmuxServerPID       int       `json:"tmuxServerPid"`
	TmuxServerStartedAt time.Time `json:"tmuxServerStartedAt"`
	SessionCreatedAt    time.Time `json:"sessionCreatedAt"`
}

type Message struct {
	Type                  MessageType     `json:"type"`
	Token                 string          `json:"token"`
	OK                    bool            `json:"ok"`
	Error                 string          `json:"error"`
	OriginID              string          `json:"originId"`
	OriginLabel           string          `json:"originLabel"`
	CatalogGeneration     uint64          `json:"catalogGeneration"`
	Sessions              []OriginSession `json:"sessions"`
	TargetID              string          `json:"targetId"`
	TargetServerPID       int             `json:"targetServerPid"`
	TargetServerStartedAt time.Time       `json:"targetServerStartedAt"`
	TargetCreatedAt       time.Time       `json:"targetCreatedAt"`
	OpenTarget            string          `json:"openTarget,omitzero"`
	OpenLine              int             `json:"openLine,omitzero"`
	OpenColumn            int             `json:"openColumn,omitzero"`
}

func WriteMessage(writer io.Writer, message Message) error {
	if writer == nil {
		return ErrBridgeInvalidFrame
	}

	if err := validateMessage(message); err != nil {
		return err
	}

	encoded, err := json.Marshal(message)
	if err != nil {
		return oops.In("remote").With("operation", "write_bridge_message").Wrap(err)
	}

	if len(encoded)+1 > BridgeMaxFrameBytes {
		return ErrBridgeFrameTooLarge
	}

	encoded = append(encoded, '\n')

	written, err := writer.Write(encoded)
	if err != nil {
		return oops.In("remote").With("operation", "write_bridge_message").Wrap(err)
	}

	if written != len(encoded) {
		return oops.In("remote").With("operation", "write_bridge_message").Wrap(io.ErrShortWrite)
	}

	return nil
}

func ReadMessage(reader *bufio.Reader) (Message, error) {
	if reader == nil {
		return Message{}, ErrBridgeInvalidFrame
	}

	line, err := readBridgeFrame(reader)
	if err != nil {
		return Message{}, err
	}

	trimmed := bytes.TrimRight(line, "\r\n")
	if len(trimmed) == 0 {
		return Message{}, ErrBridgeInvalidFrame
	}

	message, err := decodeStrict[Message](trimmed)
	if err != nil {
		return Message{}, ErrBridgeInvalidFrame
	}

	if err := validateMessage(message); err != nil {
		return Message{}, err
	}

	return message, nil
}

func StartBridgeServer(ctx context.Context, cfg BridgeServerConfig) (*BridgeServer, error) {
	if cfg.SocketPath == "" || cfg.Token == "" || cfg.ExpiresAt.IsZero() {
		return nil, oops.In("remote").
			With("operation", "new_bridge_server").
			Wrap(ErrBridgeSocketRequired)
	}

	if !validSocketPath(cfg.SocketPath) {
		return nil, oops.In("remote").With("operation", "new_bridge_server").Wrap(ErrUnsafePath)
	}

	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	if !now().Before(cfg.ExpiresAt) {
		return nil, oops.In("remote").
			With("operation", "new_bridge_server").
			Wrap(ErrCapabilityExpired)
	}

	dirPath := filepath.Dir(cfg.SocketPath)

	dir, err := openPrivateDir(dirPath, true)
	if err != nil {
		return nil, oops.In("remote").With("operation", "new_bridge_server").Wrap(err)
	}

	socketName := filepath.Base(cfg.SocketPath)

	if err := refuseExistingSocket(dir, socketName); err != nil {
		_ = dir.Close()

		return nil, oops.In("remote").With("operation", "new_bridge_server").Wrap(err)
	}

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(ctx, "unix", cfg.SocketPath)
	if err != nil {
		_ = dir.Close()

		return nil, oops.In("remote").With("operation", "new_bridge_server").Wrap(err)
	}

	if err := os.Chmod(cfg.SocketPath, privateFileMode); err != nil {
		_ = listener.Close()
		_ = dir.Close()

		return nil, oops.In("remote").With("operation", "new_bridge_server").Wrap(err)
	}

	loggerContext := zerolog.Ctx(ctx).With().
		Str("component", "remote_bridge").
		Str("socket_name", socketName)
	if cfg.OriginID != "" {
		loggerContext = loggerContext.Str("origin_id", cfg.OriginID)
	}

	server := &BridgeServer{
		listener:     listener,
		dir:          dir,
		socketPath:   cfg.SocketPath,
		socketName:   socketName,
		token:        cfg.Token,
		expiresAt:    cfg.ExpiresAt,
		originID:     cfg.OriginID,
		originLabel:  cfg.OriginLabel,
		listSessions: cfg.ListSessions,
		openTarget:   cfg.OpenTarget,
		now:          now,
		switchNotify: make(chan struct{}),
		handshakes:   make(chan struct{}, bridgeMaxHandshakes),
		connections:  make(map[net.Conn]struct{}),
		closeErr:     nil,
		logger:       loggerContext.Logger(),
	}

	server.wg.Add(1)

	go server.serve()

	return server, nil
}

func (server *BridgeServer) SwitchTarget() (OriginSession, bool) {
	target := server.switchTarget.Load()
	if target == nil {
		return OriginSession{
			ID:                  "",
			Name:                "",
			WindowCount:         0,
			Attached:            false,
			AgentTotal:          0,
			AgentActive:         0,
			AgentWaiting:        0,
			TmuxServerPID:       0,
			TmuxServerStartedAt: time.Time{},
			SessionCreatedAt:    time.Time{},
		}, false
	}

	return *target, true
}

func (server *BridgeServer) SwitchRequested() <-chan struct{} {
	return server.switchNotify
}

func (server *BridgeServer) Close() error {
	server.closeOnce.Do(func() {
		server.closed.Store(true)

		if err := server.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			server.closeErr = oops.In("remote").With("operation", "close_bridge_server").Wrap(err)
		}

		server.connectionsMu.Lock()

		for connection := range server.connections {
			if err := connection.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				server.closeErr = errors.Join(
					server.closeErr,
					oops.In("remote").With("operation", "close_bridge_server").Wrap(err),
				)
			}
		}
		server.connectionsMu.Unlock()

		server.wg.Wait()

		if err := server.unlinkOwnedSocket(); err != nil {
			server.closeErr = errors.Join(server.closeErr, err)
		}

		if err := server.dir.Close(); err != nil {
			server.closeErr = errors.Join(server.closeErr, err)
		}
	})

	return server.closeErr
}

func (server *BridgeServer) unlinkOwnedSocket() error {
	var stat unix.Stat_t

	if err := unix.Lstat(server.socketPath, &stat); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}

		return oops.In("remote").With("operation", "unlink_bridge_socket").Wrap(err)
	}

	if stat.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return oops.In("remote").With("operation", "unlink_bridge_socket").Wrap(ErrUnsafePath)
	}

	if int64(stat.Uid) != int64(os.Geteuid()) {
		return oops.In("remote").With("operation", "unlink_bridge_socket").Wrap(ErrUnsafePath)
	}

	return removeFile(server.dir, server.socketName)
}

func (server *BridgeServer) serve() {
	defer server.wg.Done()

	refused := 0

	for {
		connection, err := server.listener.Accept()
		if err != nil {
			if !server.closed.Load() {
				server.logger.Error().
					Str("operation", "accept").
					Str("status", "failed").
					Str("reason", "listener_failed").
					Func(logging.Cause(err)).
					Msg("bridge listener stopped unexpectedly")
			}

			return
		}

		if server.closed.Load() {
			_ = connection.Close()

			continue
		}

		if !server.admit(connection) {
			if refused == 0 {
				server.logger.Warn().
					Str("operation", "accept").
					Str("status", "skipped").
					Str("reason", "capacity").
					Msg("bridge connection refused at capacity")
			}

			refused++

			_ = connection.Close()

			continue
		}

		if refused > 0 {
			server.logger.Info().
				Str("operation", "accept").
				Str("status", "recovered").
				Int("refused", refused).
				Msg("bridge accepting connections again")

			refused = 0
		}

		server.wg.Add(1)

		go func(accepted net.Conn) {
			defer server.wg.Done()

			defer func() {
				_ = accepted.Close()

				server.connectionsMu.Lock()
				delete(server.connections, accepted)
				server.connectionsMu.Unlock()
			}()

			server.handleConnection(accepted)
		}(connection)
	}
}

func (server *BridgeServer) admit(connection net.Conn) bool {
	select {
	case server.handshakes <- struct{}{}:
	default:
		return false
	}

	server.connectionsMu.Lock()
	defer server.connectionsMu.Unlock()

	if server.closed.Load() || len(server.connections) >= bridgeMaxConnections {
		<-server.handshakes

		return false
	}

	server.connections[connection] = struct{}{}

	return true
}

func (server *BridgeServer) handleConnection(connection net.Conn) {
	handshakeHeld := true

	defer func() {
		if handshakeHeld {
			<-server.handshakes
		}

		server.logConnectionPanic(recover())
	}()

	reader := bufio.NewReaderSize(connection, BridgeMaxFrameBytes)

	_ = connection.SetDeadline(time.Now().Add(bridgeHandshakeTimeout))

	authMessage, err := ReadMessage(reader)

	<-server.handshakes

	handshakeHeld = false

	if !server.acceptAuth(connection, authMessage, err) {
		return
	}

	server.serveRequests(connection, reader)
}

func (server *BridgeServer) logConnectionPanic(recovered any) {
	if recovered == nil {
		return
	}

	server.logger.Error().
		Str("operation", "handle_connection").
		Str("status", "failed").
		Str("reason", "panic").
		Func(logging.PanicFields(recovered, debug.Stack())).
		Msg("bridge connection handler panicked")
}

func (server *BridgeServer) acceptAuth(connection net.Conn, message Message, readErr error) bool {
	if readErr != nil {
		server.logger.Warn().
			Str("operation", "bridge_auth").
			Str("status", "rejected").
			Str("reason", bridgeReadFailureReason(readErr)).
			Func(logging.Cause(readErr)).
			Msg("bridge handshake was not received")

		return false
	}

	if message.Type != MessageTypeAuthRequest || !server.authenticated(message.Token) {
		_ = server.reply(connection, nil, Message{
			Type: MessageTypeAuthResponse, Token: "", OK: false, Error: "unauthorized",
			OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
			TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
			OpenTarget: "", OpenLine: 0, OpenColumn: 0,
		})

		return false
	}

	err := server.reply(connection, nil, Message{
		Type: MessageTypeAuthResponse, Token: "", OK: true, Error: "",
		OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
		TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
		OpenTarget: "", OpenLine: 0, OpenColumn: 0,
	})

	return err == nil
}

func (server *BridgeServer) serveRequests(connection net.Conn, reader *bufio.Reader) {
	for range bridgeMaxRequests {
		_ = connection.SetDeadline(time.Now().Add(bridgeRequestTimeout))

		message, err := ReadMessage(reader)
		if err != nil {
			server.logRequestReadFailure(err)

			return
		}

		switch message.Type {
		case MessageTypeCatalogRequest:
			server.handleCatalogRequest(connection)
		case MessageTypeSwitchRequest:
			server.handleSwitchRequest(connection, message)
		case MessageTypeOpenRequest:
			server.handleOpenRequest(connection, message)
		case MessageTypeAuthRequest,
			MessageTypeAuthResponse,
			MessageTypeCatalogResponse,
			MessageTypeSwitchResponse,
			MessageTypeOpenResponse:
			server.logger.Warn().
				Str("operation", "bridge_request").
				Str("status", "rejected").
				Str("reason", "unexpected_message").
				Str("message_type", string(message.Type)).
				Msg("bridge connection closed after an unexpected message")

			return
		}
	}

	server.logger.Warn().
		Str("operation", "bridge_request").
		Str("status", "rejected").
		Str("reason", "request_limit").
		Int("limit", bridgeMaxRequests).
		Msg("bridge connection closed at the request limit")
}

func (server *BridgeServer) logRequestReadFailure(err error) {
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || server.closed.Load() {
		return
	}

	server.logger.Warn().
		Str("operation", "bridge_request").
		Str("status", "rejected").
		Str("reason", bridgeReadFailureReason(err)).
		Func(logging.Cause(err)).
		Msg("bridge connection closed after a failed read")
}

func (server *BridgeServer) authenticated(token string) bool {
	if !server.now().Before(server.expiresAt) {
		return false
	}

	return subtle.ConstantTimeCompare([]byte(server.token), []byte(token)) == 1
}

func (server *BridgeServer) handleCatalogRequest(connection net.Conn) {
	sessions, err := server.listSessions()
	if err != nil {
		_ = server.fail(connection, err, Message{
			Type: MessageTypeCatalogResponse, Token: "", OK: false, Error: "catalog_failed",
			OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
			TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
			OpenTarget: "", OpenLine: 0, OpenColumn: 0,
		})

		return
	}

	generation := server.generation.Add(1)

	_ = server.reply(connection, nil, Message{
		Type: MessageTypeCatalogResponse, Token: "", OK: true, Error: "",
		OriginID: server.originID, OriginLabel: server.originLabel, CatalogGeneration: generation,
		Sessions: sessions, TargetID: "",
		TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
		OpenTarget: "", OpenLine: 0, OpenColumn: 0,
	})
}

func (server *BridgeServer) handleSwitchRequest(connection net.Conn, message Message) {
	if message.TargetID == "" {
		_ = server.reply(connection, nil, Message{
			Type: MessageTypeSwitchResponse, Token: "", OK: false, Error: "empty_target",
			OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
			TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
			OpenTarget: "", OpenLine: 0, OpenColumn: 0,
		})

		return
	}

	if message.CatalogGeneration == 0 || message.CatalogGeneration != server.generation.Load() {
		_ = server.reply(connection, nil, Message{
			Type: MessageTypeSwitchResponse, Token: "", OK: false, Error: "catalog_failed",
			OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
			TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
			OpenTarget: "", OpenLine: 0, OpenColumn: 0,
		})

		return
	}

	sessions, err := server.listSessions()
	if err != nil {
		_ = server.fail(connection, err, Message{
			Type: MessageTypeSwitchResponse, Token: "", OK: false, Error: "catalog_failed",
			OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
			TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
			OpenTarget: "", OpenLine: 0, OpenColumn: 0,
		})

		return
	}

	for _, session := range sessions {
		if session.ID != message.TargetID {
			continue
		}

		if session.TmuxServerPID != message.TargetServerPID ||
			!session.TmuxServerStartedAt.Equal(message.TargetServerStartedAt) ||
			!session.SessionCreatedAt.Equal(message.TargetCreatedAt) {
			_ = server.reply(connection, nil, Message{
				Type:                  MessageTypeSwitchResponse,
				Token:                 "",
				OK:                    false,
				Error:                 "target_changed",
				OriginID:              "",
				OriginLabel:           "",
				CatalogGeneration:     0,
				Sessions:              nil,
				TargetID:              "",
				TargetServerPID:       0,
				TargetServerStartedAt: time.Time{},
				TargetCreatedAt:       time.Time{},
				OpenTarget:            "",
				OpenLine:              0,
				OpenColumn:            0,
			})

			return
		}

		target := session
		server.switchTarget.Store(&target)
		server.switchOnce.Do(func() { close(server.switchNotify) })

		_ = server.reply(connection, nil, Message{
			Type: MessageTypeSwitchResponse, Token: "", OK: true, Error: "",
			OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
			TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
			OpenTarget: "", OpenLine: 0, OpenColumn: 0,
		})

		return
	}

	_ = server.reply(connection, nil, Message{
		Type: MessageTypeSwitchResponse, Token: "", OK: false, Error: "unknown_target",
		OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
		TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
		OpenTarget: "", OpenLine: 0, OpenColumn: 0,
	})
}

func (server *BridgeServer) handleOpenRequest(connection net.Conn, message Message) {
	target := OpenTarget{
		Target: message.OpenTarget,
		Line:   message.OpenLine,
		Column: message.OpenColumn,
	}
	if err := ValidateOpenTarget(target); err != nil {
		_ = server.reply(connection, err, Message{
			Type: MessageTypeOpenResponse, Token: "", OK: false, Error: "invalid_request",
			OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
			TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
			OpenTarget: "", OpenLine: 0, OpenColumn: 0,
		})

		return
	}

	if server.openTarget == nil {
		_ = server.reply(connection, nil, Message{
			Type: MessageTypeOpenResponse, Token: "", OK: false, Error: "open_unsupported",
			OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
			TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
			OpenTarget: "", OpenLine: 0, OpenColumn: 0,
		})

		return
	}

	if err := server.openTarget(target); err != nil {
		_ = server.fail(connection, err, Message{
			Type: MessageTypeOpenResponse, Token: "", OK: false, Error: "open_rejected",
			OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
			TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
			OpenTarget: "", OpenLine: 0, OpenColumn: 0,
		})

		return
	}

	_ = server.reply(connection, nil, Message{
		Type: MessageTypeOpenResponse, Token: "", OK: true, Error: "",
		OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
		TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
		OpenTarget: "", OpenLine: 0, OpenColumn: 0,
	})
}

func (server *BridgeServer) reply(connection net.Conn, cause error, message Message) error {
	if !message.OK {
		server.logger.Warn().
			Str("operation", bridgeOperation(message.Type)).
			Str("status", "rejected").
			Str("reason", message.Error).
			Func(logging.Cause(cause)).
			Msg("bridge request rejected")
	}

	return server.deliver(connection, message)
}

func (server *BridgeServer) fail(connection net.Conn, cause error, message Message) error {
	server.logger.Error().
		Str("operation", bridgeOperation(message.Type)).
		Str("status", "failed").
		Str("reason", message.Error).
		Func(logging.Cause(cause)).
		Msg("bridge request failed")

	return server.deliver(connection, message)
}

func (server *BridgeServer) deliver(connection net.Conn, message Message) error {
	err := WriteMessage(connection, message)
	if err != nil {
		server.logger.Warn().
			Str("operation", bridgeOperation(message.Type)).
			Str("status", "failed").
			Str("reason", "write_failed").
			Func(logging.Cause(err)).
			Msg("bridge response was not delivered")
	}

	return err
}

func bridgeOperation(messageType MessageType) string {
	switch messageType {
	case MessageTypeAuthRequest, MessageTypeAuthResponse:
		return "bridge_auth"
	case MessageTypeCatalogRequest, MessageTypeCatalogResponse:
		return "bridge_catalog"
	case MessageTypeSwitchRequest, MessageTypeSwitchResponse:
		return "bridge_switch"
	case MessageTypeOpenRequest, MessageTypeOpenResponse:
		return "bridge_open"
	default:
		return "bridge_request"
	}
}

func bridgeReadFailureReason(err error) string {
	switch {
	case errors.Is(err, ErrBridgeFrameTooLarge):
		return "frame_too_large"
	case errors.Is(err, ErrBridgeInvalidFrame):
		return "invalid_frame"
	case errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	case errors.Is(err, io.EOF):
		return "closed"
	default:
		return "read_failed"
	}
}

func validateMessage(message Message) error {
	switch message.Type {
	case MessageTypeAuthRequest,
		MessageTypeAuthResponse,
		MessageTypeCatalogRequest,
		MessageTypeCatalogResponse,
		MessageTypeSwitchRequest,
		MessageTypeSwitchResponse,
		MessageTypeOpenRequest,
		MessageTypeOpenResponse:
	default:
		return ErrBridgeInvalidFrame
	}

	if err := validateMessageText(message); err != nil {
		return err
	}

	if message.Type == MessageTypeOpenRequest {
		if err := ValidateOpenTarget(OpenTarget{
			Target: message.OpenTarget,
			Line:   message.OpenLine,
			Column: message.OpenColumn,
		}); err != nil {
			return err
		}
	}

	return validateMessageSessions(message.Sessions)
}

func validateMessageText(message Message) error {
	if !ValidText(message.Token) || !ValidText(message.Error) ||
		!ValidIdentifier(message.OriginID) && message.OriginID != "" ||
		!ValidText(message.OriginLabel) || !ValidText(message.TargetID) ||
		!ValidText(message.OpenTarget) || message.OpenLine < 0 || message.OpenColumn < 0 {
		return ErrBridgeInvalidFrame
	}

	if message.Error != "" && !validBridgeErrorCode(message.Error) {
		return ErrBridgeInvalidFrame
	}

	return nil
}

func validateMessageSessions(sessions []OriginSession) error {
	if len(sessions) > MaxSessions {
		return ErrBridgeInvalidFrame
	}

	for _, session := range sessions {
		if !ValidIdentifier(session.ID) || !ValidIdentifier(session.Name) ||
			session.WindowCount < 0 || session.AgentTotal < 0 ||
			session.AgentActive < 0 || session.AgentWaiting < 0 {
			return ErrBridgeInvalidFrame
		}
	}

	return nil
}

func validBridgeErrorCode(code string) bool {
	switch code {
	case "unauthorized",
		"empty_target",
		"unknown_target",
		"catalog_failed",
		"switch_rejected",
		"open_rejected",
		"open_unsupported",
		"target_changed",
		"busy",
		"invalid_request":
		return true
	default:
		return false
	}
}

func readBridgeFrame(reader *bufio.Reader) ([]byte, error) {
	frame := make([]byte, 0, bridgeInitialFrameCapacity)

	for {
		part, err := reader.ReadSlice('\n')
		if len(part) > BridgeMaxFrameBytes-len(frame) {
			return nil, ErrBridgeFrameTooLarge
		}

		frame = append(frame, part...)

		if err == nil {
			return frame, nil
		}

		if len(frame) >= BridgeMaxFrameBytes {
			return nil, ErrBridgeFrameTooLarge
		}

		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}

		if errors.Is(err, io.EOF) && len(frame) > 0 {
			return nil, ErrBridgeInvalidFrame
		}

		return nil, oops.In("remote").With("operation", "read_bridge_frame").Wrap(err)
	}
}

func refuseExistingSocket(dir *privatefs.Dir, name string) error {
	if !filepath.IsAbs(name) && filepath.Base(name) == name && name != "." && name != ".." {
		names, err := dir.Names()
		if err != nil {
			return oops.In("remote").With("operation", "refuse_existing_socket").Wrap(err)
		}

		if slices.Contains(names, name) {
			return oops.In("remote").
				With("operation", "refuse_existing_socket").
				With("socket_name", name).
				Wrap(ErrBridgeSocketExists)
		}

		return nil
	}

	return oops.In("remote").With("operation", "refuse_existing_socket").Wrap(ErrUnsafePath)
}
