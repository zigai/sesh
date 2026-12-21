package action_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/config"
)

func TestDocumentedDefaultActionPoliciesMatchRegistry(t *testing.T) {
	t.Parallel()

	content, err := os.ReadFile(filepath.Join("..", "..", "docs", "configuration.md"))
	if err != nil {
		t.Fatalf("read configuration.md: %v", err)
	}

	section, ok := extractMarkdownSection(string(content), "### `[actions.<id>]`", "\n## Hooks")
	if !ok {
		t.Fatal("missing [actions.<id>] section in docs/configuration.md")
	}

	confirmLine, remoteLine := findPolicyDocSentences(t, section)

	var wantConfirm, wantRemote []string

	cfg := config.DefaultConfig()

	for _, entry := range action.All() {
		desc := entry.Describe()

		policy := action.PolicyFor(cfg, desc)
		if policy.Confirm {
			wantConfirm = append(wantConfirm, string(desc.ID))
		}

		if policy.AllowRemote {
			wantRemote = append(wantRemote, string(desc.ID))
		}
	}

	slices.Sort(wantConfirm)
	slices.Sort(wantRemote)

	gotConfirm := extractActionIDs(confirmLine)
	gotRemote := extractActionIDs(remoteLine)

	slices.Sort(gotConfirm)
	slices.Sort(gotRemote)

	if !slices.Equal(gotConfirm, wantConfirm) {
		t.Fatalf("documented confirm defaults = %v, want %v", gotConfirm, wantConfirm)
	}

	if !slices.Equal(gotRemote, wantRemote) {
		t.Fatalf("documented remote defaults = %v, want %v", gotRemote, wantRemote)
	}
}

func extractMarkdownSection(doc string, start string, end string) (string, bool) {
	_, after, ok := strings.Cut(doc, start)
	if !ok {
		return "", false
	}

	before, _, ok := strings.Cut(after, end)
	if !ok {
		return "", false
	}

	return before, true
}

func findPolicyDocSentences(t *testing.T, section string) (string, string) {
	t.Helper()

	var confirmLine, remoteLine string

	for line := range strings.SplitSeq(section, "\n") {
		if !strings.HasPrefix(line, "By default, ") {
			continue
		}

		for sentence := range strings.SplitSeq(line, ". ") {
			switch {
			case strings.Contains(sentence, "confirm = true"):
				confirmLine = sentence
			case strings.Contains(sentence, "allow_remote = true"):
				remoteLine = sentence
			}
		}
	}

	if confirmLine == "" || remoteLine == "" {
		t.Fatalf("missing default policy sentences in section:\n%s", section)
	}

	return confirmLine, remoteLine
}

func extractActionIDs(text string) []string {
	pattern := regexp.MustCompile("`([a-z]+\\.[a-z-]+)`")
	matches := pattern.FindAllStringSubmatch(text, -1)

	ids := make([]string, 0, len(matches))
	for _, match := range matches {
		ids = append(ids, match[1])
	}

	return ids
}
