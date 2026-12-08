// Package hooked is a test module built like a fork (ADR 0016 of the v2 repository, phase 3
// slice 3c): its own module path, so it can't import the bridge host's internal/effect, and its
// own hook (trioditis_effect.go, the same file every fork's patch adds). It is a small provider
// client: a socket whose dial's handshake is an HTTP request through the gated transport and
// then a frame exchange, a queued writer shared by a send, typing and a ping, and an upload.
// Only internal/effect's tests use it.
package hooked

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

var (
	siteDial   = DeclareEffectSite("hooked/dial", EffectRead)
	siteSend   = DeclareEffectSite("hooked/send", EffectAct)
	siteTyping = DeclareEffectSite("hooked/typing", EffectAmbient)
	sitePing   = DeclareEffectSite("hooked/ping", EffectRead)
)

const (
	writerQueue = "hooked/queue"
	tableHTTP   = "hooked/http"
	roleAccount = "account"
)

// Client is one account's session with the provider.
type Client struct {
	// Addr is the provider's socket; HTTPBase its HTTP address (http://host:port).
	Addr     string
	HTTPBase string
	// BeforeHandshake, if set, runs between the dial's gate and the handshake's HTTP request
	// (a test's stall).
	BeforeHandshake func()
	// BeforeWrite, if set, runs in the writer after an item is dequeued, before its check.
	BeforeWrite func(site EffectSite)

	http *http.Client
	once sync.Once

	mu    sync.Mutex
	conn  net.Conn
	queue chan *item
}

type item struct {
	ctx   context.Context
	site  EffectSite
	frame string
	done  chan error
}

func (c *Client) client() *http.Client {
	c.once.Do(func() {
		c.http = &http.Client{Transport: effectTransport(tableHTTP, http.DefaultTransport)}
	})
	return c.http
}

// ErrNotConnected is a write with no connection.
var ErrNotConnected = errors.New("hooked: not connected")

// Connect dials the provider: the dial's gate, the TCP connect, the handshake (an HTTP request
// through the gated transport, joined to the dial's lease, then a frame exchange), and the
// connection registered with the fence as the lease ends.
func (c *Client) Connect(ctx context.Context) error {
	dialCtx, lease, err := effectDial(ctx, siteDial, EffectAt{Writer: "hooked/dial", Role: roleAccount})
	if err != nil {
		return err
	}
	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "tcp", c.Addr)
	if err != nil {
		lease.End()
		return err
	}
	lease.Give(conn)
	if c.BeforeHandshake != nil {
		c.BeforeHandshake()
	}
	fail := func(err error) error {
		_ = conn.Close()
		lease.End()
		return err
	}
	req, err := http.NewRequestWithContext(dialCtx, http.MethodGet, c.HTTPBase+"/stream", nil)
	if err != nil {
		return fail(err)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return fail(err)
	}
	_ = resp.Body.Close()
	if deadline, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(dialCtx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	_, err = io.WriteString(conn, "HELLO\n")
	var line string
	if err == nil {
		line, err = bufio.NewReader(conn).ReadString('\n')
	}
	stop()
	if err == nil && line != "OK\n" {
		err = errors.New("hooked: bad handshake")
	}
	if err != nil {
		return fail(err)
	}
	_ = conn.SetDeadline(time.Time{})
	if err = lease.Register(conn); err != nil {
		return err
	}
	c.mu.Lock()
	c.conn = conn
	c.queue = make(chan *item, 16)
	queue := c.queue
	c.mu.Unlock()
	go c.writer(conn, queue)
	return nil
}

// writer is the shared writer: each item is checked just before its bytes go, never where it
// was queued.
func (c *Client) writer(conn net.Conn, queue chan *item) {
	for it := range queue {
		if c.BeforeWrite != nil {
			c.BeforeWrite(it.site)
		}
		_, lease, err := effectCheck(it.ctx, it.site, EffectAt{Writer: writerQueue, Role: roleAccount})
		if err != nil {
			it.done <- err
			continue
		}
		lease.Give(conn)
		_, err = io.WriteString(conn, it.frame+"\n")
		lease.End()
		it.done <- err
	}
}

func (c *Client) enqueue(ctx context.Context, site EffectSite, frame string) error {
	c.mu.Lock()
	queue := c.queue
	c.mu.Unlock()
	if queue == nil {
		return ErrNotConnected
	}
	it := &item{ctx: ctx, site: site, frame: frame, done: make(chan error, 1)}
	queue <- it
	return <-it.done
}

// Send writes a message frame.
func (c *Client) Send(ctx context.Context, text string) error {
	return c.enqueue(ctx, siteSend, "SEND "+text)
}

// Typing writes a typing frame.
func (c *Client) Typing(ctx context.Context) error {
	return c.enqueue(ctx, siteTyping, "TYPING")
}

// Ping writes a keep-alive.
func (c *Client) Ping(ctx context.Context) error {
	return c.enqueue(ctx, sitePing, "PING")
}

// Upload posts a file.
func (c *Client) Upload(ctx context.Context, body io.Reader) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.HTTPBase+"/upload", body)
	if err != nil {
		return err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

// Close closes the session.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		_ = c.conn.Close()
		close(c.queue)
		c.conn, c.queue = nil, nil
	}
}
