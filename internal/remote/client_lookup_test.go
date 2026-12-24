//go:build linux || darwin

package remote

import (
	"encoding/json/jsontext"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zigai/sesh/internal/action"
)

func TestInvocationLookupRequestRoundTrip(t *testing.T) {
	request := InvocationLookupRequest{
		Version:      ProtocolVersion,
		PeerID:       testPeerID,
		InvocationID: "0123456789abcdef0123456789abcdef",
	}

	payload, err := EncodeInvocationLookupRequest(request)
	if err != nil {
		t.Fatal(err)
	}

	decoded, err := DecodeInvocationLookupRequest(payload)
	if err != nil {
		t.Fatal(err)
	}

	if decoded != request {
		t.Fatalf("round trip = %#v, want %#v", decoded, request)
	}

	payload = append(payload[:len(payload)-1], []byte(`,"unexpected":true}`)...)
	if _, err := DecodeInvocationLookupRequest(payload); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("unknown field error = %v, want ErrInvalidFrame", err)
	}
}

func TestExecutePeerLookupReadsReceiptWithoutRedispatch(t *testing.T) {
	dir, path := openTestReceiptDir(t)
	store := NewInvocationStore(dir)
	admittedRequest := liveActionRequest(t)

	invocation, admitted, err := store.Admit(
		t.Context(),
		admittedRequest,
		time.Unix(1000, 0).UTC(),
	)
	if err != nil || !admitted {
		t.Fatalf("Admit() = %#v, %v, want admitted", invocation, err)
	}

	request := InvocationLookupRequest{
		Version:      ProtocolVersion,
		PeerID:       testPeerID,
		InvocationID: admittedRequest.InvocationID,
	}

	pending, err := ExecutePeerLookup(dir, testPeerID, request)
	if err != nil || pending.OK || pending.Code != action.CodeUncertain ||
		pending.Action != action.SessionKill.ID {
		t.Fatalf("pending lookup = %#v, %v; want unknown outcome", pending, err)
	}

	output := jsontext.Value(`{"session":{"id":"$1"}}`)
	if err := store.Resolve(
		t.Context(),
		admittedRequest.InvocationID,
		string(action.CodePartial),
		output,
		time.Unix(1001, 0).UTC(),
	); err != nil {
		t.Fatal(err)
	}

	resolved, err := ExecutePeerLookup(dir, testPeerID, request)
	if err != nil || resolved.OK || resolved.Code != action.CodePartial ||
		string(resolved.Output) != string(output) {
		t.Fatalf("resolved lookup = %#v, %v; want retained partial receipt", resolved, err)
	}

	foreign, err := ExecutePeerLookup(dir, "different-peer", request)
	if foreign.Code != action.CodeTargetChanged || !errors.Is(err, ErrPeerMismatch) {
		t.Fatalf("foreign lookup = %#v, %v; want target changed", foreign, err)
	}

	request.InvocationID = "fedcbafedcbafedcbafedcbafedcbafe"

	absent, err := ExecutePeerLookup(dir, testPeerID, request)
	if err != nil || absent.Code != action.CodeNotFound {
		t.Fatalf("absent lookup = %#v, %v; want not found", absent, err)
	}

	if err := os.WriteFile(
		filepath.Join(path, admittedRequest.InvocationID+".json"),
		[]byte("{"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	request.InvocationID = admittedRequest.InvocationID

	corrupt, err := ExecutePeerLookup(dir, testPeerID, request)
	if err == nil || corrupt.Code != action.CodeUnavailable {
		t.Fatalf("corrupt lookup = %#v, %v; want unavailable with the read error", corrupt, err)
	}
}
