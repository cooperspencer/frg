package ci

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func TestDebugFrameRoundTrip(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	if err := WriteDebugData(&buf, []byte("hello world")); err != nil {
		t.Fatal(err)
	}
	if err := WriteDebugResize(&buf, 120, 40); err != nil {
		t.Fatal(err)
	}
	if err := WriteDebugFrame(&buf, DebugFrameEOF, nil); err != nil {
		t.Fatal(err)
	}
	if err := WriteDebugError(&buf, "boom"); err != nil {
		t.Fatal(err)
	}
	if err := WriteDebugExit(&buf, 42); err != nil {
		t.Fatal(err)
	}

	typ, payload, err := ReadDebugFrame(&buf)
	if err != nil || typ != DebugFrameData || string(payload) != "hello world" {
		t.Fatalf("data frame: %x %q %v", typ, payload, err)
	}
	typ, payload, err = ReadDebugFrame(&buf)
	if err != nil || typ != DebugFrameResize {
		t.Fatalf("resize frame: %x %v", typ, err)
	}
	cols, rows, err := ParseDebugResize(payload)
	if err != nil || cols != 120 || rows != 40 {
		t.Fatalf("resize payload: %d %d %v", cols, rows, err)
	}
	typ, payload, err = ReadDebugFrame(&buf)
	if err != nil || typ != DebugFrameEOF || len(payload) != 0 {
		t.Fatalf("eof frame: %x %d %v", typ, len(payload), err)
	}
	typ, payload, err = ReadDebugFrame(&buf)
	if err != nil || typ != DebugFrameError || string(payload) != "boom" {
		t.Fatalf("error frame: %x %q %v", typ, payload, err)
	}
	typ, payload, err = ReadDebugFrame(&buf)
	if err != nil || typ != DebugFrameExit {
		t.Fatalf("exit frame: %x %v", typ, err)
	}
	code, err := ParseDebugExit(payload)
	if err != nil || code != 42 {
		t.Fatalf("exit code: %d %v", code, err)
	}
}

func TestDebugFrameSizeBounds(t *testing.T) {
	t.Parallel()

	oversized := make([]byte, MaxDebugFrameSize+1)
	if err := WriteDebugFrame(&bytes.Buffer{}, DebugFrameData, oversized); !errors.Is(err, ErrDebugFrameTooLarge) {
		t.Fatalf("expected ErrDebugFrameTooLarge on write, got %v", err)
	}

	// WriteDebugData splits payloads larger than MaxDebugFrameSize cleanly.
	var buf bytes.Buffer
	big := bytes.Repeat([]byte("a"), MaxDebugFrameSize+123)
	if err := WriteDebugData(&buf, big); err != nil {
		t.Fatal(err)
	}
	var got []byte
	frames := 0
	for buf.Len() > 0 {
		typ, payload, err := ReadDebugFrame(&buf)
		if err != nil || typ != DebugFrameData {
			t.Fatalf("chunk %d: %x %v", frames, typ, err)
		}
		got = append(got, payload...)
		frames++
	}
	if frames != 2 || !bytes.Equal(got, big) {
		t.Fatalf("expected 2 chunks matching payload, got %d frames, len=%d", frames, len(got))
	}

	// Malicious peer claiming a frame > MaxDebugFrameSize must be rejected before allocating.
	var bad [5]byte
	bad[0] = DebugFrameData
	binary.BigEndian.PutUint32(bad[1:], MaxDebugFrameSize+1)
	if _, _, err := ReadDebugFrame(bytes.NewReader(bad[:])); !errors.Is(err, ErrDebugFrameTooLarge) {
		t.Fatalf("expected ErrDebugFrameTooLarge on read, got %v", err)
	}
}
