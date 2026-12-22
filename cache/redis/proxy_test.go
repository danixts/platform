package redis

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"io"
	"net"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type proxyAction int

const (
	forwardCommand proxyAction = iota
	cutBeforeForward
	cutAfterExecution
	hangFromHere
)

const proxySentinel = "platform-proxy-sentinel"

// proxy sits between a client and the test server to inject network faults.
type proxy struct {
	listener  net.Listener
	upstream  string
	accepted  atomic.Int32
	blackhole atomic.Bool
	intercept atomic.Pointer[func(args []string) proxyAction]

	mu    sync.Mutex
	conns []net.Conn
}

func serverAddress(t *testing.T) string {
	t.Helper()
	raw := os.Getenv(urlEnv)
	if raw == "" {
		t.Skip(urlEnv + " not set")
	}
	parsed, err := neturl.Parse(raw)
	must(t, err)
	return parsed.Host
}

// An empty upstream makes a listener that accepts and never replies.
func startProxy(t *testing.T, upstream string, tlsConfig *tls.Config) *proxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	if tlsConfig != nil {
		listener = tls.NewListener(listener, tlsConfig)
	}
	p := &proxy{listener: listener, upstream: upstream}
	p.blackhole.Store(upstream == "")
	t.Cleanup(p.close)
	go p.serve()
	return p
}

func (p *proxy) url() string { return "redis://" + p.listener.Addr().String() }

func (p *proxy) on(intercept func(args []string) proxyAction) { p.intercept.Store(&intercept) }

func (p *proxy) track(conn net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conns = append(p.conns, conn)
}

func (p *proxy) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, conn := range p.conns {
		_ = conn.Close()
	}
	p.conns = nil
}

func (p *proxy) close() {
	_ = p.listener.Close()
	p.kill()
}

func (p *proxy) serve() {
	for {
		client, err := p.listener.Accept()
		if err != nil {
			return
		}
		p.accepted.Add(1)
		p.track(client)
		go p.pipe(client)
	}
}

func (p *proxy) pipe(client net.Conn) {
	defer func() { _ = client.Close() }()
	if p.upstream == "" {
		_, _ = io.Copy(io.Discard, client)
		return
	}
	server, err := net.Dial("tcp", p.upstream)
	if err != nil {
		return
	}
	p.track(server)
	defer func() { _ = server.Close() }()

	var swallow atomic.Bool
	go func() {
		defer func() { _ = client.Close() }()
		defer func() { _ = server.Close() }()
		var swallowed []byte
		buffer := make([]byte, 32<<10)
		for {
			n, err := server.Read(buffer)
			switch {
			case swallow.Load():
				swallowed = append(swallowed, buffer[:n]...)
				if bytes.Contains(swallowed, []byte(proxySentinel)) {
					return
				}
			case n > 0 && !p.blackhole.Load():
				if _, err := client.Write(buffer[:n]); err != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	reader := bufio.NewReader(client)
	for {
		args, raw, err := readCommand(reader)
		if err != nil {
			return
		}
		action := forwardCommand
		if intercept := p.intercept.Load(); intercept != nil {
			action = (*intercept)(args)
		}
		switch action {
		case cutBeforeForward:
			return
		case hangFromHere:
			p.blackhole.Store(true)
		case cutAfterExecution:
			swallow.Store(true)
			echo := "*2\r\n$4\r\nECHO\r\n$" + strconv.Itoa(len(proxySentinel)) + "\r\n" + proxySentinel + "\r\n"
			if _, err := server.Write(append(raw, echo...)); err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, reader)
			return
		}
		if p.blackhole.Load() {
			continue
		}
		if _, err := server.Write(raw); err != nil {
			return
		}
	}
}

func readCommand(reader *bufio.Reader) (args []string, raw []byte, err error) {
	readLine := func() (int, error) {
		line, err := reader.ReadString('\n')
		if err != nil {
			return 0, err
		}
		raw = append(raw, line...)
		return strconv.Atoi(strings.TrimSpace(line[1:]))
	}
	count, err := readLine()
	if err != nil {
		return nil, nil, err
	}
	for range count {
		size, err := readLine()
		if err != nil {
			return nil, nil, err
		}
		data := make([]byte, size+2)
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, nil, err
		}
		raw = append(raw, data...)
		args = append(args, string(data[:size]))
	}
	return args, raw, nil
}
