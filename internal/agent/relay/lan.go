package relay

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"google.golang.org/protobuf/proto"

	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
)

// Magic starts every LAN connection to a relay (ADR-0019).
const Magic = "BPRL1\n"

// maxPreamble bounds a LanOpen or LanReply message.
const maxPreamble = 1 << 10

// ErrBadPreamble is returned for a LAN connection that doesn't start with
// the relay preamble.
var ErrBadPreamble = errors.New("not a relay preamble")

// WriteOpen sends the node's preamble: the magic and a LanOpen.
func WriteOpen(w io.Writer, m *relayv1.LanOpen) error {
	return writeMsg(w, []byte(Magic), m)
}

// ReadOpen reads a node's preamble.
func ReadOpen(r *bufio.Reader) (*relayv1.LanOpen, error) {
	magic := make([]byte, len(Magic))
	if _, err := io.ReadFull(r, magic); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadPreamble, err)
	}
	if string(magic) != Magic {
		return nil, ErrBadPreamble
	}
	m := &relayv1.LanOpen{}
	return m, readMsg(r, m)
}

// WriteReply sends the relay's answer.
func WriteReply(w io.Writer, m *relayv1.LanReply) error { return writeMsg(w, nil, m) }

// ReadReply reads the relay's answer.
func ReadReply(r *bufio.Reader) (*relayv1.LanReply, error) {
	m := &relayv1.LanReply{}
	return m, readMsg(r, m)
}

func writeMsg(w io.Writer, prefix []byte, m proto.Message) error {
	data, err := proto.Marshal(m)
	if err != nil {
		return err
	}
	buf := append(prefix, binary.AppendUvarint(nil, uint64(len(data)))...) //nolint:gocritic // prefix is a fresh slice or nil
	_, err = w.Write(append(buf, data...))
	return err
}

func readMsg(r *bufio.Reader, m proto.Message) error {
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBadPreamble, err)
	}
	if n > maxPreamble {
		return fmt.Errorf("%w: %d-byte message", ErrBadPreamble, n)
	}
	data := make([]byte, n)
	if _, err = io.ReadFull(r, data); err != nil {
		return fmt.Errorf("%w: %w", ErrBadPreamble, err)
	}
	if err = proto.Unmarshal(data, m); err != nil {
		return fmt.Errorf("%w: %w", ErrBadPreamble, err)
	}
	return nil
}
