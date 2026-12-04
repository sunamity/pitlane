package docker

import (
	"encoding/binary"
	"fmt"
	"io"
)

// Stream ids in the multiplexed log format.
const (
	StreamStdin  = 0
	StreamStdout = 1
	StreamStderr = 2
)

// Demux copies a log stream from ContainerLogs into stdout and stderr (either may be nil to drop
// it; both may be the same writer to keep the original interleaving). The multiplexed format is
// frames of an 8-byte header [stream, 0, 0, 0, size uint32 big-endian] followed by size bytes.
// A TTY (raw) stream is copied to stdout as is.
func Demux(r io.Reader, stdout, stderr io.Writer) error {
	if rs, ok := r.(*rawStream); ok {
		if stdout == nil {
			stdout = io.Discard
		}
		_, err := io.Copy(stdout, rs.ReadCloser)
		return err
	}
	var hdr [8]byte
	buf := make([]byte, 32<<10)
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			if err == io.ErrUnexpectedEOF {
				return fmt.Errorf("docker log stream: truncated frame header")
			}
			return err
		}
		var w io.Writer
		switch hdr[0] {
		case StreamStdin, StreamStdout:
			w = stdout
		case StreamStderr:
			w = stderr
		default:
			return fmt.Errorf("docker log stream: bad stream id %d", hdr[0])
		}
		if w == nil {
			w = io.Discard
		}
		n := int64(binary.BigEndian.Uint32(hdr[4:]))
		for n > 0 {
			chunk := buf
			if int64(len(chunk)) > n {
				chunk = chunk[:n]
			}
			m, err := io.ReadFull(r, chunk)
			if m > 0 {
				if _, werr := w.Write(chunk[:m]); werr != nil {
					return werr
				}
			}
			if err != nil {
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					return fmt.Errorf("docker log stream: truncated frame")
				}
				return err
			}
			n -= int64(m)
		}
	}
}

// Frame encodes one multiplexed frame (for tests and fakes).
func Frame(stream byte, p []byte) []byte {
	out := make([]byte, 8+len(p))
	out[0] = stream
	binary.BigEndian.PutUint32(out[4:], uint32(len(p)))
	copy(out[8:], p)
	return out
}
