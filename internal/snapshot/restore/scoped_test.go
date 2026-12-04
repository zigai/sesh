//go:build linux || darwin

package restore

import (
	"slices"
	"testing"

	"github.com/zigai/sesh/internal/snapshot/model"
)

func TestEffectiveEnvironmentPreservesAbsenceRemovalAndEmpty(t *testing.T) {
	global := []model.Variable{
		{Name: model.Bytes("INHERITED"), Value: model.Bytes("global"), State: "set"},
		{Name: model.Bytes("ABSENT"), State: "absent"},
		{Name: model.Bytes("REMOVED"), Value: model.Bytes("global"), State: "set"},
	}
	local := []model.Variable{
		{Name: model.Bytes("INHERITED"), State: "absent"},
		{Name: model.Bytes("ABSENT"), State: "absent"},
		{Name: model.Bytes("REMOVED"), State: "removed"},
		{Name: model.Bytes("EMPTY"), Value: model.Bytes(""), State: "set"},
	}

	got := effectiveEnvironment(global, local)
	if got["INHERITED"] != (environmentShape{value: "global"}) {
		t.Fatalf("absent local entry must inherit global value: %+v", got["INHERITED"])
	}

	if _, ok := got["ABSENT"]; ok {
		t.Fatalf("absent global and local entry must remain absent: %+v", got["ABSENT"])
	}

	if got["REMOVED"] != (environmentShape{unset: true}) {
		t.Fatalf("removed entry lost its state: %+v", got["REMOVED"])
	}

	if got["EMPTY"] != (environmentShape{value: ""}) {
		t.Fatalf("set-empty entry lost its state: %+v", got["EMPTY"])
	}
}

func TestInheritedOptionsAreNotMaterializedLocally(t *testing.T) {
	inherited := model.Option{
		Scope:     "session",
		Name:      model.Bytes("status-left"),
		Value:     model.Bytes("source"),
		Present:   true,
		Inherited: true,
	}
	local := model.Option{
		Scope:     "session",
		Name:      model.Bytes("@custom"),
		Value:     model.Bytes("kept"),
		Present:   true,
		Inherited: false,
	}

	wanted := wantedOptions([]model.Option{inherited, local})
	if _, present := wanted["status-left"]; present {
		t.Fatalf("inherited option must not be planned locally: %+v", wanted)
	}

	if got, present := wanted["@custom"]; !present || got.value != "kept" {
		t.Fatalf("local option missing from wanted options: %+v", wanted)
	}

	manifest := baseFixture()
	manifest.Sessions[0].Options = []model.Option{inherited, local}
	plan := Plan{
		RequestedSessions:   nil,
		AddedSessions:       nil,
		ClosureSessions:     nil,
		SourceGraph:         manifest,
		Steps:               nil,
		MissingRequirements: nil,
		Summary: PlanSummary{
			SessionCount: 0, GroupCount: 0, WindowCount: 0, PaneCount: 0,
			LinkCount: 0, StepCount: 0, SharedWindowCount: 0, SharedPaneCount: 0,
		},
	}

	requirements := ScopedStateRequirements(plan)
	if slices.ContainsFunc(requirements, func(req MissingRequirement) bool {
		return req.Domain == "options"
	}) {
		t.Fatalf("inherited options must not report partial option requirements: %+v", requirements)
	}
}
