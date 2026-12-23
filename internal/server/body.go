package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Time allowed for a request body to arrive. The server has no read timeout of
// its own, because uploads are large and links are slow.
const (
	smallBodyTimeout  = 30 * time.Second
	uploadBodyTimeout = 10 * time.Minute
)

// readWithin runs read under a deadline on the connection, and lifts it again:
// left in place it would cancel the request while the handler works.
func readWithin(w http.ResponseWriter, limit time.Duration, read func() error) error {
	conn := http.NewResponseController(w)
	if err := conn.SetReadDeadline(time.Now().Add(limit)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return fmt.Errorf("limit the time to read the body: %w", err)
	}
	err := read()
	if cerr := conn.SetReadDeadline(time.Time{}); err == nil && cerr != nil && !errors.Is(cerr, http.ErrNotSupported) {
		return fmt.Errorf("lift the limit on reading the body: %w", cerr)
	}
	return err
}

// bufferBody reads a small body into memory, so a handler decides who is asking
// after the request has arrived. A sender that trickles its body would otherwise
// hold an answer given before a revocation and use it after.
func bufferBody(w http.ResponseWriter, r *http.Request, limit int64) error {
	var body []byte
	err := readWithin(w, smallBodyTimeout, func() (err error) {
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		return err
	})
	if err != nil {
		return fmt.Errorf("read request body: %w", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

func bodyErrorStatus(err error) int {
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}
