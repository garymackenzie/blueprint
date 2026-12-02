package relaymux

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Framed messages on a stream (trusted mode, ADR-0019 §3): a stream a
// trusted relay vouches for carries the agent's protobuf Frames, each
// prefixed by its length as a 4-byte big-endian number.

// ErrFrameTooLarge is returned for a framed message over the limit.
var ErrFrameTooLarge = errors.New("framed message too large")

// WriteFrame writes one length-prefixed message in a single Write.
func WriteFrame(w io.Writer, msg []byte) error {
	if uint64(len(msg)) > 1<<31 {
		return ErrFrameTooLarge
	}
	buf := make([]byte, 4, 4+len(msg))
	binary.BigEndian.PutUint32(buf, uint32(len(msg))) //nolint:gosec // checked above
	_, err := w.Write(append(buf, msg...))
	return err
}

// ReadFrame reads one length-prefixed message of at most max bytes.
func ReadFrame(r io.Reader, max int) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if max < 0 || int64(n) > int64(max) {
		return nil, fmt.Errorf("%w: %d bytes, limit %d", ErrFrameTooLarge, n, max)
	}
	msg := make([]byte, n)
	if _, err := io.ReadFull(r, msg); err != nil {
		return nil, fmt.Errorf("reading framed message: %w", err)
	}
	return msg, nil
}
