//go:build linux || darwin

package remote

import (
	"errors"
	"io/fs"
	"os"

	"github.com/spf13/cobra"
	"github.com/zigai/aht/v2/pkg/history"
	"github.com/zigai/aht/v2/pkg/registry"

	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/remote"
)

func runRemotePeerReport(cmd *cobra.Command, _ []string) error {
	payload, err := readRemoteInput(cmd.InOrStdin(), remote.MaxActionBytes)
	if err != nil {
		return err
	}

	request, err := remote.DecodeReportRequest(payload)
	if err != nil {
		return cliError("decode_remote_report_request", err)
	}

	if _, err := os.Stat(request.SessionPath); errors.Is(err, fs.ErrNotExist) {
		return cliError(
			"write_remote_report_result",
			remote.WriteReportResult(cmd.OutOrStdout(), remote.ReportResult{Text: ""}),
		)
	}

	catalog := history.Catalog{
		Sources: []history.Source{
			{Harness: registry.Harness(request.Harness), Path: request.SessionPath},
		},
		IndexPath: "",
		Progress:  nil,
	}

	message, _, err := catalog.LastMessage(
		clibase.CommandContext(cmd),
		request.SessionID,
		"assistant",
	)
	if err != nil {
		return cliError("read_remote_last_report", err)
	}

	return cliError(
		"write_remote_report_result",
		remote.WriteReportResult(cmd.OutOrStdout(), remote.ReportResult{Text: message.Text}),
	)
}
