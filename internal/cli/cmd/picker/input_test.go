//go:build linux || darwin

package picker

import (
	"testing"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/zigai/sesh/internal/testsupport/ptytest"
)

func TestProgramInputTranslatesBareEscapeToCSIUQuickly(t *testing.T) {
	t.Parallel()

	master, slave := ptytest.Open(t)
	if _, err := term.MakeRaw(slave.Fd()); err != nil {
		t.Fatalf("make raw: %v", err)
	}

	reader := programInput(slave)
	if _, ok := reader.(terminalInput); !ok {
		t.Fatalf("programInput(pty) = %T, want terminalInput", reader)
	}

	buf := make([]byte, 64)

	started := time.Now()

	if _, err := master.Write([]byte{escByte}); err != nil {
		t.Fatal(err)
	}

	n, err := reader.Read(buf)
	if err != nil {
		t.Fatalf("read bare esc: %v", err)
	}

	elapsed := time.Since(started)

	if got := string(buf[:n]); got != csiUEscape {
		t.Fatalf("bare esc read = %q, want %q", got, csiUEscape)
	}

	if elapsed > 40*time.Millisecond {
		t.Fatalf("bare esc took %v, want fast disambiguation", elapsed)
	}
}

func TestProgramInputPreservesEscapeSequences(t *testing.T) {
	t.Parallel()

	master, slave := ptytest.Open(t)
	if _, err := term.MakeRaw(slave.Fd()); err != nil {
		t.Fatalf("make raw: %v", err)
	}

	reader := programInput(slave)
	buf := make([]byte, 64)

	for _, seq := range []string{"\x1b[A", "\x1bm", "\x1b[27u"} {
		if _, err := master.WriteString(seq); err != nil {
			t.Fatal(err)
		}

		n, err := reader.Read(buf)
		if err != nil {
			t.Fatalf("read %q: %v", seq, err)
		}

		if got := string(buf[:n]); got != seq {
			t.Fatalf("read = %q, want %q", got, seq)
		}
	}

	splitReader := terminalInput{
		file: slave,
		beforeWait: func() {
			if _, err := master.WriteString("[B"); err != nil {
				t.Errorf("write split seq tail: %v", err)
			}
		},
	}

	if _, err := master.Write([]byte{escByte}); err != nil {
		t.Fatal(err)
	}

	n, err := splitReader.Read(buf)
	if err != nil {
		t.Fatalf("read split seq: %v", err)
	}

	if got := string(buf[:n]); got != "\x1b[B" {
		t.Fatalf("split seq read = %q, want %q", got, "\x1b[B")
	}
}
