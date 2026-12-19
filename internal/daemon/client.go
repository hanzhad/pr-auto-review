package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"time"
)

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}
type Client struct {
	conn            net.Conn
	writeMu, pendMu sync.Mutex
	enc             *json.Encoder
	pending         map[int64]chan rpcMsg
	nextID          atomic.Int64
	closed          chan struct{}
	once            sync.Once
	readErr         error
}

func dialUnix(ctx context.Context, rtDir string, timeout time.Duration) (net.Conn, error) {
	p := filepath.Join(rtDir, "control.sock")
	if info, err := os.Lstat(rtDir); rtDir == "" || err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errors.New("invalid runtime_dir")
	} else if sInfo, err := os.Lstat(p); err != nil || sInfo.Mode()&os.ModeSymlink != 0 || sInfo.Mode()&os.ModeSocket == 0 {
		return nil, errors.New("control.sock unavailable")
	}
	return (&net.Dialer{Timeout: timeout}).DialContext(cmp.Or(ctx, context.Background()), "unix", p)
}
func IsRunning(rtDir string) bool {
	c, err := dialUnix(context.Background(), rtDir, 500*time.Millisecond)
	if err == nil {
		_ = c.Close()
	}
	return err == nil
}
func Dial(ctx context.Context, rtDir string) (*Client, error) {
	conn, err := dialUnix(ctx, rtDir, 0)
	if err != nil {
		return nil, err
	}
	c := &Client{conn: conn, enc: json.NewEncoder(conn), pending: map[int64]chan rpcMsg{}, closed: make(chan struct{})}
	go func() {
		defer close(c.closed)
		for dec := json.NewDecoder(c.conn); ; {
			var m rpcMsg
			if err := dec.Decode(&m); err != nil {
				c.readErr = err
				_ = c.Close()
				return
			}
			c.pendMu.Lock()
			ch := c.pending[m.ID]
			delete(c.pending, m.ID)
			c.pendMu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
	}()
	return c, nil
}
func (c *Client) Close() error {
	var err error
	c.once.Do(func() { err = c.conn.Close() })
	return err
}
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	ctx, id, ch := cmp.Or(ctx, context.Background()), c.nextID.Add(1), make(chan rpcMsg, 1)
	c.pendMu.Lock()
	c.pending[id] = ch
	c.pendMu.Unlock()
	defer func() { c.pendMu.Lock(); delete(c.pending, id); c.pendMu.Unlock() }()
	c.writeMu.Lock()
	err := c.enc.Encode(rpcMsg{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	c.writeMu.Unlock()
	if err != nil {
		return err
	}
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 {
			if v := reflect.ValueOf(out); v.Kind() == reflect.Ptr && !v.IsNil() {
				v.Elem().SetZero()
			}
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	case <-c.closed:
		return cmp.Or(c.readErr, errors.New("connection closed"))
	case <-ctx.Done():
		return ctx.Err()
	}
}
