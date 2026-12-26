package docker

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// maxLine limits the length of a log line; the rest starts a new line.
const maxLine = 1 << 20

// LogOptions selects the part of the logs to read.
type LogOptions struct {
	Follow  bool
	OnlyNew bool      // skip the existing lines
	Since   time.Time // zero: from the start
	Tail    int       // zero: no limit
	TTY     bool      // the container has a terminal: the stream is not framed
}

// Logs calls fn for each line, with the time at which Docker received it.
func (c *Client) Logs(ctx context.Context, id string, o LogOptions, fn func(ts time.Time, line string)) error {
	query := url.Values{"stdout": {"1"}, "stderr": {"1"}, "timestamps": {"1"}}
	if o.Follow {
		query.Set("follow", "1")
	} else {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, requestTimeout)
		defer cancel()
	}
	if !o.Since.IsZero() {
		query.Set("since", timestamp(o.Since))
	}
	if o.OnlyNew {
		query.Set("tail", "0")
	} else if o.Tail > 0 {
		query.Set("tail", strconv.Itoa(o.Tail))
	}
	resp, err := c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/logs", query)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return readLogs(resp.Body, o.TTY, func(ts time.Time, line string) {
		if ts.IsZero() || !ts.Before(o.Since) { // some servers round "since"
			fn(ts, line)
		}
	})
}

// Tail returns the last lines as text.
func (c *Client) Tail(ctx context.Context, id string, lines int, tty bool) (string, error) {
	var b strings.Builder
	err := c.Logs(ctx, id, LogOptions{Tail: lines, TTY: tty}, func(_ time.Time, line string) {
		b.WriteString(line)
		b.WriteByte('\n')
	})
	return b.String(), err
}

func readLogs(r io.Reader, tty bool, fn func(time.Time, string)) error {
	in := bufio.NewReaderSize(r, 4<<10)
	if tty {
		a := assembler{fn: fn}
		defer a.end()
		for {
			chunk, err := in.ReadSlice('\n')
			a.add(chunk, a.continued)
			a.continued = err == bufio.ErrBufferFull
			if err != nil && err != bufio.ErrBufferFull {
				return eof(err)
			}
		}
	}

	// Frames: stream type, three zero bytes, size (big endian), payload.
	// Lines over 16 KiB are split in several frames, each with a timestamp.
	out, errs := assembler{fn: fn}, assembler{fn: fn}
	defer out.end()
	defer errs.end()
	var header [8]byte
	var payload []byte
	for {
		if _, err := io.ReadFull(in, header[:]); err != nil {
			return eof(err)
		}
		size := binary.BigEndian.Uint32(header[4:])
		if header[0] > 3 || header[1]|header[2]|header[3] != 0 || size > 64<<20 {
			return fmt.Errorf("unexpected log format")
		}
		if cap(payload) < int(size) {
			payload = make([]byte, size)
		}
		payload = payload[:size]
		if _, err := io.ReadFull(in, payload); err != nil {
			return eof(err)
		}
		a := &out
		if header[0] == 2 {
			a = &errs
		}
		a.add(payload, false)
		if cap(payload) > 256<<10 {
			payload = nil // do not keep the memory of an exceptional line
		}
	}
}

func eof(err error) error {
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return nil
	}
	return err
}

// assembler rebuilds the lines of a stream.
type assembler struct {
	fn        func(time.Time, string)
	line      []byte
	ts        time.Time
	continued bool
}

// add handles one frame. Unless raw, it starts with a timestamp.
func (a *assembler) add(b []byte, raw bool) {
	for len(b) > 0 {
		if !raw {
			b = a.timestamp(b)
		}
		raw = false
		chunk, rest, complete := b, []byte(nil), false
		for i, c := range b {
			if c == '\n' {
				chunk, rest, complete = b[:i], b[i+1:], true
				break
			}
		}
		a.line = append(a.line, chunk...)
		if complete || len(a.line) >= maxLine {
			a.emit()
		}
		b = rest
	}
}

func (a *assembler) timestamp(b []byte) []byte {
	const longest = len("2006-01-02T15:04:05.999999999+07:00")
	for i := 0; i < len(b) && i <= longest; i++ {
		if b[i] == ' ' {
			if ts, err := time.Parse(time.RFC3339Nano, string(b[:i])); err == nil {
				if len(a.line) == 0 {
					a.ts = ts
				}
				return b[i+1:]
			}
			break
		}
	}
	return b
}

func (a *assembler) emit() {
	line := strings.TrimSuffix(string(a.line), "\r")
	if a.line = a.line[:0]; cap(a.line) > 256<<10 {
		a.line = nil
	}
	a.fn(a.ts, strings.ToValidUTF8(line, "\uFFFD"))
}

func (a *assembler) end() {
	if len(a.line) > 0 {
		a.emit()
	}
}
