package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/spf13/cobra"

	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/setup"
)

const (
	defaultServiceFinalSaveDeadline = 20 * time.Second
	defaultTmuxProbeTimeout         = 5 * time.Second
	requiredTmuxMajor               = 3
)

var (
	errSetupInterval         = errors.New("--interval must be greater than 0")
	errSetupProgramRequired  = errors.New("the sesh executable path is required")
	errSetupBlockedArtifacts = errors.New("some service definitions have unmet prerequisites")
	errSetupForeignArtifacts = errors.New("some service definitions are not owned by sesh")
	errSetupTmuxRequired     = errors.New(
		"--tmux is required for the managed tmux service definition",
	)
)

type serviceJSON struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Purpose  string   `json:"purpose"`
	Path     string   `json:"path"`
	State    string   `json:"state"`
	Changed  bool     `json:"changed"`
	Requires []string `json:"requires,omitempty"`
	Content  string   `json:"content,omitempty"`
}

type servicesResultJSON struct {
	Platform string                      `json:"platform"`
	Applied  bool                        `json:"applied"`
	Written  int                         `json:"written"`
	Skipped  []string                    `json:"skipped,omitempty"`
	Blocked  []string                    `json:"blocked,omitempty"`
	Services []serviceJSON               `json:"services"`
	Manager  *setup.ServiceRefreshResult `json:"manager,omitempty"`
	Units    []setup.UnitState           `json:"units,omitempty"`

	applyFailed bool
}

type agentResultJSON struct {
	DryRun    bool           `json:"dryRun"`
	TrackerOp string         `json:"trackerOperation,omitempty"`
	Harnesses []agentJSON    `json:"harnesses"`
	Tracker   agentStateJSON `json:"tracker"`
	Warnings  []string       `json:"warnings,omitempty"`
}

type agentJSON struct {
	Harness  string `json:"harness"`
	Path     string `json:"path,omitempty"`
	Changed  bool   `json:"changed"`
	Message  string `json:"message,omitempty"`
	NextStep string `json:"nextStep,omitempty"`
}

type agentStateJSON struct {
	Platform  string `json:"platform,omitempty"`
	Manager   string `json:"manager,omitempty"`
	Installed bool   `json:"installed"`
	Current   bool   `json:"current"`
	Running   bool   `json:"running"`
	Changed   bool   `json:"changed"`
	Message   string `json:"message,omitempty"`
}

func newSetupAgentsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agents [agent...]",
		Short: "Configure coding-agent reporting through the published AHT interface",
		Long: "Configure coding-agent integrations and the background tracker.\n\n" +
			"Agent hooks, shims and the tracker service are owned and installed by AHT; " +
			"sesh never duplicates hook installation. " +
			"Without agent names every supported harness is selected.",
		Args:        clibase.UsageArgs(cobra.ArbitraryArgs),
		RunE:        runSetupAgents,
		Annotations: map[string]string{clibase.AnnotationOperation: "setup_agents"},
	}

	cmd.Flags().BoolP("dry-run", "n", false, "Show changes without writing")
	cmd.Flags().BoolP("force", "f", false, "Replace integration files that AHT does not own")
	cmd.Flags().Bool("shim", false, "Install a wrapper executable instead of editing harness files")
	cmd.Flags().
		Bool("status", false, "Report integration and tracker state without changing anything")
	cmd.Flags().String("tracker", setup.TrackerEnable, "Tracker operation")
	clibase.SetFlagChoices(
		cmd,
		"tracker",
		setup.TrackerEnable,
		setup.TrackerDisable,
		setup.TrackerStatus,
	)
	cmd.Flags().String("target-binary", "", "Explicit harness executable path for a shim")
	clibase.AddJSONFlag(cmd)

	return cmd
}

func runSetupAgents(cmd *cobra.Command, args []string) error {
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	force, _ := cmd.Flags().GetBool("force")
	useShim, _ := cmd.Flags().GetBool("shim")
	statusOnly, _ := cmd.Flags().GetBool("status")
	tracker, _ := cmd.Flags().GetString("tracker")
	targetValue, _ := cmd.Flags().GetString("target-binary")

	request := setup.AgentRequest{
		Agents:       args,
		DryRun:       dryRun,
		Force:        force,
		UseShim:      useShim,
		TargetBinary: targetValue,
		Tracker:      tracker,
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	var (
		result setup.AgentResult
		err    error
	)

	if statusOnly {
		result, err = setup.AgentStatus(ctx, request)
	} else {
		result, err = setup.Agents(ctx, request)
	}

	if err != nil {
		if errors.Is(err, setup.ErrUnknownAgent) || errors.Is(err, setup.ErrUnknownTrackerMode) {
			return clibase.NewExitError(clibase.ExitCodeUsage, err)
		}

		return oops.In("cli").With("operation", "setup_agents").Wrap(err)
	}

	return renderSetupAgents(cmd, result)
}

func renderSetupAgents(cmd *cobra.Command, result setup.AgentResult) error {
	if clibase.JSONOutputEnabled(clibase.CommandContext(cmd), cmd) {
		payload := agentResultJSON{
			DryRun:    result.DryRun,
			TrackerOp: result.TrackerOp,
			Harnesses: make([]agentJSON, 0, len(result.Harnesses)),
			Tracker: agentStateJSON{
				Platform:  result.Tracker.Platform,
				Manager:   result.Tracker.Manager,
				Installed: result.Tracker.Installed,
				Current:   result.Tracker.Current,
				Running:   result.Tracker.Running,
				Changed:   result.Tracker.Changed,
				Message:   result.Tracker.Message,
			},
			Warnings: nil,
		}

		for _, item := range result.Harnesses {
			payload.Harnesses = append(payload.Harnesses, agentJSON{
				Harness:  item.Harness,
				Path:     item.Path,
				Changed:  item.Changed,
				Message:  item.Message,
				NextStep: item.NextStep,
			})
		}

		return clibase.WriteJSONResult(cmd, payload)
	}

	verb := "Configured"
	if result.DryRun {
		verb = "Would configure"
	}

	if err := clibase.WriteOutput(
		cmd,
		"%s %d agent integration(s).\n",
		verb,
		len(result.Harnesses),
	); err != nil {
		return err
	}

	for _, item := range result.Harnesses {
		if err := clibase.WriteOutput(
			cmd,
			"  %s: %s\n",
			item.Harness,
			agentStatusLine(item),
		); err != nil {
			return err
		}

		if item.NextStep != "" {
			if err := clibase.WriteOutput(cmd, "    next: %s\n", item.NextStep); err != nil {
				return err
			}
		}
	}

	if result.TrackerOp != "" {
		return clibase.WriteOutput(
			cmd,
			"Tracker (%s): installed=%t running=%t current=%t\n",
			result.TrackerOp,
			result.Tracker.Installed,
			result.Tracker.Running,
			result.Tracker.Current,
		)
	}

	return nil
}

func agentStatusLine(item setup.AgentHarnessResult) string {
	if item.Message != "" {
		return item.Message
	}

	if item.Changed {
		return "current"
	}

	return "unchanged"
}

func newSetupServicesCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "services",
		Short:       "Set up automatic saves for your tmux sessions",
		Annotations: map[string]string{clibase.AnnotationOperation: "setup_services"},
		Args:        clibase.UsageArgs(cobra.NoArgs),
		RunE:        runSetupServices,
	}

	cmd.Flags().SortFlags = false
	addServiceSetupFlags(cmd)

	return cmd
}

func addServiceSetupFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.Bool("apply", false, "Write the rendered definitions to the service directory")
	flags.BoolP("force", "f", false, "Replace service files that sesh does not own")
	flags.Bool(
		"with-coordinator",
		false,
		"Also render the sleep and shutdown save coordinator definition",
	)
	flags.Bool("with-tmux-service", false, "Advanced: add a managed tmux server")
	flags.Bool(
		"verify-tmux",
		false,
		"Verify the target tmux version through the given socket before rendering the tmux service",
	)
	flags.Duration("interval", 0, "Autosave interval [default: autosave.interval setting]")
	flags.Duration(
		"final-save-deadline",
		defaultServiceFinalSaveDeadline,
		"Bounded time budget for the shutdown final save",
	)
	clibase.AddJSONFlag(cmd)

	flags.String(
		"dir",
		"",
		"Service directory to render into [default: the platform user service directory]",
	)
	flags.String(
		"socket",
		"",
		"Socket of the tmux server the services target "+
			"[default: the sesh-managed socket with --with-tmux-service, else tmux's default socket]",
	)
	flags.String("repository", "", clibase.RepositoryFlagUsage)
	flags.String("lease-root", "", clibase.LeaseRootFlagUsage)
	flags.String("history", "", clibase.HistoryFlagUsage)
	flags.String("status-file", "", clibase.StatusFileFlagUsage)
	flags.String(
		"program",
		"",
		"Absolute path of the sesh executable [default: the running sesh executable]",
	)
	flags.String("tmux", "", "Explicit absolute path of the tmux executable")
	clibase.SetFlagGroup(
		cmd,
		"Path",
		"dir",
		"socket",
		"repository",
		"lease-root",
		"history",
		"status-file",
		"program",
		"tmux",
	)
}

func resolveServiceInputs(cmd *cobra.Command, withTmux bool) (setup.ServiceInputs, error) {
	workspace, err := clibase.ResolveWorkspace(clibase.CommandContext(cmd), cmd)
	if err != nil {
		return setup.ServiceInputs{}, err
	}

	cfg := workspace.Config

	program, err := resolveSetupProgram(cmd)
	if err != nil {
		return setup.ServiceInputs{}, err
	}

	socketPath, managedTmux, tmuxServiceUnit, err := resolveServiceTmuxTarget(cmd, withTmux)
	if err != nil {
		return setup.ServiceInputs{}, err
	}

	interval, deadline, err := resolveServiceTiming(cmd, cfg)
	if err != nil {
		return setup.ServiceInputs{}, err
	}

	inputs := setup.ServiceInputs{
		Program:                program,
		Tmux:                   "",
		SocketPath:             socketPath,
		RepositoryPath:         workspace.Repository,
		LeaseRootPath:          workspace.LeaseRoot,
		HistoryPath:            workspace.History,
		StatusPath:             workspace.FinalSaveStatus,
		Interval:               interval,
		FinalSaveDeadline:      deadline,
		Platform:               "",
		WithTmuxService:        managedTmux,
		TmuxServiceUnit:        tmuxServiceUnit,
		WithCoordinator:        false,
		TmuxForegroundVerified: false,
		RequiresTmuxForeground: false,
	}

	if managedTmux {
		tmuxPath, err := resolveSetupTmuxProgram(cmd)
		if err != nil {
			return setup.ServiceInputs{}, err
		}

		inputs.Tmux = tmuxPath
	}

	return inputs, nil
}

func resolveServiceTmuxTarget(
	cmd *cobra.Command,
	withTmux bool,
) (string, bool, string, error) {
	existingSocket, existingFound, err := detectExistingTmuxService(cmd)
	if err != nil {
		return "", false, "", err
	}

	managedTmux := withTmux && !existingFound

	socketForExisting, err := inheritedTmuxSocket(cmd, withTmux, existingFound, existingSocket)
	if err != nil {
		return "", false, "", err
	}

	socketPath, err := resolveSetupServiceSocket(cmd, managedTmux, socketForExisting)
	if err != nil {
		return "", false, "", err
	}

	tmuxServiceUnit := ""
	if !managedTmux && existingFound && existingSocket == socketPath {
		tmuxServiceUnit = setup.ExistingTmuxServiceName
	}

	return socketPath, managedTmux, tmuxServiceUnit, nil
}

func inheritedTmuxSocket(
	cmd *cobra.Command,
	withTmux bool,
	existingFound bool,
	existingSocket string,
) (string, error) {
	if withTmux && existingFound {
		return existingSocket, nil
	}

	if existingFound {
		return "", nil
	}

	managedSocket, managedFound, err := detectManagedTmuxService(cmd)
	if err != nil {
		return "", err
	}

	if managedFound {
		return managedSocket, nil
	}

	return "", nil
}

func detectManagedTmuxService(cmd *cobra.Command) (string, bool, error) {
	if runtime.GOOS != setup.PlatformLinux {
		return "", false, nil
	}

	directory, err := resolveSetupServiceDirectory(cmd)
	if err != nil {
		return "", false, err
	}

	existing, found, err := setup.DetectManagedTmuxService([]string{directory}, "")
	if err != nil {
		return "", false, clibase.NewExitError(
			clibase.ExitCodeGeneral,
			oops.In("cli").With("operation", "detect_managed_tmux_service").Wrap(err),
		)
	}

	return existing.SocketPath, found, nil
}

func detectExistingTmuxService(cmd *cobra.Command) (string, bool, error) {
	if runtime.GOOS != setup.PlatformLinux {
		return "", false, nil
	}

	searchDirs, err := serviceLookupDirs(cmd)
	if err != nil {
		return "", false, err
	}

	existing, found, err := setup.DetectExistingTmuxService(
		searchDirs,
		clibase.DefaultTmuxSocket(),
	)
	if err != nil {
		return "", false, clibase.NewExitError(
			clibase.ExitCodeGeneral,
			oops.In("cli").With("operation", "detect_existing_tmux_service").Wrap(err),
		)
	}

	return existing.SocketPath, found, nil
}

func resolveServiceTiming(
	cmd *cobra.Command,
	cfg *config.Config,
) (time.Duration, time.Duration, error) {
	interval, err := cmd.Flags().GetDuration("interval")
	if err != nil {
		return 0, 0, oops.In("cli").With("operation", "read_setup_flag").Wrap(err)
	}

	if cmd.Flags().Changed("interval") && interval <= 0 {
		return 0, 0, clibase.NewSafeExitError(
			clibase.ExitCodeUsage,
			errSetupInterval,
		)
	}

	if interval <= 0 {
		interval = config.AutosaveInterval(cfg)
	}

	deadline, err := cmd.Flags().GetDuration("final-save-deadline")
	if err != nil {
		return 0, 0, oops.In("cli").With("operation", "read_setup_flag").Wrap(err)
	}

	return interval, deadline, nil
}

func runSetupServices(cmd *cobra.Command, _ []string) error {
	return runSetupServicesWithManager(cmd, setup.ServiceCommands{Inspect: nil, Run: nil})
}

func runSetupServicesWithManager(cmd *cobra.Command, manager setup.ServiceCommands) error {
	withTmux, err := cmd.Flags().GetBool("with-tmux-service")
	if err != nil {
		return oops.In("cli").With("operation", "read_setup_flag").Wrap(err)
	}

	withCoordinator, err := cmd.Flags().GetBool("with-coordinator")
	if err != nil {
		return oops.In("cli").With("operation", "read_setup_flag").Wrap(err)
	}

	inputs, err := resolveServiceInputs(cmd, withTmux)
	if err != nil {
		return err
	}

	inputs.WithCoordinator = withCoordinator

	if inputs.WithTmuxService {
		verify, flagErr := cmd.Flags().GetBool("verify-tmux")
		if flagErr != nil {
			return oops.In("cli").With("operation", "read_setup_flag").Wrap(flagErr)
		}

		inputs.RequiresTmuxForeground = verify
		if verify {
			verified, verifyErr := verifySetupTmuxForeground(cmd, inputs.SocketPath)
			if verifyErr != nil {
				return verifyErr
			}

			inputs.TmuxForegroundVerified = verified
		}
	}

	definitions, err := inputs.Definitions()
	if err != nil {
		return clibase.NewExitError(clibase.ExitCodeUsage, err)
	}

	remoteDefinition, err := inputs.RemoteMonitorDefinition(remoteMonitorAvailable(cmd))
	if err != nil {
		return clibase.NewExitError(clibase.ExitCodeUsage, err)
	}

	agentStatusDefinition, err := inputs.AgentStatusDefinition()
	if err != nil {
		return clibase.NewExitError(clibase.ExitCodeUsage, err)
	}

	pickerDefinition, err := inputs.PickerDefinition()
	if err != nil {
		return clibase.NewExitError(clibase.ExitCodeUsage, err)
	}

	definitions = append(definitions, remoteDefinition, agentStatusDefinition, pickerDefinition)

	return applySetupDefinitionsWithManager(cmd, definitions, "refresh", manager)
}

func applySetupDefinitionsWithManager(
	cmd *cobra.Command,
	definitions []setup.ServiceDefinition,
	operation string,
	manager setup.ServiceCommands,
) error {
	directory, err := resolveSetupServiceDirectory(cmd)
	if err != nil {
		return err
	}

	definitions = setup.Relocate(definitions, directory)

	withContent, err := cmd.Flags().GetBool("apply")
	if err != nil {
		return oops.In("cli").With("operation", "read_setup_flag").Wrap(err)
	}

	force, err := cmd.Flags().GetBool("force")
	if err != nil {
		return oops.In("cli").With("operation", "read_setup_flag").Wrap(err)
	}

	plans, retired, err := planServices(cmd, definitions, operation)
	if err != nil {
		return err
	}

	result := setup.ApplyResult{Written: 0, SkippedNames: nil, BlockedNames: nil}

	var refreshed *setup.ServiceRefreshResult

	if withContent {
		result, refreshed, err = applyServiceChanges(
			cmd,
			definitions,
			plans,
			retired,
			force,
			operation,
			manager,
		)
	}

	payload := servicesResultJSON{
		Platform:    inputsPlatform(definitions),
		Applied:     withContent,
		Written:     result.Written,
		Skipped:     planSkippedNames(plans, force),
		Blocked:     planBlockedNames(plans),
		Services:    make([]serviceJSON, 0, len(definitions)),
		Manager:     refreshed,
		Units:       nil,
		applyFailed: err != nil,
	}

	for index, definition := range definitions {
		plan := plans[index]

		entry := serviceJSON{
			Name:     definition.Name,
			Kind:     string(definition.Kind),
			Purpose:  definition.Purpose,
			Path:     filepath.Join(directory, definition.Name),
			State:    string(plan.State),
			Changed:  plan.Changed,
			Requires: definition.Requires,
			Content:  definition.Content,
		}

		payload.Services = append(payload.Services, entry)
	}

	payload.Services = append(payload.Services, retiredServiceEntries(retired)...)

	if withContent && err == nil {
		payload.Units = automaticSaveStates(cmd.Context(), manager, definitions, refreshed)
	}

	outcomeErr := errors.Join(err, serviceOutcome(payload))

	if clibase.JSONOutputEnabled(clibase.CommandContext(cmd), cmd) {
		return clibase.WriteJSONResultError(cmd, payload, outcomeErr)
	}

	if err := renderSetupServices(cmd, payload, operation); err != nil {
		return errors.Join(err, outcomeErr)
	}

	if outcomeErr != nil {
		return outcomeErr
	}

	return renderSetupServiceNextSteps(cmd, payload)
}

func applyServiceChanges(
	cmd *cobra.Command,
	definitions []setup.ServiceDefinition,
	plans []setup.ArtifactPlan,
	retired []setup.ArtifactPlan,
	force bool,
	operation string,
	manager setup.ServiceCommands,
) (setup.ApplyResult, *setup.ServiceRefreshResult, error) {
	if refreshesServiceManager(cmd, definitions, operation) {
		removed, err := setup.RetireDefinitions(cmd.Context(), retired, manager)
		if err != nil {
			return setup.ApplyResult{Written: 0, SkippedNames: nil, BlockedNames: nil},
				&setup.ServiceRefreshResult{
					Reloaded:        false,
					Restarted:       nil,
					Recovered:       nil,
					RestartRequired: nil,
					Removed:         removed,
				},
				oops.In("cli").With("operation", "retire_services").Wrap(err)
		}

		result, refreshed, err := setup.RefreshDefinitions(
			cmd.Context(),
			definitions,
			plans,
			force,
			manager,
		)
		refreshed.Removed = removed

		if err != nil {
			return result, &refreshed, oops.In("cli").
				With("operation", "refresh_services").
				Wrap(err)
		}

		return result, &refreshed, nil
	}

	if len(retired) > 0 {
		if _, err := setup.RetireDirectoryDefinitions(retired); err != nil {
			return setup.ApplyResult{Written: 0, SkippedNames: nil, BlockedNames: nil}, nil,
				oops.In("cli").With("operation", "retire_directory_services").Wrap(err)
		}
	}

	result, err := setup.ApplyDefinitions(definitions, plans, force)
	if err != nil {
		return result, nil, oops.In("cli").With("operation", "apply_service_definitions").Wrap(err)
	}

	return result, nil, nil
}

func planServices(
	_ *cobra.Command,
	definitions []setup.ServiceDefinition,
	operation string,
) ([]setup.ArtifactPlan, []setup.ArtifactPlan, error) {
	plans, err := setup.PlanDefinitions(definitions)
	if err != nil {
		return nil, nil, oops.In("cli").With("operation", "plan_service_definitions").Wrap(err)
	}

	if !plansRetiredDefinitions(definitions, operation) {
		return plans, nil, nil
	}

	retired, err := setup.PlanRetiredDefinitions(definitions)
	if err != nil {
		return nil, nil, oops.In("cli").
			With("operation", "plan_retired_service_definitions").
			Wrap(err)
	}

	return plans, retired, nil
}

func plansRetiredDefinitions(definitions []setup.ServiceDefinition, operation string) bool {
	return operation == "refresh" && inputsPlatform(definitions) == setup.PlatformLinux
}

func retiredServiceEntries(retired []setup.ArtifactPlan) []serviceJSON {
	entries := make([]serviceJSON, 0, len(retired))

	for _, plan := range retired {
		entries = append(entries, serviceJSON{
			Name:     plan.Name,
			Kind:     string(setup.ServiceKindSystemdService),
			Purpose:  "managed tmux server unit that this setup leaves out",
			Path:     plan.Path,
			State:    string(plan.State),
			Changed:  plan.Changed,
			Requires: nil,
			Content:  "",
		})
	}

	return entries
}

func refreshesServiceManager(
	cmd *cobra.Command,
	definitions []setup.ServiceDefinition,
	operation string,
) bool {
	return operation == "refresh" && inputsPlatform(definitions) == setup.PlatformLinux &&
		!cmd.Flags().Changed("dir")
}

func serviceOutcome(payload servicesResultJSON) error {
	switch {
	case len(payload.Blocked) > 0:
		return clibase.NewExitError(
			clibase.ExitCodeGeneral,
			oops.In("cli").
				Code("setup_blocked").
				With("operation", "setup_services", "blocked", strings.Join(payload.Blocked, ", ")).
				Wrap(errSetupBlockedArtifacts),
		)
	case len(payload.Skipped) > 0:
		return clibase.NewExitError(
			clibase.ExitCodeGeneral,
			oops.In("cli").
				Code("setup_blocked").
				With("operation", "setup_services", "skipped", strings.Join(payload.Skipped, ", ")).
				Wrap(errSetupForeignArtifacts),
		)
	default:
		return nil
	}
}

func renderSetupServices(cmd *cobra.Command, payload servicesResultJSON, _ string) error {
	var out strings.Builder

	directory := ""
	if len(payload.Services) > 0 {
		directory = filepath.Dir(payload.Services[0].Path)
	}

	if payload.Applied {
		fmt.Fprintf(&out, "Service files in %s:\n", directory)
	} else {
		fmt.Fprintf(&out, "Service files for %s (preview; nothing written):\n", directory)
	}

	width := 0
	for _, service := range payload.Services {
		width = max(width, len(service.Name))
	}

	for _, service := range payload.Services {
		fmt.Fprintf(&out, "  %-*s  %s\n", width, service.Name, serviceFileOutcome(service, payload))

		for _, requirement := range service.Requires {
			fmt.Fprintf(&out, "    needs: %s\n", requirement)
		}
	}

	if !payload.Applied {
		for _, service := range payload.Services {
			if service.State == string(setup.ArtifactRetired) {
				continue
			}

			fmt.Fprintf(&out, "\n# %s\n%s", service.Name, service.Content)
		}
	}

	writeSetupServiceRefresh(&out, payload.Manager)

	return clibase.WriteOutput(cmd, "%s", out.String())
}

func serviceFileOutcome(service serviceJSON, payload servicesResultJSON) string {
	if service.State == string(setup.ArtifactRetired) {
		return retiredServiceOutcome(service, payload)
	}

	return renderedServiceOutcome(service, payload)
}

func renderedServiceOutcome(service serviceJSON, payload servicesResultJSON) string {
	written := payload.Applied && !payload.applyFailed

	switch {
	case len(service.Requires) > 0:
		return "not written: prerequisites missing"
	case slices.Contains(payload.Skipped, service.Name):
		return "left alone: not written by sesh (--force replaces it)"
	case service.State == string(setup.ArtifactCurrent):
		return "unchanged"
	case service.State == string(setup.ArtifactMissing) && written:
		return "created"
	case service.State == string(setup.ArtifactMissing):
		return "will be created"
	case service.State == string(setup.ArtifactForeign) && written:
		return "replaced"
	case written:
		return "updated"
	default:
		return "will be updated"
	}
}

func retiredServiceOutcome(service serviceJSON, payload servicesResultJSON) string {
	if payload.Manager != nil {
		if slices.Contains(payload.Manager.Removed, service.Name) {
			return "removed: --with-tmux-service was not given"
		}

		return "will be removed: --with-tmux-service was not given"
	}

	if payload.Applied && !payload.applyFailed {
		return "removed: --with-tmux-service was not given"
	}

	return "will be removed: --with-tmux-service was not given"
}

func writeSetupServiceRefresh(out *strings.Builder, result *setup.ServiceRefreshResult) {
	if result == nil {
		return
	}

	if result.Reloaded {
		out.WriteString("Reloaded systemd.\n")
	}

	if len(result.Restarted) > 0 {
		fmt.Fprintf(
			out,
			"Restarted %s to pick up the new definition and sesh binary.\n",
			strings.Join(result.Restarted, ", "),
		)
	}

	if len(result.Recovered) > 0 {
		fmt.Fprintf(out, "Started %s again; it had failed.\n", strings.Join(result.Recovered, ", "))
	}

	if len(result.RestartRequired) > 0 {
		out.WriteString(
			"Tmux startup changes take full effect the next time its server starts; live sessions were preserved.\n",
		)
	}
}

func automaticSaveStates(
	ctx context.Context,
	manager setup.ServiceCommands,
	definitions []setup.ServiceDefinition,
	refreshed *setup.ServiceRefreshResult,
) []setup.UnitState {
	if refreshed == nil || !refreshed.Reloaded {
		return nil
	}

	states, err := setup.UnitStates(ctx, manager, automaticSaveUnits(definitions))
	if err != nil {
		zerolog.Ctx(ctx).
			Warn().
			Str("component", "setup").
			Str("operation", "inspect_autosave_services").
			Str("status", "degraded").
			Str("reason", "service_state_unavailable").
			Func(logging.Cause(err)).
			Msg("automatic save service readiness could not be verified")

		return nil
	}

	var failed []string

	for _, state := range states {
		if state.Active == "failed" {
			failed = append(failed, state.Name)
		}
	}

	if len(failed) > 0 {
		zerolog.Ctx(ctx).
			Warn().
			Str("component", "setup").
			Str("operation", "inspect_autosave_services").
			Str("status", "degraded").
			Str("reason", "service_failed").
			Int("failed", len(failed)).
			Strs("units", failed).
			Msg("automatic save services are failing")
	}

	return states
}

func automaticSaveUnits(definitions []setup.ServiceDefinition) []string {
	units := []string{}

	for _, definition := range definitions {
		if isAutomaticSaveUnit(definition.Name) {
			units = append(units, definition.Name)
		}
	}

	return units
}

func isAutomaticSaveUnit(name string) bool {
	return name == setup.AutosaveTimerName || name == setup.CoordinatorServiceName ||
		name == setup.TmuxServiceName
}

func renderSetupServiceNextSteps(cmd *cobra.Command, payload servicesResultJSON) error {
	if !payload.Applied {
		return clibase.WriteOutput(cmd, "\nTo install, repeat this command with --apply.\n")
	}

	if payload.Platform != setup.PlatformLinux || payload.Manager == nil ||
		!payload.Manager.Reloaded {
		return nil
	}

	var units []string

	for _, service := range payload.Services {
		if service.State != string(setup.ArtifactRetired) && isAutomaticSaveUnit(service.Name) {
			units = append(units, service.Name)
		}
	}

	return writeAutomaticSaveReadiness(cmd, units, payload.Units)
}

func writeAutomaticSaveReadiness(
	cmd *cobra.Command,
	units []string,
	states []setup.UnitState,
) error {
	if len(units) == 0 {
		return nil
	}

	if states == nil {
		return clibase.WriteOutput(
			cmd,
			"\nTo start automatic saves:\n  systemctl --user enable --now %s\n",
			strings.Join(units, " "),
		)
	}

	var (
		out     strings.Builder
		pending []string
		failing []string
	)

	for _, unit := range states {
		switch {
		case unit.Active == "failed":
			failing = append(failing, unit.Name)
		case !unit.Running() || !unit.EnabledAtLogin():
			pending = append(pending, unit.Name)
		}
	}

	for _, name := range failing {
		fmt.Fprintf(
			&out,
			"\n%s is failing; see why with:\n  journalctl --user -u %s -n 20\n",
			name,
			name,
		)
	}

	switch {
	case len(failing) == 0 && len(pending) == 0:
		fmt.Fprintf(
			&out,
			"\nAutomatic saves are on: %s enabled and running.\n",
			strings.Join(units, ", "),
		)
	case len(pending) > 0:
		fmt.Fprintf(
			&out,
			"\nTo start automatic saves:\n  systemctl --user enable --now %s\n",
			strings.Join(pending, " "),
		)
	}

	return clibase.WriteOutput(cmd, "%s", out.String())
}

func resolveSetupServiceDirectory(cmd *cobra.Command) (string, error) {
	directory, _ := cmd.Flags().GetString("dir")
	if directory == "" {
		resolved, err := setup.ServiceDirectory("")
		if err != nil {
			return "", clibase.NewExitError(clibase.ExitCodeGeneral, err)
		}

		return resolved, nil
	}

	abs, err := filepath.Abs(directory)
	if err != nil {
		return "", oops.In("cli").With("operation", "resolve_service_directory").Wrap(err)
	}

	return abs, nil
}

func resolveSetupProgram(cmd *cobra.Command) (string, error) {
	program, _ := cmd.Flags().GetString("program")
	if program == "" {
		executable, err := os.Executable()
		if err != nil {
			return "", oops.In("cli").
				With("operation", "resolve_executable").
				Wrap(errors.Join(errSetupProgramRequired, err))
		}

		program = executable
	}

	abs, err := filepath.Abs(program)
	if err != nil {
		return "", oops.In("cli").With("operation", "resolve_program_path").Wrap(err)
	}

	return abs, nil
}

func resolveSetupTmuxProgram(cmd *cobra.Command) (string, error) {
	tmuxPath, _ := cmd.Flags().GetString("tmux")
	if tmuxPath == "" {
		return "", clibase.NewExitError(clibase.ExitCodeUsage, errSetupTmuxRequired)
	}

	abs, err := filepath.Abs(tmuxPath)
	if err != nil {
		return "", oops.In("cli").With("operation", "resolve_tmux_path").Wrap(err)
	}

	return abs, nil
}

func resolveSetupServiceSocket(
	cmd *cobra.Command,
	withTmux bool,
	existingSocket string,
) (string, error) {
	socketPath, _ := cmd.Flags().GetString("socket")

	switch {
	case socketPath != "":
	case existingSocket != "":
		socketPath = existingSocket
	case withTmux:
		// Nothing else creates the managed socket, so it is the default only with the managed
		// server.
		socketPath = managedTmuxSocket()
	default:
		socketPath = clibase.DefaultTmuxSocket()
	}

	abs, err := filepath.Abs(socketPath)
	if err != nil {
		return "", oops.In("cli").With("operation", "resolve_socket_path").Wrap(err)
	}

	return abs, nil
}

func serviceLookupDirs(cmd *cobra.Command) ([]string, error) {
	if cmd.Flags().Changed("dir") {
		directory, err := resolveSetupServiceDirectory(cmd)
		if err != nil {
			return nil, err
		}

		return []string{directory}, nil
	}

	return serviceSearchPath(), nil
}

func serviceSearchPath() []string {
	if runtime.GOOS != setup.PlatformLinux {
		return nil
	}

	userDir, err := setup.ServiceDirectory(setup.PlatformLinux)
	if err != nil {
		return nil
	}

	return []string{
		userDir,
		"/etc/systemd/user",
		filepath.Join(config.GetXDGPaths().DataHome, "systemd", "user"),
		"/usr/local/lib/systemd/user",
		"/usr/lib/systemd/user",
	}
}

func managedTmuxSocket() string {
	runtimeDir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR"))
	if runtimeDir == "" || !filepath.IsAbs(runtimeDir) {
		runtimeDir = filepath.Join(os.TempDir(), "sesh-runtime")
	}

	return filepath.Join(runtimeDir, "sesh", "tmux.sock")
}

func inputsPlatform(definitions []setup.ServiceDefinition) string {
	for _, definition := range definitions {
		switch definition.Kind {
		case setup.ServiceKindSystemdService, setup.ServiceKindSystemdTimer:
			return setup.PlatformLinux
		case setup.ServiceKindLaunchdAgent:
			return setup.PlatformDarwin
		}
	}

	return ""
}

func remoteMonitorAvailable(cmd *cobra.Command) bool {
	root := cmd.Root()
	if root == nil {
		return false
	}

	found, _, err := root.Find([]string{"daemon", "remote-monitor"})
	if err != nil || found == nil {
		return false
	}

	return found.Name() == "remote-monitor"
}

func verifySetupTmuxForeground(cmd *cobra.Command, socketPath string) (bool, error) {
	ctx, cancel := context.WithTimeout(clibase.CommandContext(cmd), defaultTmuxProbeTimeout)
	defer cancel()

	server, err := tmuxserver.Open(socketPath)
	if err != nil {
		return false, nil
	}

	version, err := server.Version(ctx)
	if err != nil {
		return false, nil
	}

	return version.AtLeast(requiredTmuxMajor, setup.ForegroundServerTmuxMinor), nil
}

func planBlockedNames(plans []setup.ArtifactPlan) []string {
	names := make([]string, 0, len(plans))

	for _, plan := range plans {
		if len(plan.Requires) > 0 {
			names = append(names, plan.Name)
		}
	}

	return names
}

func planSkippedNames(plans []setup.ArtifactPlan, force bool) []string {
	if force {
		return nil
	}

	names := make([]string, 0, len(plans))

	for _, plan := range plans {
		if plan.State == setup.ArtifactForeign {
			names = append(names, plan.Name)
		}
	}

	return names
}
