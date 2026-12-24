//go:build linux || darwin

package pickeripc

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

const (
	Magic           uint32 = 0x53455348
	ProtocolVersion uint16 = 2

	FrameHello    byte = 1
	FrameResize   byte = 2
	FrameFallback byte = 3
	FrameReady    byte = 4
	FrameExit     byte = 5
	FrameExec     byte = 6

	frameHeaderSize  = 5
	maxFramePayload  = 256 * 1024
	helloHeaderBytes = 20
	uint16Bytes      = 2
	uint32Bytes      = 4
	resizeBytes      = 4
	exitBytes        = 1
	socketHashBytes  = 6
	maxHelloStrings  = 512
	controlBufBytes  = 64
	expectedFDCount  = 2
	maxUint16        = 0xffff
	mathMaxInt64     = 1<<63 - 1
)

var (
	ErrInvalidFrame   = errors.New("invalid picker ipc frame")
	ErrInvalidMagic   = errors.New("invalid picker ipc magic")
	ErrVersion        = errors.New("unsupported picker ipc version")
	ErrMissingTTY     = errors.New("picker ipc hello did not carry tty descriptors")
	ErrFrameTooLarge  = errors.New("picker ipc frame exceeds size limit")
	ErrStringLimit    = errors.New("picker ipc hello exceeds string limit")
	ErrInvalidPayload = errors.New("invalid picker ipc payload")
)

type Hello struct {
	BuildID            string
	Width              uint16
	Height             uint16
	LaunchedAtUnixNano int64
	Args               []string
	Env                []string
}

type ExecPlan struct {
	Argv []string
	Env  []string
}

func ShimExecutable(seshExecutable string) (string, bool) {
	if seshExecutable == "" {
		return "", false
	}

	candidate := filepath.Join(filepath.Dir(seshExecutable), "sesh-popup")

	info, err := os.Stat(candidate)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return "", false
	}

	return candidate, true
}

func SocketPath(runtimeDir string, tmuxSocket string) string {
	if tmuxSocket == "" {
		return ""
	}

	if runtimeDir == "" {
		runtimeDir = defaultRuntimeDir()
	}

	if runtimeDir == "" {
		return ""
	}

	sum := sha256.Sum256([]byte(filepath.Clean(tmuxSocket)))

	return filepath.Join(
		runtimeDir,
		"sesh-picker-"+hex.EncodeToString(sum[:socketHashBytes])+".sock",
	)
}

func EncodeHello(hello Hello) ([]byte, error) {
	if len(hello.Args) > maxHelloStrings || len(hello.Env) > maxHelloStrings ||
		len(hello.Args) > maxUint16 || len(hello.Env) > maxUint16 {
		return nil, ErrStringLimit
	}

	size := helloHeaderBytes + uint16Bytes + uint32Bytes + len(hello.BuildID)
	for _, arg := range hello.Args {
		size += uint32Bytes + len(arg)
	}

	for _, env := range hello.Env {
		size += uint32Bytes + len(env)
	}

	if size > maxFramePayload {
		return nil, ErrFrameTooLarge
	}

	buf := make([]byte, 0, size)
	buf = binary.BigEndian.AppendUint32(buf, Magic)
	buf = binary.BigEndian.AppendUint16(buf, ProtocolVersion)
	buf = binary.BigEndian.AppendUint16(buf, hello.Width)
	buf = binary.BigEndian.AppendUint16(buf, hello.Height)
	buf = binary.BigEndian.AppendUint64(buf, checkedUnixNano(hello.LaunchedAtUnixNano))
	buf = binary.BigEndian.AppendUint16(buf, checkedUint16(len(hello.Args)))

	for _, arg := range hello.Args {
		buf = appendLengthPrefixed(buf, arg)
	}

	buf = binary.BigEndian.AppendUint16(buf, checkedUint16(len(hello.Env)))
	for _, env := range hello.Env {
		buf = appendLengthPrefixed(buf, env)
	}

	buf = appendLengthPrefixed(buf, hello.BuildID)

	return buf, nil
}

func DecodeHello(payload []byte) (Hello, error) {
	var hello Hello

	if len(payload) < helloHeaderBytes {
		return hello, ErrInvalidPayload
	}

	if binary.BigEndian.Uint32(payload[0:4]) != Magic {
		return hello, ErrInvalidMagic
	}

	if binary.BigEndian.Uint16(payload[4:6]) != ProtocolVersion {
		return hello, ErrVersion
	}

	hello.Width = binary.BigEndian.Uint16(payload[6:8])
	hello.Height = binary.BigEndian.Uint16(payload[8:10])
	hello.LaunchedAtUnixNano = decodeUnixNano(binary.BigEndian.Uint64(payload[10:18]))
	argc := int(binary.BigEndian.Uint16(payload[18:20]))

	rest := payload[20:]

	args, rest, err := readStringList(rest, argc)
	if err != nil {
		return hello, err
	}

	hello.Args = args

	if len(rest) < uint16Bytes {
		return hello, ErrInvalidPayload
	}

	envc := int(binary.BigEndian.Uint16(rest[0:uint16Bytes]))
	rest = rest[uint16Bytes:]

	env, rest, err := readStringList(rest, envc)
	if err != nil {
		return hello, err
	}

	hello.Env = env

	buildID, rest, err := readLengthPrefixed(rest)
	if err != nil || len(rest) != 0 {
		return hello, ErrInvalidPayload
	}

	hello.BuildID = buildID

	return hello, nil
}

func WriteHello(conn *net.UnixConn, hello Hello, stdinFD int, stdoutFD int) error {
	payload, err := EncodeHello(hello)
	if err != nil {
		return err
	}

	frame := make([]byte, frameHeaderSize+len(payload))
	frame[0] = FrameHello
	binary.BigEndian.PutUint32(frame[1:frameHeaderSize], checkedUint32(len(payload)))
	copy(frame[frameHeaderSize:], payload)

	oob := unix.UnixRights(stdinFD, stdoutFD)

	sent, oobSent, err := conn.WriteMsgUnix(frame, oob, nil)
	if err != nil {
		return fmt.Errorf("write picker ipc hello: %w", err)
	}

	if oobSent != len(oob) {
		return fmt.Errorf("write picker ipc rights: %w", io.ErrShortWrite)
	}

	for sent < len(frame) {
		n, writeErr := conn.Write(frame[sent:])
		if writeErr != nil {
			return fmt.Errorf("write picker ipc hello tail: %w", writeErr)
		}

		sent += n
	}

	return nil
}

func ReadHello(conn *net.UnixConn) (Hello, *os.File, *os.File, error) {
	var (
		hello Hello
		hdr   [frameHeaderSize]byte
		oob   [controlBufBytes]byte
	)

	n, oobn, _, _, err := conn.ReadMsgUnix(hdr[:], oob[:])
	if err != nil {
		return hello, nil, nil, fmt.Errorf("read picker ipc hello: %w", err)
	}

	fds, fdErr := parseRightsFDs(oob[:oobn])
	if fdErr != nil {
		return hello, nil, nil, fdErr
	}

	if n < frameHeaderSize {
		if _, err := io.ReadFull(conn, hdr[n:]); err != nil {
			closeFDs(fds)

			return hello, nil, nil, fmt.Errorf("read picker ipc hello header: %w", err)
		}
	}

	if hdr[0] != FrameHello {
		closeFDs(fds)

		return hello, nil, nil, ErrInvalidFrame
	}

	length := binary.BigEndian.Uint32(hdr[1:frameHeaderSize])
	if length > maxFramePayload {
		closeFDs(fds)

		return hello, nil, nil, ErrFrameTooLarge
	}

	payload := make([]byte, length)
	if _, err := io.ReadFull(conn, payload); err != nil {
		closeFDs(fds)

		return hello, nil, nil, fmt.Errorf("read picker ipc hello payload: %w", err)
	}

	hello, err = DecodeHello(payload)
	if err != nil {
		closeFDs(fds)

		return hello, nil, nil, err
	}

	if len(fds) != expectedFDCount {
		closeFDs(fds)

		return hello, nil, nil, ErrMissingTTY
	}

	stdinFile := os.NewFile(uintptr(fds[0]), "popup-stdin")
	stdoutFile := os.NewFile(uintptr(fds[1]), "popup-stdout")

	return hello, stdinFile, stdoutFile, nil
}

func WriteFrame(w io.Writer, kind byte, payload []byte) error {
	if len(payload) > maxFramePayload {
		return ErrFrameTooLarge
	}

	var hdr [frameHeaderSize]byte

	hdr[0] = kind
	binary.BigEndian.PutUint32(hdr[1:frameHeaderSize], checkedUint32(len(payload)))

	if _, err := w.Write(hdr[:]); err != nil {
		return fmt.Errorf("write picker ipc frame header: %w", err)
	}

	if len(payload) == 0 {
		return nil
	}

	if _, err := w.Write(payload); err != nil {
		return fmt.Errorf("write picker ipc frame payload: %w", err)
	}

	return nil
}

func ReadFrame(r io.Reader) (byte, []byte, error) {
	var hdr [frameHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, fmt.Errorf("read picker ipc frame header: %w", err)
	}

	length := binary.BigEndian.Uint32(hdr[1:frameHeaderSize])
	if length > maxFramePayload {
		return 0, nil, ErrFrameTooLarge
	}

	if length == 0 {
		return hdr[0], nil, nil
	}

	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, fmt.Errorf("read picker ipc frame payload: %w", err)
	}

	return hdr[0], payload, nil
}

func EncodeResize(width uint16, height uint16) []byte {
	buf := make([]byte, resizeBytes)
	binary.BigEndian.PutUint16(buf[0:2], width)
	binary.BigEndian.PutUint16(buf[2:4], height)

	return buf
}

func DecodeResize(payload []byte) (uint16, uint16, error) {
	if len(payload) != resizeBytes {
		return 0, 0, ErrInvalidPayload
	}

	return binary.BigEndian.Uint16(payload[0:2]), binary.BigEndian.Uint16(payload[2:4]), nil
}

func EncodeExit(code byte) []byte {
	return []byte{code}
}

func DecodeExit(payload []byte) (byte, error) {
	if len(payload) != exitBytes {
		return 0, ErrInvalidPayload
	}

	return payload[0], nil
}

func EncodeExec(plan ExecPlan) ([]byte, error) {
	if len(plan.Argv) == 0 {
		return nil, ErrInvalidPayload
	}

	if len(plan.Argv) > maxHelloStrings || len(plan.Env) > maxHelloStrings ||
		len(plan.Argv) > maxUint16 || len(plan.Env) > maxUint16 {
		return nil, ErrStringLimit
	}

	size := uint16Bytes + uint16Bytes
	for _, arg := range plan.Argv {
		size += uint32Bytes + len(arg)
	}

	for _, env := range plan.Env {
		size += uint32Bytes + len(env)
	}

	if size > maxFramePayload {
		return nil, ErrFrameTooLarge
	}

	buf := make([]byte, 0, size)
	buf = binary.BigEndian.AppendUint16(buf, checkedUint16(len(plan.Argv)))

	for _, arg := range plan.Argv {
		buf = appendLengthPrefixed(buf, arg)
	}

	buf = binary.BigEndian.AppendUint16(buf, checkedUint16(len(plan.Env)))
	for _, env := range plan.Env {
		buf = appendLengthPrefixed(buf, env)
	}

	return buf, nil
}

func DecodeExec(payload []byte) (ExecPlan, error) {
	var plan ExecPlan

	if len(payload) < uint16Bytes {
		return plan, ErrInvalidPayload
	}

	argc := int(binary.BigEndian.Uint16(payload[0:uint16Bytes]))
	if argc == 0 {
		return plan, ErrInvalidPayload
	}

	argv, rest, err := readStringList(payload[uint16Bytes:], argc)
	if err != nil {
		return plan, err
	}

	if len(rest) < uint16Bytes {
		return plan, ErrInvalidPayload
	}

	envc := int(binary.BigEndian.Uint16(rest[0:uint16Bytes]))

	env, rest, err := readStringList(rest[uint16Bytes:], envc)
	if err != nil || len(rest) != 0 {
		return plan, ErrInvalidPayload
	}

	plan.Argv = argv
	plan.Env = env

	return plan, nil
}

func checkedUint16(n int) uint16 {
	if n <= 0 {
		return 0
	}

	if n > maxUint16 {
		return maxUint16
	}

	return uint16(n)
}

func checkedUint32(n int) uint32 {
	if n <= 0 {
		return 0
	}

	if n > maxFramePayload {
		return maxFramePayload
	}

	return uint32(n)
}

func checkedUnixNano(ns int64) uint64 {
	if ns <= 0 {
		return 0
	}

	return uint64(ns)
}

func decodeUnixNano(ns uint64) int64 {
	if ns > mathMaxInt64 {
		return 0
	}

	return int64(ns)
}

func appendLengthPrefixed(dst []byte, value string) []byte {
	dst = binary.BigEndian.AppendUint32(dst, checkedUint32(len(value)))

	return append(dst, value...)
}

func readLengthPrefixed(src []byte) (string, []byte, error) {
	if len(src) < uint32Bytes {
		return "", nil, ErrInvalidPayload
	}

	size := int(binary.BigEndian.Uint32(src[0:uint32Bytes]))
	src = src[uint32Bytes:]

	if size < 0 || size > len(src) {
		return "", nil, ErrInvalidPayload
	}

	return string(src[:size]), src[size:], nil
}

func readStringList(src []byte, count int) ([]string, []byte, error) {
	if count < 0 || count > maxHelloStrings {
		return nil, nil, ErrStringLimit
	}

	items := make([]string, 0, count)
	rest := src

	for range count {
		var (
			item string
			err  error
		)

		item, rest, err = readLengthPrefixed(rest)
		if err != nil {
			return nil, nil, err
		}

		items = append(items, item)
	}

	return items, rest, nil
}

func parseRightsFDs(oob []byte) ([]int, error) {
	if len(oob) == 0 {
		return nil, ErrMissingTTY
	}

	messages, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, ErrMissingTTY
	}

	var fds []int

	for _, message := range messages {
		parsed, parseErr := unix.ParseUnixRights(&message)
		if parseErr != nil {
			closeFDs(fds)

			return nil, ErrMissingTTY
		}

		fds = append(fds, parsed...)
	}

	return fds, nil
}

func closeFDs(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}

func defaultRuntimeDir() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" && filepath.IsAbs(dir) {
		return dir
	}

	tmp := os.TempDir()
	if tmp == "" {
		return ""
	}

	return filepath.Join(tmp, "sesh-"+strconv.Itoa(os.Getuid()))
}
