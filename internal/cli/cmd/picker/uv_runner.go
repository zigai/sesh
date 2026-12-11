//go:build linux || darwin

package picker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
	"github.com/muesli/cancelreader"

	"github.com/zigai/sesh/internal/tui"
)

const (
	uvFrameInterval     = time.Second / renderFPS
	uvReadShutdownGrace = 200 * time.Millisecond
	uvMsgQueueSize      = 64
	uvResizeQueueSize   = 1
	uvEnterPopupSeq     = ansi.SetModeAltScreenSaveCursor +
		ansi.ResetModeTextCursorEnable +
		ansi.SetModeBracketedPaste +
		ansi.SetModeMouseAnyEvent +
		ansi.SetModeMouseExtSgr +
		ansi.SetModifyOtherKeys2 +
		"\x1b[>1u"
	uvLeavePopupSeq = ansi.ResetModifyOtherKeys +
		"\x1b[<1u" +
		ansi.ResetModeMouseButtonEvent +
		ansi.ResetModeMouseAnyEvent +
		ansi.ResetModeMouseExtSgr +
		ansi.ResetModeBracketedPaste +
		ansi.ResetModeAltScreenSaveCursor +
		ansi.SetModeTextCursorEnable
)

type uvRunOptions struct {
	Input   *os.File
	Output  *os.File
	Env     []string
	Width   int
	Height  int
	Profile colorprofile.Profile
	Resizes <-chan tea.WindowSizeMsg
}

type uvPopupRenderer struct {
	output         io.Writer
	scr            *uv.TerminalRenderer
	scrBuf         bytes.Buffer
	cellBuf        uv.ScreenBuffer
	width          int
	height         int
	entered        bool
	paintedContent bool
	lastContent    string
	lastFlush      time.Time
	dirty          bool
	pendingView    tea.View
}

type uvSession struct {
	model      *tui.Model
	opts       uvRunOptions
	renderer   *uvPopupRenderer
	msgs       chan tea.Msg
	errCh      chan error
	resizes    <-chan tea.WindowSizeMsg
	flushTimer *time.Timer
	prevState  *term.State
	stopInput  func()
}

func runUVPopup(
	ctx context.Context,
	model *tui.Model,
	opts uvRunOptions,
) (*tui.Model, error) {
	width, height := resolveUVSize(opts)
	model.SetSize(width, height)
	model.SetTerminal(opts.Output)
	model.SetExecRunner(func(cmd *exec.Cmd, callback func(error) tea.Msg) tea.Cmd {
		return func() tea.Msg {
			return tui.ExecRequestMsg{Cmd: cmd, Callback: callback}
		}
	})

	prevState, err := term.MakeRaw(opts.Input.Fd())
	if err != nil {
		return model, wrapPickerProgramError(err)
	}

	sess := &uvSession{
		model:      model,
		opts:       opts,
		renderer:   nil,
		msgs:       make(chan tea.Msg, uvMsgQueueSize),
		errCh:      make(chan error, 1),
		resizes:    nil,
		flushTimer: nil,
		prevState:  prevState,
		stopInput:  nil,
	}
	defer sess.restoreRaw()

	sess.renderer = newUVPopupRenderer(opts.Output, opts.Env, opts.Profile, width, height)

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	sess.stopInput, err = startUVInput(
		runCtx,
		opts.Input,
		envLookup(opts.Env, "TERM"),
		sess.msgs,
		sess.errCh,
	)
	if err != nil {
		return model, wrapPickerProgramError(err)
	}

	resizes, stopResizes := startUVResizeSource(opts.Output, opts.Resizes)
	defer stopResizes()

	sess.resizes = resizes

	sess.flushTimer = time.NewTimer(time.Hour)

	sess.flushTimer.Stop()
	defer sess.flushTimer.Stop()
	defer sess.cleanup()

	return sess.run(ctx, runCtx)
}

func (s *uvSession) cleanup() {
	if s.stopInput != nil {
		s.stopInput()
	}

	s.renderer.close()
}

func (s *uvSession) restoreRaw() {
	if s.prevState != nil {
		_ = term.Restore(s.opts.Input.Fd(), s.prevState)
		s.prevState = nil
	}
}

func (s *uvSession) dispatchCmd(runCtx context.Context, cmd tea.Cmd) {
	runUVCmd(runCtx, cmd, s.msgs, s.errCh)
}

func (s *uvSession) updateModel(runCtx context.Context, msg tea.Msg) {
	//nolint:contextcheck // Bubble Tea Model.Update carries lifecycle context on the model.
	updated, cmd := s.model.Update(msg)
	if typed, ok := updated.(*tui.Model); ok {
		s.model = typed
	}

	s.dispatchCmd(runCtx, cmd)
}

func (s *uvSession) run(ctx context.Context, runCtx context.Context) (*tui.Model, error) {
	err := s.loop(ctx, runCtx)

	return s.model, err
}

func (s *uvSession) loop(ctx context.Context, runCtx context.Context) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = recoveredPanic("run_picker_popup", value)
		}
	}()

	//nolint:contextcheck // Bubble Tea Model.Init carries lifecycle context on the model.
	s.dispatchCmd(runCtx, s.model.Init())

	if err := s.renderer.render(s.model.View(), s.flushTimer); err != nil {
		return wrapPickerProgramError(err)
	}

	for {
		done, err := s.step(ctx, runCtx)
		if done || err != nil {
			return err
		}
	}
}

func (s *uvSession) step(ctx context.Context, runCtx context.Context) (bool, error) {
	select {
	case <-runCtx.Done():
		return true, wrapPickerProgramError(ctx.Err())
	case inputErr := <-s.errCh:
		return true, filterUVInputError(inputErr)
	case size, ok := <-s.resizes:
		return false, s.handleResize(runCtx, size, ok)
	case <-s.flushTimer.C:
		if err := s.renderer.flushDirty(); err != nil {
			return true, wrapPickerProgramError(err)
		}

		return false, nil
	case msg := <-s.msgs:
		return s.handleMessage(runCtx, msg)
	}
}

func (s *uvSession) handleResize(runCtx context.Context, size tea.WindowSizeMsg, ok bool) error {
	if !ok {
		s.resizes = nil

		return nil
	}

	if size.Width <= 0 || size.Height <= 0 {
		return nil
	}

	s.renderer.resize(size.Width, size.Height)
	s.updateModel(runCtx, size)

	if err := s.renderer.render(s.model.View(), s.flushTimer); err != nil {
		return wrapPickerProgramError(err)
	}

	return nil
}

func (s *uvSession) handleMessage(runCtx context.Context, msg tea.Msg) (bool, error) {
	if msg == nil {
		return false, nil
	}

	switch typed := msg.(type) {
	case tea.QuitMsg, tea.InterruptMsg:
		return true, nil
	case tui.ExecRequestMsg:
		if err := s.handleExec(runCtx, typed); err != nil {
			return true, err
		}

		return false, nil
	default:
		s.updateModel(runCtx, msg)

		if err := s.renderer.render(s.model.View(), s.flushTimer); err != nil {
			return true, wrapPickerProgramError(err)
		}

		return false, nil
	}
}

func (s *uvSession) handleExec(runCtx context.Context, req tui.ExecRequestMsg) error {
	s.stopInput()
	s.renderer.close()
	s.restoreRaw()

	execErr := runUVExec(req.Cmd, s.opts.Input, s.opts.Output)

	nextState, rawErr := term.MakeRaw(s.opts.Input.Fd())
	if rawErr != nil {
		return wrapPickerProgramError(rawErr)
	}

	s.prevState = nextState

	s.renderer.reenter()

	nextStop, inputErr := startUVInput(
		runCtx,
		s.opts.Input,
		envLookup(s.opts.Env, "TERM"),
		s.msgs,
		s.errCh,
	)
	if inputErr != nil {
		return wrapPickerProgramError(inputErr)
	}

	s.stopInput = nextStop

	if req.Callback != nil {
		if cbMsg := req.Callback(execErr); cbMsg != nil {
			s.updateModel(runCtx, cbMsg)
		}
	}

	if err := s.renderer.render(s.model.View(), s.flushTimer); err != nil {
		return wrapPickerProgramError(err)
	}

	return nil
}

func filterUVInputError(err error) error {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, cancelreader.ErrCanceled) {
		return nil
	}

	return wrapPickerProgramError(err)
}

func newUVPopupRenderer(
	output io.Writer,
	env []string,
	profile colorprofile.Profile,
	width int,
	height int,
) *uvPopupRenderer {
	var emptyView tea.View

	r := &uvPopupRenderer{
		output:         output,
		scr:            nil,
		scrBuf:         bytes.Buffer{},
		cellBuf:        uv.NewScreenBuffer(width, height),
		width:          width,
		height:         height,
		entered:        false,
		paintedContent: false,
		lastContent:    "",
		lastFlush:      time.Time{},
		dirty:          false,
		pendingView:    emptyView,
	}
	r.scr = uv.NewTerminalRenderer(&r.scrBuf, env)
	r.scr.SetColorProfile(profile)
	r.scr.SetRelativeCursor(false)
	r.scr.SetFullscreen(true)

	return r
}

func (r *uvPopupRenderer) resize(width int, height int) {
	if width == r.width && height == r.height {
		return
	}

	r.width = width
	r.height = height
	r.scr.Erase()
	r.cellBuf.Touched = nil
	r.cellBuf.Resize(width, height)
}

func (r *uvPopupRenderer) render(view tea.View, flushTimer *time.Timer) error {
	r.pendingView = view
	r.dirty = true

	isRealContent := len(view.Content) > 1
	firstContent := !r.paintedContent && isRealContent

	if !r.entered || firstContent || time.Since(r.lastFlush) >= uvFrameInterval {
		stopTimer(flushTimer)

		return r.flushDirty()
	}

	remaining := max(uvFrameInterval-time.Since(r.lastFlush), time.Millisecond)

	stopTimer(flushTimer)
	flushTimer.Reset(remaining)

	return nil
}

func (r *uvPopupRenderer) isUnchanged(content string) bool {
	return r.entered && content == r.lastContent &&
		r.cellBuf.Width() == r.width && r.cellBuf.Height() == r.height
}

func (r *uvPopupRenderer) flushDirty() error {
	if !r.dirty {
		return nil
	}

	r.dirty = false
	view := r.pendingView

	if r.isUnchanged(view.Content) {
		return nil
	}

	r.cellBuf.Clear()

	if len(view.Content) > 0 {
		uv.NewStyledString(view.Content).Draw(&r.cellBuf, r.cellBuf.Bounds())
	}

	r.scr.Render(r.cellBuf.RenderBuffer)

	if err := r.scr.Flush(); err != nil {
		return err
	}

	if err := r.writeFrame(); err != nil {
		return err
	}

	r.lastContent = view.Content
	if len(view.Content) > 1 {
		r.paintedContent = true
	}

	r.lastFlush = time.Now()

	return nil
}

func (r *uvPopupRenderer) writeFrame() error {
	var out bytes.Buffer

	if !r.entered {
		out.WriteString(uvEnterPopupSeq)

		r.entered = true
	}

	if r.scrBuf.Len() > 0 {
		out.WriteString(ansi.SetModeSynchronizedOutput)
		out.Write(r.scrBuf.Bytes())
		out.WriteString(ansi.ResetModeSynchronizedOutput)
		r.scrBuf.Reset()
	}

	if out.Len() == 0 {
		return nil
	}

	_, err := r.output.Write(out.Bytes())

	return err
}

func (r *uvPopupRenderer) reenter() {
	r.entered = false
	r.lastContent = ""
	r.scr.Erase()
	r.cellBuf.Touched = nil
}

func (r *uvPopupRenderer) close() {
	if !r.entered {
		return
	}

	r.entered = false
	_, _ = io.WriteString(r.output, uvLeavePopupSeq)
}

func startUVInput(
	ctx context.Context,
	input *os.File,
	termName string,
	msgs chan<- tea.Msg,
	errCh chan<- error,
) (func(), error) {
	cr, err := uv.NewCancelReader(input)
	if err != nil {
		return nil, err
	}

	drv := uv.NewTerminalReader(cr, termName)
	drv.EscTimeout = escDisambiguateTimeoutMS * time.Millisecond

	rawEvents := make(chan uv.Event, uvMsgQueueSize)
	done := make(chan struct{})
	inputCtx, cancel := context.WithCancel(ctx)

	go func() {
		defer close(done)
		defer close(rawEvents)
		defer recoverUVPanic(inputCtx, "read_picker_input", errCh)

		streamErr := drv.StreamEvents(inputCtx, rawEvents)
		if streamErr == nil && inputCtx.Err() == nil {
			streamErr = io.EOF
		}

		if streamErr != nil {
			select {
			case errCh <- streamErr:
			default:
			}
		}
	}()

	go forwardUVEvents(inputCtx, rawEvents, msgs)

	stopped := false

	return func() {
		if stopped {
			return
		}

		stopped = true

		cancel()
		cr.Cancel()

		select {
		case <-done:
		case <-time.After(uvReadShutdownGrace):
		}

		_ = cr.Close()
	}, nil
}

func forwardUVEvents(ctx context.Context, rawEvents <-chan uv.Event, msgs chan<- tea.Msg) {
	for ev := range rawEvents {
		msg := translateUVEvent(ev)
		if msg == nil {
			continue
		}

		select {
		case msgs <- msg:
		case <-ctx.Done():
			return
		}
	}
}

func translateUVEvent(ev uv.Event) tea.Msg {
	if msg := translateUVInputEvent(ev); msg != nil {
		return msg
	}

	return translateUVTerminalEvent(ev)
}

func translateUVInputEvent(ev uv.Event) tea.Msg {
	switch e := ev.(type) {
	case uv.KeyPressEvent:
		return tea.KeyPressMsg(e)
	case uv.KeyReleaseEvent:
		return tea.KeyReleaseMsg(e)
	case uv.MouseClickEvent:
		return tea.MouseClickMsg(e)
	case uv.MouseMotionEvent:
		return tea.MouseMotionMsg(e)
	case uv.MouseReleaseEvent:
		return tea.MouseReleaseMsg(e)
	case uv.MouseWheelEvent:
		return tea.MouseWheelMsg(e)
	default:
		return nil
	}
}

func translateUVTerminalEvent(ev uv.Event) tea.Msg {
	switch e := ev.(type) {
	case uv.PasteEvent:
		return tea.PasteMsg(e)
	case uv.PasteStartEvent:
		return tea.PasteStartMsg(e)
	case uv.PasteEndEvent:
		return tea.PasteEndMsg(e)
	case uv.FocusEvent:
		return tea.FocusMsg(e)
	case uv.BlurEvent:
		return tea.BlurMsg(e)
	case uv.WindowSizeEvent:
		return tea.WindowSizeMsg(e)
	case uv.KeyboardEnhancementsEvent:
		return tea.KeyboardEnhancementsMsg(e)
	case uv.ModeReportEvent:
		return tea.ModeReportMsg(e)
	default:
		return nil
	}
}

func runUVCmd(ctx context.Context, cmd tea.Cmd, msgs chan<- tea.Msg, errCh chan<- error) {
	if cmd == nil {
		return
	}

	go func() {
		defer recoverUVPanic(ctx, "run_picker_command", errCh)

		msg := cmd()
		if msg == nil {
			return
		}

		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, sub := range batch {
				runUVCmd(ctx, sub, msgs, errCh)
			}

			return
		}

		select {
		case msgs <- msg:
		case <-ctx.Done():
		}
	}()
}

func recoverUVPanic(ctx context.Context, operation string, errCh chan<- error) {
	value := recover()
	if value == nil {
		return
	}

	select {
	case errCh <- recoveredPanic(operation, value):
	case <-ctx.Done():
	}
}

func startUVResizeSource(
	output *os.File,
	external <-chan tea.WindowSizeMsg,
) (<-chan tea.WindowSizeMsg, func()) {
	if external != nil {
		return external, func() {}
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGWINCH)

	out := make(chan tea.WindowSizeMsg, uvResizeQueueSize)
	done := make(chan struct{})

	go func() {
		defer close(out)

		for {
			select {
			case <-done:
				return
			case <-sigCh:
				if w, h, err := term.GetSize(output.Fd()); err == nil && w > 0 && h > 0 {
					coalesceResize(out, tea.WindowSizeMsg{Width: w, Height: h})
				}
			}
		}
	}()

	return out, func() {
		signal.Stop(sigCh)
		close(done)
	}
}

func resolveUVSize(opts uvRunOptions) (int, int) {
	if opts.Width > 0 && opts.Height > 0 {
		return opts.Width, opts.Height
	}

	if opts.Output != nil {
		if w, h, err := term.GetSize(opts.Output.Fd()); err == nil && w > 0 && h > 0 {
			return w, h
		}
	}

	return popupAgentsDefaultWidth, popupAgentsDefaultHeight
}

func runUVExec(cmd *exec.Cmd, input *os.File, output *os.File) error {
	if cmd == nil {
		return nil
	}

	if cmd.Stdin == nil {
		cmd.Stdin = input
	}

	if cmd.Stdout == nil {
		cmd.Stdout = output
	}

	if cmd.Stderr == nil {
		cmd.Stderr = output
	}

	return cmd.Run()
}

func envLookup(environ []string, key string) string {
	prefix := key + "="
	for _, entry := range environ {
		if value, ok := strings.CutPrefix(entry, prefix); ok {
			return value
		}
	}

	return ""
}

func terminalFiles(input io.Reader, output io.Writer) (*os.File, *os.File, bool) {
	inFile, ok := input.(*os.File)
	if !ok || !term.IsTerminal(inFile.Fd()) {
		return nil, nil, false
	}

	var outFile *os.File

	switch typed := output.(type) {
	case *os.File:
		outFile = typed
	case interface{ File() *os.File }:
		outFile = typed.File()
	}

	if outFile == nil || !term.IsTerminal(outFile.Fd()) {
		return nil, nil, false
	}

	return inFile, outFile, true
}

func stopTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}
