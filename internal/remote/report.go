//go:build linux || darwin

package remote

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"strings"

	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/config"
)

type ReportRequest struct {
	Version     int    `json:"version"`
	Harness     string `json:"harness"`
	SessionID   string `json:"sessionId"`
	SessionPath string `json:"sessionPath"`
}

type ReportResult struct {
	Text string `json:"text"`
}

func ValidateReportRequest(request ReportRequest) error {
	if request.Version != ProtocolVersion ||
		!ValidIdentifier(request.Harness) ||
		!ValidIdentifier(request.SessionID) ||
		!ValidText(request.SessionPath) ||
		!strings.HasPrefix(request.SessionPath, "/") {
		return ErrInvalidFrame
	}

	return nil
}

func EncodeReportRequest(request ReportRequest) ([]byte, error) {
	if err := ValidateReportRequest(request); err != nil {
		return nil, oops.In("remote").With("operation", "encode_report_request").Wrap(err)
	}

	encoded, err := json.Marshal(request)
	if err != nil {
		return nil, oops.In("remote").With("operation", "encode_report_request").Wrap(err)
	}

	if len(encoded) > MaxActionBytes {
		return nil, oops.In("remote").
			With("operation", "encode_report_request").
			Wrap(ErrFrameTooLarge)
	}

	return encoded, nil
}

func DecodeReportRequest(payload []byte) (ReportRequest, error) {
	if len(payload) == 0 || len(payload) > MaxActionBytes {
		return ReportRequest{}, ErrInvalidFrame
	}

	request, err := decodeStrict[ReportRequest](bytes.TrimSpace(payload))
	if err != nil {
		return ReportRequest{}, err
	}

	return request, ValidateReportRequest(request)
}

func WriteReportResult(writer io.Writer, result ReportResult) error {
	if writer == nil {
		return ErrInvalidFrame
	}

	encoded, err := json.Marshal(result)
	if err != nil {
		return oops.In("remote").With("operation", "write_report_result").Wrap(err)
	}

	if len(encoded)+1 > MaxResultBytes {
		return oops.In("remote").With("operation", "write_report_result").Wrap(ErrFrameTooLarge)
	}

	encoded = append(encoded, '\n')
	if _, err := writer.Write(encoded); err != nil {
		return oops.In("remote").With("operation", "write_report_result").Wrap(err)
	}

	return nil
}

func DecodeReportResult(payload []byte) (ReportResult, error) {
	if len(payload) == 0 || len(payload) > MaxResultBytes {
		return ReportResult{}, ErrInvalidFrame
	}

	result, err := decodeStrict[ReportResult](bytes.TrimSpace(payload))
	if err != nil {
		return ReportResult{}, err
	}

	return result, nil
}

func FetchPeerReport(
	ctx context.Context,
	cfg config.RemoteConfig,
	connection config.RemoteConnectionConfig,
	request ReportRequest,
) (string, error) {
	if !cfg.Enabled {
		return "", oops.In("remote").With("operation", "fetch_peer_report").Wrap(ErrRemoteDisabled)
	}

	payload, err := EncodeReportRequest(request)
	if err != nil {
		return "", oops.In("remote").With("operation", "fetch_peer_report").Wrap(err)
	}

	reportCtx, cancel := context.WithTimeout(
		ctx,
		ParsedDuration(cfg.ActionTimeout, defaultAction),
	)
	defer cancel()

	command, err := NewSSHCommand(reportCtx, cfg, connection, SSHCommandOptions{
		Interactive: false, Forward: nil, Command: nil,
	}, PeerEntryPoint(connection, ChannelReport)...)
	if err != nil {
		return "", oops.In("remote").With("operation", "fetch_peer_report").Wrap(err)
	}

	command.Stdin = bytes.NewReader(payload)
	diagnostics := NewDiagnosticsBuffer(maxDiagnosticsBytes)
	command.Stderr = diagnostics

	stdout, err := command.StdoutPipe()
	if err != nil {
		return "", oops.In("remote").With("operation", "fetch_peer_report").Wrap(err)
	}

	if err := command.Start(); err != nil {
		return "", oops.In("remote").With("operation", "fetch_peer_report").Wrap(err)
	}

	output, readErr := io.ReadAll(io.LimitReader(stdout, MaxResultBytes+1))
	if len(output) > MaxResultBytes {
		cancel()

		_ = command.Wait()

		return "", oops.In("remote").With("operation", "fetch_peer_report").Wrap(ErrFrameTooLarge)
	}

	runErr := command.Wait()

	if readErr != nil {
		return "", oops.In("remote").With("operation", "fetch_peer_report").Wrap(readErr)
	}

	if runErr != nil {
		cause := ClassifySSHFailure(reportCtx.Err(), diagnostics.String())

		return "", errors.Join(
			cause,
			oops.In("remote").With("operation", "fetch_peer_report").Wrap(runErr),
		)
	}

	result, err := DecodeReportResult(output)
	if err != nil {
		return "", oops.In("remote").With("operation", "fetch_peer_report").Wrap(err)
	}

	return result.Text, nil
}
