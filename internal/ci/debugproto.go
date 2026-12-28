package ci

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// DebugUpgradeProtocol is the HTTP/1.1 Upgrade protocol name for interactive
// job debug streams between server, runner, and API clients.
const DebugUpgradeProtocol = "frg-debug"

// MaxDebugFrameSize strictly bounds memory allocated for a single framed
// message on an interactive debug stream.
const MaxDebugFrameSize = 64 << 10 // 64 KiB

// Frame types for the interactive job debug wire protocol.
// Every frame is encoded as: 1-byte type || 4-byte big-endian length || payload.
const (
	DebugFrameData   byte = 0x01 // raw stdin/stdout bytes
	DebugFrameResize byte = 0x02 // cols(uint16 BE) || rows(uint16 BE)
	DebugFrameExit   byte = 0x03 // exit code (int32 BE)
	DebugFrameError  byte = 0x04 // UTF-8 error message
	DebugFrameEOF    byte = 0x05 // client stdin EOF (0-byte payload)
)

// ErrDebugFrameTooLarge is returned when a peer sends a frame exceeding MaxDebugFrameSize.
var ErrDebugFrameTooLarge = errors.New("debug frame exceeds maximum size")

// DebugSessionRequest is delivered from server to runner in the job heartbeat
// response when an authorized user requests an interactive debug shell.
type DebugSessionRequest struct {
	ID   string `json:"id"`
	Cols int    `json:"cols,omitempty"`
	Rows int    `json:"rows,omitempty"`
	PTY  bool   `json:"pty,omitempty"`
	Term string `json:"term,omitempty"`
}

// WriteDebugFrame writes a single framed message.
func WriteDebugFrame(w io.Writer, typ byte, payload []byte) error {
	if len(payload) > MaxDebugFrameSize {
		return ErrDebugFrameTooLarge
	}
	var hdr [5]byte
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// ReadDebugFrame reads one framed message, enforcing MaxDebugFrameSize.
func ReadDebugFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxDebugFrameSize {
		return 0, nil, fmt.Errorf("%w: %d bytes", ErrDebugFrameTooLarge, n)
	}
	if n == 0 {
		return hdr[0], nil, nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return hdr[0], buf, nil
}

// WriteDebugData writes arbitrary bytes as one or more DebugFrameData frames.
func WriteDebugData(w io.Writer, data []byte) error {
	for len(data) > 0 {
		chunk := data
		if len(chunk) > MaxDebugFrameSize {
			chunk = chunk[:MaxDebugFrameSize]
		}
		if err := WriteDebugFrame(w, DebugFrameData, chunk); err != nil {
			return err
		}
		data = data[len(chunk):]
	}
	return nil
}

// WriteDebugResize writes a terminal window-resize frame.
func WriteDebugResize(w io.Writer, cols, rows int) error {
	c := clampUint16(cols)
	r := clampUint16(rows)
	var buf [4]byte
	binary.BigEndian.PutUint16(buf[0:2], c)
	binary.BigEndian.PutUint16(buf[2:4], r)
	return WriteDebugFrame(w, DebugFrameResize, buf[:])
}

// ParseDebugResize decodes a DebugFrameResize payload.
func ParseDebugResize(payload []byte) (cols, rows int, err error) {
	if len(payload) != 4 {
		return 0, 0, fmt.Errorf("invalid resize frame length %d", len(payload))
	}
	return int(binary.BigEndian.Uint16(payload[0:2])), int(binary.BigEndian.Uint16(payload[2:4])), nil
}

// WriteDebugExit writes a process exit-code frame.
func WriteDebugExit(w io.Writer, code int) error {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], uint32(int32(code)))
	return WriteDebugFrame(w, DebugFrameExit, buf[:])
}

// ParseDebugExit decodes a DebugFrameExit payload.
func ParseDebugExit(payload []byte) (int, error) {
	if len(payload) != 4 {
		return -1, fmt.Errorf("invalid exit frame length %d", len(payload))
	}
	return int(int32(binary.BigEndian.Uint32(payload))), nil
}

// WriteDebugError writes an error message frame (truncated to MaxDebugFrameSize).
func WriteDebugError(w io.Writer, msg string) error {
	b := []byte(msg)
	if len(b) > MaxDebugFrameSize {
		b = b[:MaxDebugFrameSize]
	}
	return WriteDebugFrame(w, DebugFrameError, b)
}

func clampUint16(v int) uint16 {
	if v < 0 {
		return 0
	}
	if v > 65535 {
		return 65535
	}
	return uint16(v)
}
