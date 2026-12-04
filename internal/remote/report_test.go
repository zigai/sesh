//go:build linux || darwin

package remote

import (
	"bytes"
	"errors"
	"testing"
)

func TestReportRequestCodecAndValidation(t *testing.T) {
	t.Parallel()

	request := ReportRequest{
		Version:     ProtocolVersion,
		Harness:     "claude",
		SessionID:   "conv-123",
		SessionPath: "/home/alice/.claude/projects/demo/conv-123.jsonl",
	}

	encoded, err := EncodeReportRequest(request)
	if err != nil {
		t.Fatalf("EncodeReportRequest() error = %v", err)
	}

	decoded, err := DecodeReportRequest(encoded)
	if err != nil {
		t.Fatalf("DecodeReportRequest() error = %v", err)
	}

	if decoded != request {
		t.Fatalf("decoded = %+v, want %+v", decoded, request)
	}

	bad := request
	bad.SessionPath = "relative/conv-123.jsonl"

	if _, err := EncodeReportRequest(bad); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("EncodeReportRequest(relative path) error = %v, want %v", err, ErrInvalidFrame)
	}
}

func TestReportResultCodec(t *testing.T) {
	t.Parallel()

	var buffer bytes.Buffer

	want := ReportResult{Text: "Done.\n\n**Evidence**\n- `/home/alice/proof.png`\n"}
	if err := WriteReportResult(&buffer, want); err != nil {
		t.Fatalf("WriteReportResult() error = %v", err)
	}

	got, err := DecodeReportResult(buffer.Bytes())
	if err != nil {
		t.Fatalf("DecodeReportResult() error = %v", err)
	}

	if got != want {
		t.Fatalf("decoded = %+v, want %+v", got, want)
	}
}
