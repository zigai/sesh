//go:build linux || darwin

package remote

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"io/fs"
	"time"

	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/privatefs"
)

var errActionRefused = errors.New("remote action refused")

type PeerActionOptions struct {
	PeerID     string
	Receipts   *privatefs.Dir
	Allowed    func(action.ID) bool
	Dispatcher action.Dispatcher
	Now        func() time.Time
}

// ExecutePeerAction runs an invocation at most once; a repeated invocation ID returns the
// recorded result. The error explains a failed result for the caller's log and is not sent to the
// origin.
func ExecutePeerAction(
	ctx context.Context,
	opts PeerActionOptions,
	request ActionRequest,
) (ActionResult, error) {
	refused := func(code action.Code) ActionResult {
		return ActionResult{
			InvocationID: request.InvocationID,
			Action:       knownAction(request.Action),
			OK:           false,
			Code:         code,
			Output:       nil,
		}
	}

	entry, input, code, refusal := acceptRequest(opts, request)
	if code != "" {
		return refused(code), refusal
	}

	now := opts.Now
	if now == nil {
		now = time.Now
	}

	invocation, admitted, err := AdmitInvocation(ctx, opts.Receipts, request, now())
	if err != nil {
		return refused(admissionCode(err)), err
	}

	if !admitted {
		return invocation.Result(), nil
	}

	result, runErr := runPeerAction(ctx, opts.Dispatcher, entry, request, input)

	if err := ResolveInvocation(
		ctx,
		opts.Receipts,
		invocation.ID,
		OutcomeOf(result),
		result.Output,
		now(),
	); err != nil {
		return ActionResult{
			InvocationID: invocation.ID,
			Action:       request.Action,
			OK:           false,
			Code:         action.CodeUncertain,
			Output:       result.Output,
		}, errors.Join(
			runErr,
			err,
		)
	}

	return result, runErr
}

func LookupPeerInvocation(dir *privatefs.Dir, invocationID string) (ActionResult, error) {
	invocation, err := LookupInvocation(dir, invocationID)
	if errors.Is(err, fs.ErrNotExist) {
		return ActionResult{}, ErrInvocationNotFound
	}

	if err != nil {
		return ActionResult{}, err
	}

	return invocation.Result(), nil
}

// acceptRequest reports which check refused a request with a fixed reason; the request's own
// values stay out of the error because they come from the origin.
func acceptRequest(
	opts PeerActionOptions,
	request ActionRequest,
) (action.Entry, any, action.Code, error) {
	refuse := func(code action.Code, reason string) (action.Entry, any, action.Code, error) {
		return nil, nil, code, oops.In("remote").
			With("operation", "accept_peer_action").
			With("reason", reason).
			Wrap(errActionRefused)
	}

	if ValidateActionRequest(request) != nil {
		return refuse(action.CodeInvalidArgument, "invalid_request")
	}

	if VerifyIntentDigest(request) != nil {
		return refuse(action.CodeInvalidArgument, "intent_digest_mismatch")
	}

	if request.PeerID != opts.PeerID {
		return refuse(action.CodeTargetChanged, "peer_mismatch")
	}

	entry, ok := action.Lookup(request.Action)
	if !ok {
		return refuse(action.CodeUnsupported, "unknown_action")
	}

	if opts.Dispatcher == nil {
		return refuse(action.CodeUnsupported, "dispatcher_unavailable")
	}

	if opts.Allowed == nil || !opts.Allowed(request.Action) {
		return refuse(action.CodeForbidden, "action_not_allowed")
	}

	input, err := entry.DecodeInput(request.Input)
	if err != nil {
		return refuse(action.CodeInvalidArgument, "invalid_input")
	}

	if opts.Receipts == nil {
		return refuse(action.CodeUnavailable, "receipts_unavailable")
	}

	return entry, input, "", nil
}

func runPeerAction(
	ctx context.Context,
	dispatcher action.Dispatcher,
	entry action.Entry,
	request ActionRequest,
	input any,
) (ActionResult, error) {
	output, runErr := dispatcher.Dispatch(ctx, action.Invocation{
		Action: request.Action,
		At:     action.Local(),
		Caller: action.Caller{Client: "", Pane: "", Session: "", Width: "", Height: ""},
		Input:  input,
	})

	var (
		encoded   jsontext.Value
		encodeErr error
	)

	if output != nil {
		encoded, encodeErr = entry.EncodeOutput(output)
		if encodeErr != nil {
			encoded, encodeErr = nil, oops.In("remote").
				With("operation", "encode_peer_output").
				Wrap(encodeErr)
		}
	}

	if runErr == nil && encodeErr != nil {
		return ActionResult{
			InvocationID: request.InvocationID,
			Action:       request.Action,
			OK:           false,
			Code:         action.CodeUncertain,
			Output:       nil,
		}, encodeErr
	}

	if runErr == nil {
		return ActionResult{
			InvocationID: request.InvocationID,
			Action:       request.Action,
			OK:           true,
			Code:         "",
			Output:       encoded,
		}, nil
	}

	code := action.CodeOf(runErr)
	if ctx.Err() != nil {
		code = action.CodeUncertain
	}

	return ActionResult{
		InvocationID: request.InvocationID,
		Action:       request.Action,
		OK:           false,
		Code:         code,
		Output:       encoded,
	}, errors.Join(
		runErr,
		encodeErr,
	)
}

func knownAction(id action.ID) action.ID {
	if id.Valid() {
		return id
	}

	return ""
}

func admissionCode(err error) action.Code {
	switch {
	case errors.Is(err, ErrInvocationConflict):
		return action.CodeConflict
	case errors.Is(err, ErrInvalidFrame):
		return action.CodeInvalidArgument
	default:
		return action.CodeUnavailable
	}
}
