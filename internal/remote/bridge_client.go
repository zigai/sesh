//go:build linux || darwin

package remote

import (
	"bufio"
	"context"
	"net"
	"time"

	"github.com/samber/oops"
)

const bridgeClientTimeout = 2 * time.Second

type BridgeCatalog struct {
	OriginID          string
	OriginLabel       string
	CatalogGeneration uint64
	Sessions          []OriginSession
}

type BridgeClient struct {
	SocketPath string
	Token      string
	Timeout    time.Duration
}

func NewBridgeClient(socketPath string, token string) *BridgeClient {
	return &BridgeClient{SocketPath: socketPath, Token: token, Timeout: bridgeClientTimeout}
}

func (client *BridgeClient) FetchCatalog(ctx context.Context) (BridgeCatalog, error) {
	response, err := client.exchange(ctx, Message{
		Type: MessageTypeCatalogRequest, Token: "", OK: false, Error: "",
		OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
		TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
		OpenTarget: "", OpenLine: 0, OpenColumn: 0,
	})
	if err != nil {
		return BridgeCatalog{}, oops.In("remote").With("operation", "get_catalog").Wrap(err)
	}

	if response.Type != MessageTypeCatalogResponse || !response.OK {
		return BridgeCatalog{}, oops.In("remote").
			With("operation", "get_catalog").
			With("reason", response.Error).
			Wrap(ErrBridgeInvalidFrame)
	}

	return BridgeCatalog{
		OriginID:          response.OriginID,
		OriginLabel:       response.OriginLabel,
		CatalogGeneration: response.CatalogGeneration,
		Sessions:          response.Sessions,
	}, nil
}

func (client *BridgeClient) RequestSwitch(
	ctx context.Context,
	catalogGeneration uint64,
	target OriginSession,
) error {
	response, err := client.exchange(ctx, Message{
		Type:                  MessageTypeSwitchRequest,
		Token:                 "",
		OK:                    false,
		Error:                 "",
		OriginID:              "",
		OriginLabel:           "",
		CatalogGeneration:     catalogGeneration,
		Sessions:              nil,
		TargetID:              target.ID,
		TargetServerPID:       target.TmuxServerPID,
		TargetServerStartedAt: target.TmuxServerStartedAt,
		TargetCreatedAt:       target.SessionCreatedAt,
		OpenTarget:            "",
		OpenLine:              0,
		OpenColumn:            0,
	})
	if err != nil {
		return oops.In("remote").With("operation", "request_switch").Wrap(err)
	}

	if response.Type != MessageTypeSwitchResponse || !response.OK {
		return oops.In("remote").
			With("operation", "request_switch").
			With("reason", response.Error).
			Wrap(ErrBridgeSwitchRejected)
	}

	return nil
}

func (client *BridgeClient) RequestOpen(ctx context.Context, target OpenTarget) error {
	if err := ValidateOpenTarget(target); err != nil {
		return oops.In("remote").With("operation", "request_open").Wrap(err)
	}

	response, err := client.exchange(ctx, Message{
		Type:                  MessageTypeOpenRequest,
		Token:                 "",
		OK:                    false,
		Error:                 "",
		OriginID:              "",
		OriginLabel:           "",
		CatalogGeneration:     0,
		Sessions:              nil,
		TargetID:              "",
		TargetServerPID:       0,
		TargetServerStartedAt: time.Time{},
		TargetCreatedAt:       time.Time{},
		OpenTarget:            target.Target,
		OpenLine:              target.Line,
		OpenColumn:            target.Column,
	})
	if err != nil {
		return oops.In("remote").With("operation", "request_open").Wrap(err)
	}

	if response.Type != MessageTypeOpenResponse || !response.OK {
		return oops.In("remote").
			With("operation", "request_open").
			With("reason", response.Error).
			Wrap(ErrBridgeOpenRejected)
	}

	return nil
}

func (client *BridgeClient) exchange(parent context.Context, request Message) (Message, error) {
	if client == nil || client.SocketPath == "" || client.Token == "" {
		return Message{}, oops.In("remote").
			With("operation", "bridge_exchange").
			Wrap(ErrBridgeSocketRequired)
	}

	ctx, cancel := context.WithTimeout(
		parent,
		positiveDuration(client.Timeout, bridgeClientTimeout),
	)
	defer cancel()

	var dialer net.Dialer

	connection, err := dialer.DialContext(ctx, "unix", client.SocketPath)
	if err != nil {
		return Message{}, oops.In("remote").With("operation", "bridge_exchange").Wrap(err)
	}
	defer func() { _ = connection.Close() }()

	if deadline, ok := ctx.Deadline(); ok {
		if err := connection.SetDeadline(deadline); err != nil {
			return Message{}, oops.In("remote").With("operation", "bridge_exchange").Wrap(err)
		}
	}

	interrupted := make(chan struct{})

	stop := context.AfterFunc(ctx, func() {
		_ = connection.Close()

		close(interrupted)
	})

	defer func() {
		if !stop() {
			<-interrupted
		}
	}()

	reader := bufio.NewReaderSize(connection, BridgeMaxFrameBytes)

	if err := authenticateBridge(connection, reader, client.Token); err != nil {
		return Message{}, err
	}

	if err := WriteMessage(connection, request); err != nil {
		return Message{}, oops.In("remote").With("operation", "bridge_exchange").Wrap(err)
	}

	response, err := ReadMessage(reader)
	if err != nil {
		if ctx.Err() != nil {
			return Message{}, oops.In("remote").With("operation", "bridge_exchange").Wrap(ctx.Err())
		}

		return Message{}, oops.In("remote").With("operation", "bridge_exchange").Wrap(err)
	}

	return response, nil
}

func authenticateBridge(connection net.Conn, reader *bufio.Reader, token string) error {
	if err := WriteMessage(connection, Message{
		Type: MessageTypeAuthRequest, Token: token, OK: false, Error: "",
		OriginID: "", OriginLabel: "", CatalogGeneration: 0, Sessions: nil, TargetID: "",
		TargetServerPID: 0, TargetServerStartedAt: time.Time{}, TargetCreatedAt: time.Time{},
		OpenTarget: "", OpenLine: 0, OpenColumn: 0,
	}); err != nil {
		return oops.In("remote").With("operation", "authenticate_bridge").Wrap(err)
	}

	authResponse, err := ReadMessage(reader)
	if err != nil {
		return oops.In("remote").With("operation", "authenticate_bridge").Wrap(err)
	}

	if authResponse.Type != MessageTypeAuthResponse || !authResponse.OK {
		return oops.In("remote").With("operation", "authenticate_bridge").Wrap(ErrBridgeAuthFailed)
	}

	return nil
}
