// Package sse reads Server-Sent Events from an upstream response.
package sse

import (
	"bufio"
	"bytes"
	"io"
)

type Event struct {
	Name string
	Data []byte
}

// MaxLine bounds a single SSE line (large tool-call arguments can be long).
const MaxLine = 16 << 20

type Reader struct{ s *bufio.Scanner }

func NewReader(r io.Reader) *Reader {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64<<10), MaxLine)
	return &Reader{s: s}
}

// Next returns the next event with non-empty data (comments/heartbeats are skipped).
// Returns io.EOF at end of stream.
func (r *Reader) Next() (*Event, error) {
	var ev Event
	var data [][]byte
	for r.s.Scan() {
		line := bytes.TrimRight(r.s.Bytes(), "\r")
		if len(line) == 0 {
			if len(data) > 0 {
				ev.Data = bytes.Join(data, []byte("\n"))
				return &ev, nil
			}
			ev = Event{}
			continue
		}
		if line[0] == ':' {
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			ev.Name = string(value)
		case "data":
			data = append(data, append([]byte(nil), value...))
		}
	}
	if err := r.s.Err(); err != nil {
		return nil, err
	}
	if len(data) > 0 { // stream ended without trailing blank line
		ev.Data = bytes.Join(data, []byte("\n"))
		return &ev, nil
	}
	return nil, io.EOF
}
