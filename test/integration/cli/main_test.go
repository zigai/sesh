//go:build (linux || darwin) && integration

package cli_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zigai/sesh/internal/testsupport/testenv"
)

var sharedBinary sharedBinaryState

type sharedBinaryState struct {
	once sync.Once
	dir  string
	path string
	err  error
}

func TestMain(m *testing.M) {
	code := testenv.RunIsolated(m)

	if sharedBinary.dir != "" {
		_ = os.RemoveAll(sharedBinary.dir)
	}

	os.Exit(code)
}

func sharedSeshBinary(t *testing.T) string {
	t.Helper()

	sharedBinary.once.Do(buildSharedSeshBinary)

	if sharedBinary.err != nil {
		t.Fatal(sharedBinary.err)
	}

	return sharedBinary.path
}

func buildSharedSeshBinary() {
	dir, err := os.MkdirTemp("", "sesh-cli-test-bin-*")
	if err != nil {
		sharedBinary.err = err

		return
	}

	sharedBinary.dir = dir
	binary := filepath.Join(dir, "sesh")

	repoRoot, err := filepath.Abs("../../..")
	if err != nil {
		sharedBinary.err = err

		return
	}

	build := exec.CommandContext(
		context.Background(),
		"go",
		"build",
		"-mod=readonly",
		"-o",
		binary,
		"./cmd/sesh",
	)
	build.Dir = repoRoot
	build.Env = environmentWithGOWORKOff()

	if output, err := build.CombinedOutput(); err != nil {
		sharedBinary.err = fmt.Errorf("build standalone sesh artifact: %w\n%s", err, output)

		return
	}

	sharedBinary.path = binary
}

func environmentWithGOWORKOff() []string {
	environment := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if name != "GOWORK" {
			environment = append(environment, entry)
		}
	}

	return append(environment, "GOWORK=off")
}
