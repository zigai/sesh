//go:build linux || darwin

package remote

import (
	"github.com/spf13/cobra"

	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/remote"
)

func newRemoteOpenCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "open <target>",
		Short: "Ask the origin machine to open a file path or URL over the reverse bridge",
		Args:  clibase.UsageArgs(cobra.ExactArgs(1)),
		Annotations: map[string]string{
			clibase.AnnotationLiveIO:    "true",
			clibase.AnnotationOperation: "remote_open",
		},
		RunE: runRemoteOpen,
	}
	cmd.Flags().String("client", "", "Tmux client name or TTY attached through an origin bridge")
	cmd.Flags().Int("line", 0, "Optional 1-based line number for file targets")
	cmd.Flags().Int("column", 0, "Optional 1-based column number for file targets")

	return cmd
}

func runRemoteOpen(cmd *cobra.Command, args []string) error {
	ctx := clibase.CommandContext(cmd)
	clientName, _ := cmd.Flags().GetString("client")
	line, _ := cmd.Flags().GetInt("line")
	column, _ := cmd.Flags().GetInt("column")

	target := remote.OpenTarget{
		Target: args[0],
		Line:   line,
		Column: column,
	}
	if err := remote.ValidateOpenTarget(target); err != nil {
		return cliError("validate_remote_open_target", err)
	}

	workspace, err := clibase.ResolveWorkspace(ctx, cmd)
	if err != nil {
		return err
	}

	bridgeClient, err := resolveOriginBridgeClient(ctx, workspace.Socket, clientName)
	if err != nil {
		return err
	}

	return cliError("request_origin_open", bridgeClient.RequestOpen(ctx, target))
}
