package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// Client calls a sailord over its unix socket. It is safe for concurrent
// use; each call uses its own connection, so a slow query never blocks
// another.
type Client struct {
	Socket string

	mu     sync.Mutex
	nextID int64
}

// NewClient returns a client for the daemon listening on socket.
func NewClient(socket string) *Client { return &Client{Socket: socket} }

// Call sends method with params and decodes the result into out (which
// may be nil). Daemon-side failures are returned as *Error; an
// unreachable daemon as *Error with CodeUnavailable.
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return &Error{Code: CodeUnavailable, Message: fmt.Sprintf(
			"sailord is not running (no daemon at %s): %v; start it with `sailord`", c.Socket, err)}
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })
	defer stop()

	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()

	req := Request{ID: id, Method: method}
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("encode params: %w", err)
		}
		req.Params = b
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return c.ioErr(ctx, err)
	}
	line, err := readLine(bufio.NewReader(conn))
	if err != nil {
		return c.ioErr(ctx, err)
	}
	var resp Response
	if err := json.Unmarshal(line, &resp); err != nil {
		return fmt.Errorf("malformed response: %w", err)
	}
	if resp.Error != nil {
		return resp.Error
	}
	if resp.ID != id {
		return fmt.Errorf("response id %d for request %d", resp.ID, id)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(resp.Result, out); err != nil {
		return fmt.Errorf("decode %s result: %w", method, err)
	}
	return nil
}

func (c *Client) ioErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, net.ErrClosed) {
		return &Error{Code: CodeUnavailable, Message: "sailord closed the connection (shutting down?)"}
	}
	return fmt.Errorf("talk to sailord at %s: %w", c.Socket, err)
}

// Status returns the daemon's status and checks the protocol version.
func (c *Client) Status(ctx context.Context) (Status, error) {
	var st Status
	if err := c.Call(ctx, MethodStatus, nil, &st); err != nil {
		return Status{}, err
	}
	if st.Protocol != ProtocolVersion {
		return st, fmt.Errorf("sailord speaks protocol %d, this sailor %d; restart sailord after upgrading", st.Protocol, ProtocolVersion)
	}
	return st, nil
}
