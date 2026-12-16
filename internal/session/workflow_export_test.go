//go:build linux || darwin

package session

// NewWorkflowWithEnv lets external tests choose the TMUX and TMUX_PANE values a workflow sees.
func NewWorkflowWithEnv(opts WorkflowOptions, getenv func(string) string) *Workflow {
	workflow := NewWorkflow(opts)
	workflow.getenv = getenv

	return workflow
}
