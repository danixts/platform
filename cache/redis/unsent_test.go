package redis

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"testing"
	"time"
)

func outageCases(key string) map[string]func(ctx context.Context, c *Client) error {
	return map[string]func(ctx context.Context, c *Client) error{
		"get":  func(ctx context.Context, c *Client) error { _, _, err := c.Get(ctx, key+"g"); return err },
		"incr": func(ctx context.Context, c *Client) error { _, err := c.Incr(ctx, key+"i"); return err },
		"setnx": func(ctx context.Context, c *Client) error {
			claimed, err := c.SetNX(ctx, key+"s", "v", time.Minute)
			if err == nil && !claimed {
				return context.Canceled
			}
			return err
		},
	}
}

func TestShortOutageIsHidden(t *testing.T) {
	outages := map[string]func(t *testing.T, p *proxy) (restore func()){
		"refused": func(t *testing.T, p *proxy) func() {
			address := p.listener.Addr().String()
			_ = p.listener.Close()
			p.kill()
			return func() {
				listener, err := net.Listen("tcp", address)
				if err != nil {
					t.Error(err)
					return
				}
				p.listener = listener
				go p.serve()
			}
		},
		"cut during handshake": func(_ *testing.T, p *proxy) func() {
			p.on(func([]string) proxyAction { return cutBeforeForward })
			p.kill()
			return func() { p.on(func([]string) proxyAction { return forwardCommand }) }
		},
	}
	for name, begin := range outages {
		t.Run(name, func(t *testing.T) {
			direct, ctx := newTestClient(t)
			p := startProxy(t, serverAddress(t), nil)
			c, err := New(Config{URL: p.url()})
			must(t, err)
			defer func() { _ = c.Close() }()
			warmConnections(t, c)
			key := testKey(t, "k")

			restore := begin(t, p)
			time.Sleep(200 * time.Millisecond)
			results := make(chan error, 3)
			for _, run := range outageCases(key) {
				go func() { results <- run(ctx, c) }()
			}
			time.Sleep(800 * time.Millisecond)
			restore()
			for range 3 {
				if err := <-results; err != nil {
					t.Errorf("outage of 1 s reached the caller: %v", err)
				}
			}
			expectValue(t, direct, key+"i", "1", true)
			must(t, direct.Delete(ctx, key+"i", key+"s"))
		})
	}
}

func TestLongOutageFailsFast(t *testing.T) {
	p := startProxy(t, serverAddress(t), nil)
	c, err := New(Config{URL: p.url()})
	must(t, err)
	defer func() { _ = c.Close() }()
	p.close()
	time.Sleep(200 * time.Millisecond)

	begin := time.Now()
	short, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := c.Incr(short, "k"); err == nil {
		t.Fatal("incr succeeded without a server")
	}
	if elapsed := time.Since(begin); elapsed > 600*time.Millisecond {
		t.Fatalf("the caller deadline was ignored: %v", elapsed)
	}
	if _, err := c.Incr(context.Background(), "k"); err == nil {
		t.Fatal("incr succeeded without a server")
	}
	if elapsed := time.Since(begin); elapsed < outageGrace || elapsed > outageGrace+time.Second {
		t.Fatalf("gave up after %v", elapsed)
	}
	begin = time.Now()
	for range 20 {
		if _, err := c.Incr(context.Background(), "k"); err == nil {
			t.Fatal("incr succeeded without a server")
		}
	}
	if elapsed := time.Since(begin); elapsed > time.Second {
		t.Fatalf("20 calls took %v in a known outage", elapsed)
	}
}

func TestLoadingServerIsRetried(t *testing.T) {
	loading := time.Now().Add(time.Second)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer func() { _ = listener.Close() }()
	go serveLoading(listener, loading)

	c, err := New(Config{URL: "redis://" + listener.Addr().String()})
	must(t, err)
	defer func() { _ = c.Close() }()
	count, err := c.Incr(context.Background(), "k")
	if err != nil || count != 1 || time.Now().Before(loading) {
		t.Fatalf("incr = %d, %v", count, err)
	}
}

// serveLoading speaks enough RESP to refuse INCR until the given time.
func serveLoading(listener net.Listener, until time.Time) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = conn.Close() }()
			reader, executed := bufio.NewReader(conn), 0
			for {
				args, _, err := readCommand(reader)
				if err != nil {
					return
				}
				reply := "+OK\r\n"
				switch args[0] {
				case "HELLO":
					reply = "%2\r\n+version\r\n+7.0.0\r\n+proto\r\n:3\r\n"
				case "PING":
					reply = "+PONG\r\n"
				case "INCR":
					if time.Now().Before(until) {
						reply = "-LOADING dataset in memory\r\n"
					} else {
						executed++
						reply = ":" + strconv.Itoa(executed) + "\r\n"
					}
				}
				if _, err := conn.Write([]byte(reply)); err != nil {
					return
				}
			}
		}()
	}
}
