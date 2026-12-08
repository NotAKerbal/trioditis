// Package lib is a census fixture's network client.
package lib

import (
	"bytes"
	"context"
	"net"
	"net/http"

	"census.invalid/fx/effect"
)

var (
	siteDial = effect.Declare("fx/dial", effect.ClassRead)
	siteSend = effect.Declare("fx/send", effect.ClassAct)
	siteRead = effect.Declare("fx/read", effect.ClassAmbient)
	siteTask = effect.Declare("fx/task", effect.ClassAct)
)

type Client struct {
	conn net.Conn
	http *http.Client
}

// Connect dials through the gate.
func Connect(ctx context.Context, addr string) (*Client, error) {
	ctx, lease, err := effect.Dial(ctx, siteDial, effect.At{})
	if err != nil {
		return nil, err
	}
	defer lease.End()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return &Client{conn: conn, http: &http.Client{Transport: effect.Transport("fx/http", http.DefaultTransport)}}, nil
}

// write is the shared writer: every caller passes a site.
func (c *Client) write(ctx context.Context, site effect.Site, b []byte) error {
	_, lease, err := effect.Check(ctx, site, effect.At{Writer: "fx/frame"})
	if err != nil {
		return err
	}
	defer lease.End()
	_, err = c.conn.Write(b)
	return err
}

func (c *Client) Send(ctx context.Context, text string) error {
	return c.write(ctx, siteSend, []byte(text))
}

func (c *Client) MarkRead(ctx context.Context) error { return c.write(ctx, siteRead, []byte("read")) }

// ExecuteTasks is an entry point above the writer: it passes its caller's site down.
func (c *Client) ExecuteTasks(ctx context.Context, site effect.Site) error {
	return c.write(ctx, site, []byte("task"))
}

func (c *Client) Task(ctx context.Context) error { return c.ExecuteTasks(ctx, siteTask) }

func (c *Client) Upload(ctx context.Context, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://provider.invalid/upload", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}
