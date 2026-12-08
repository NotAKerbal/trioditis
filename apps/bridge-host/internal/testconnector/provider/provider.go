// Package provider is the test fixture network's fake provider (ADR 0016 of the v2 repository,
// phase 3 slice 3c): the far side of the fixture's socket and HTTP requests, which records every
// connection, handshake, frame and request it receives, so a check can tell exactly what
// crossed the provider boundary and what didn't. It records kinds and IDs, never content.
//
// The socket speaks one JSON object per line. A connection's first line is its hello
// ({"t":"hello","session":…,"role":"account"|"login"}), answered {"t":"welcome"} unless the
// "silent" switch is on (a handshake that never answers). Every later line is recorded; an act
// (send, edit, react, redact, history, contacts, redeliver) is acknowledged
// {"t":"ack","ref":…,"id":…} unless "withhold" is on (a provider that took it and never said
// so). Over HTTP, POST /upload and POST /login/<step> are recorded and answered, an upload held
// while "withhold-upload" is on and a login step's answer while "withhold-login" or
// "withhold-login-<step>" is (3c-2: the step is kept, a PIN guess spent, as it arrives). Switches are files in Dir (or Set, in Go tests); Dir/retry
// lines ("<session> <id>") ask a session for a message again (a retry receipt). The record is
// written to Dir/state.json after every change.
package provider

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Record is one thing the provider received.
type Record struct {
	At      int64  `json:"at"`
	Conn    int    `json:"conn,omitempty"`
	Session string `json:"session,omitempty"`
	Role    string `json:"role,omitempty"`
	// Type is "connect" (a TCP connection), "hello", a frame's type, "upload" or "login-step".
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
	// Done says an upload's body arrived in full.
	Done bool `json:"done,omitempty"`
	// Command is the command an act's frame names (the fixture's, 3c).
	Command string `json:"command,omitempty"`
	// Ref is a login step's own identifier for what it registers (a key's or a secret's ID,
	// 3c-2), so a check can match the ledger's identity to what the provider holds.
	Ref string `json:"ref,omitempty"`
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Acts are the frame types the provider acknowledges.
var Acts = map[string]bool{"send": true, "edit": true, "react": true, "redact": true, "history": true, "contacts": true, "redeliver": true}

// Provider is the fake provider.
type Provider struct {
	Dir string

	mu       sync.Mutex
	records  []Record
	nextConn int
	conns    map[int]*conn
	switches map[string]bool
	// sessions are the sessions the provider holds (made by a login step, removed by a logout).
	sessions map[string]bool
}

type conn struct {
	id      int
	session string
	c       net.Conn
	wmu     sync.Mutex
}

// New makes a provider that keeps its state and switches in dir ("" for memory only).
func New(dir string) *Provider {
	return &Provider{Dir: dir, conns: map[int]*conn{}, switches: map[string]bool{}, sessions: map[string]bool{}}
}

// Set turns a switch on or off (Go tests).
func (p *Provider) Set(name string, on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.switches[name] = on
}

func (p *Provider) on(name string) bool {
	p.mu.Lock()
	on := p.switches[name]
	p.mu.Unlock()
	if on || p.Dir == "" {
		return on
	}
	_, err := os.Stat(filepath.Join(p.Dir, name))
	return err == nil
}

// Records is everything received so far.
func (p *Provider) Records() []Record {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Record(nil), p.records...)
}

func (p *Provider) record(r Record) {
	r.At = time.Now().UnixMilli()
	p.mu.Lock()
	p.records = append(p.records, r)
	data, _ := json.Marshal(p.records)
	dir := p.Dir
	p.mu.Unlock()
	if dir != "" {
		tmp := filepath.Join(dir, ".state.json")
		if os.WriteFile(tmp, data, 0o644) == nil {
			_ = os.Rename(tmp, filepath.Join(dir, "state.json"))
		}
	}
}

// Serve accepts on the socket and HTTP listeners until ctx ends.
func (p *Provider) Serve(ctx context.Context, socket, web net.Listener) {
	go func() {
		<-ctx.Done()
		_ = socket.Close()
		_ = web.Close()
	}()
	go p.watchRetries(ctx)
	srv := &http.Server{Handler: p.routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(web) }()
	for {
		c, err := socket.Accept()
		if err != nil {
			return
		}
		go p.handle(c)
	}
}

func (p *Provider) handle(raw net.Conn) {
	defer raw.Close()
	p.mu.Lock()
	p.nextConn++
	cn := &conn{id: p.nextConn, c: raw}
	p.conns[cn.id] = cn
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.conns, cn.id)
		p.mu.Unlock()
	}()
	p.record(Record{Conn: cn.id, Type: "connect"})
	r := bufio.NewReaderSize(raw, 64<<10)
	first := true
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		var frame struct {
			T       string `json:"t"`
			Session string `json:"session"`
			Role    string `json:"role"`
			Ref     string `json:"ref"`
			ID      string `json:"id"`
			Cmd     string `json:"cmd"`
		}
		if json.Unmarshal(line, &frame) != nil {
			return
		}
		if first {
			first = false
			if frame.T != "hello" {
				return
			}
			p.mu.Lock()
			cn.session = frame.Session
			p.mu.Unlock()
			p.record(Record{Conn: cn.id, Session: frame.Session, Role: frame.Role, Type: "hello"})
			if !p.on("silent") {
				cn.write(map[string]string{"t": "welcome"})
			}
			continue
		}
		p.record(Record{Conn: cn.id, Session: cn.session, Type: frame.T, ID: frame.ID, Command: frame.Cmd})
		if Acts[frame.T] && !p.on("withhold") {
			cn.write(map[string]string{"t": "ack", "ref": frame.Ref, "id": frame.ID})
		}
	}
}

func (c *conn) write(v any) {
	data, _ := json.Marshal(v)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, _ = c.c.Write(append(data, '\n'))
}

func (p *Provider) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /upload", func(w http.ResponseWriter, r *http.Request) {
		session := r.Header.Get("X-Fixture-Session")
		p.record(Record{Session: session, Type: "upload", ID: r.Header.Get("X-Fixture-Ref")})
		for p.on("withhold-upload") {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		if _, err := io.Copy(io.Discard, io.LimitReader(r.Body, 64<<20)); err != nil {
			return
		}
		p.record(Record{Session: session, Type: "upload", ID: r.Header.Get("X-Fixture-Ref"), Done: true})
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "upload-" + r.Header.Get("X-Fixture-Ref")})
	})
	mux.HandleFunc("POST /login/{step}", func(w http.ResponseWriter, r *http.Request) {
		step, session := r.PathValue("step"), r.Header.Get("X-Fixture-Session")
		var body map[string]string
		_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body)
		// What a step leaves is kept the moment it arrives: a session made, a key or a secret
		// registered, a client registered for a pasted cookie, a PIN guess spent. The answer may
		// then be withheld (withhold-login, or withhold-login-<step>): the provider took the step
		// and never said so.
		p.record(Record{Session: session, Type: "login-step", ID: step, Ref: body["id"]})
		for p.on("withhold-login") || p.on("withhold-login-"+step) {
			select {
			case <-r.Context().Done():
				p.record(Record{Session: session, Type: "login-withheld", ID: step})
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		answer := map[string]string{"ok": "true"}
		if step == "username" || step == "pin" {
			sid := "s-" + newID()
			p.mu.Lock()
			p.sessions[sid] = true
			p.mu.Unlock()
			p.record(Record{Session: session, Type: "session", Ref: sid})
			answer["session"] = sid
		}
		_ = json.NewEncoder(w).Encode(answer)
	})
	// A remote logout (3c-2) names one session. It is removed as it arrives (recorded
	// session-removed), unless "fail-logout" is on (refused, 500, the session left live); with
	// "withhold-logout" the answer is then withheld. A session it doesn't hold is absent.
	mux.HandleFunc("POST /logout", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Session string `json:"session"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		p.record(Record{Type: "logout", Ref: body.Session})
		if p.on("fail-logout") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		p.mu.Lock()
		held := p.sessions[body.Session]
		delete(p.sessions, body.Session)
		p.mu.Unlock()
		result := "absent"
		if held {
			result = "removed"
			p.record(Record{Type: "session-removed", Ref: body.Session})
		}
		for p.on("withhold-logout") {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"result": result})
	})
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(p.Records())
	})
	return mux
}

// Retry asks a session's connections for a message again, as a recipient's retry receipt does.
func (p *Provider) Retry(session, id string) int {
	p.mu.Lock()
	var targets []*conn
	for _, c := range p.conns {
		if c.session == session {
			targets = append(targets, c)
		}
	}
	p.mu.Unlock()
	for _, c := range targets {
		c.write(map[string]string{"t": "retry", "id": id})
	}
	return len(targets)
}

// watchRetries takes Dir/retry lines ("<session> <id>") and sends each as a retry.
func (p *Provider) watchRetries(ctx context.Context) {
	if p.Dir == "" {
		return
	}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		path := filepath.Join(p.Dir, "retry")
		taking := path + ".taking"
		if err := os.Rename(path, taking); err != nil {
			continue
		}
		data, err := os.ReadFile(taking)
		if err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if session, id, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
					p.Retry(session, id)
				}
			}
		}
		_ = os.Remove(taking)
	}
}
