package model

import (
	"testing"
)

func TestIncompleteEvidenceCannotAuthorizeRestore(t *testing.T) {
	m := fixture()

	m.Source.Consistency = "checkpoint"
	for i := range m.Evidence {
		m.Evidence[i].Status, m.Evidence[i].Reason = "verified", ""
	}

	if !m.Complete() {
		t.Fatal("invalid synthetic complete fixture")
	}

	for i := range m.Evidence {
		m.Evidence[i].Status, m.Evidence[i].Reason = "unverified", "not_captured"
		if m.Complete() {
			t.Fatalf("missing evidence for %s was accepted", m.Evidence[i].Domain)
		}

		m.Evidence[i].Status, m.Evidence[i].Reason = "verified", ""
	}

	m.Source.Consistency = "observed"
	if m.Complete() {
		t.Fatal("matching observations authorized full restoration")
	}
}

func TestPracticalRecoveryReadyKeepsExactCompletenessSeparate(t *testing.T) {
	m := fixture()

	if m.Complete() {
		t.Fatal("observational fixture unexpectedly reports exact completeness")
	}

	if !m.PracticalRecoveryReady() {
		t.Fatal("valid observational graph should be practical recovery material")
	}

	m.Links[0].Window = "missing"
	if m.PracticalRecoveryReady() {
		t.Fatal("invalid graph should not be practical recovery material")
	}
}

func TestValidSessionNameMatchesRestoreRules(t *testing.T) {
	m := fixture()
	for _, invalid := range []string{"", "proj.v2", "a:b", `a\b`, "a\nb", "a\x7fb"} {
		m.Sessions[0].Name = Bytes(invalid)
		if m.Validate() == nil {
			t.Fatalf("Validate() accepted invalid session name %q", invalid)
		}
	}

	for _, valid := range []string{
		"plain",
		"space and \U0001F680 rocket",
		"proj_v2-1",
		"name-\xff",
	} {
		m.Sessions[0].Name = Bytes(valid)
		if err := m.Validate(); err != nil {
			t.Fatalf("Validate() rejected valid session name %q: %v", valid, err)
		}
	}

	m = fixture()

	m.Groups = []Group{{ID: "g0", Name: Bytes("group.v2"), Members: []string{"s0"}}}
	if m.Validate() == nil {
		t.Fatal("Validate() accepted invalid group name")
	}
}
