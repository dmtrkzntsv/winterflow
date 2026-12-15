package dockerapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// maxFrame bounds one multiplexed frame's payload.
const maxFrame = 16 << 20

// maxErrorFrame caps how much of a daemon error frame (stream type 3) is
// read into memory.
const maxErrorFrame = 1 << 10

// ExecStart starts the exec and copies its demultiplexed stdout and stderr
// to w in arrival order until the stream ends. started is called once, when
// the daemon's 101/200 response head has been read (the daemon has accepted
// the start); it is not called when the start is refused.
//
// The request is written on a connection of its own, so the upgraded (101)
// connection can be read directly. Only the dial, the write and the head
// read are bounded by 30 s; the stream itself runs until it ends or ctx is
// done, which closes the connection and returns ctx's error. The end of the
// stream says nothing about the process: its exit code comes from
// ExecInspect.
func (c *Client) ExecStart(ctx context.Context, execID string, w io.Writer, started func()) error {
	headCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	prefix, err := c.prefix(headCtx)
	if err != nil {
		return err
	}
	conn, err := c.dial(headCtx, "", "")
	if err != nil {
		return fmt.Errorf("docker exec start: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(callTimeout))

	req, err := http.NewRequest(http.MethodPost, prefix+"/exec/"+url.PathEscape(execID)+"/start",
		strings.NewReader(`{"Detach":false,"Tty":false}`))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		return streamErr(ctx, fmt.Errorf("docker exec start: %w", err))
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return streamErr(ctx, fmt.Errorf("docker exec start: %w", err))
	}
	defer resp.Body.Close()

	var stream io.Reader
	switch resp.StatusCode {
	case http.StatusSwitchingProtocols:
		stream = br
	case http.StatusOK:
		stream = resp.Body
	default:
		return statusError(resp)
	}
	_ = conn.SetDeadline(time.Time{})
	if started != nil {
		started()
	}
	if err := demux(stream, w); err != nil {
		return streamErr(ctx, err)
	}
	return nil
}

// streamErr prefers ctx's error: a read that failed because ctx closed the
// connection is a cancel, not a broken stream.
func streamErr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

// demux copies a multiplexed exec stream to w. Each frame is an 8-byte
// header (byte 0 the stream: 0 stdin, 1 stdout, 2 stderr, 3 a daemon error;
// bytes 4-7 the big-endian payload length) and the payload. A clean end is
// EOF on a frame boundary; any other end is io.ErrUnexpectedEOF.
func demux(r io.Reader, w io.Writer) error {
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		n := int64(binary.BigEndian.Uint32(hdr[4:8]))
		if n > maxFrame {
			return fmt.Errorf("docker exec stream: frame of %d bytes is over the %d limit", n, maxFrame)
		}
		switch hdr[0] {
		case 0, 1, 2:
			if _, err := io.CopyN(w, r, n); err != nil {
				if errors.Is(err, io.EOF) {
					return io.ErrUnexpectedEOF
				}
				return err
			}
		case 3:
			// The daemon's reason: at most maxErrorFrame bytes are kept (the
			// stream ends here, so the rest is never read).
			var msg bytes.Buffer
			if _, err := io.CopyN(&msg, r, min(n, maxErrorFrame)); err != nil {
				if errors.Is(err, io.EOF) {
					return io.ErrUnexpectedEOF
				}
				return err
			}
			return fmt.Errorf("docker exec stream: %s", strings.TrimSpace(strings.ToValidUTF8(msg.String(), "")))
		default:
			return fmt.Errorf("docker exec stream: unknown stream type %d", hdr[0])
		}
	}
}
