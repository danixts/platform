package redis

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	neturl "net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientOptions(t *testing.T) {
	type want struct {
		username, password string
		database           int
		tls, noRetry       bool
		dialTimeout        time.Duration
	}
	cases := map[string]struct {
		url     string
		want    want
		invalid bool
	}{
		"plain":            {url: "redis://h:6379", want: want{dialTimeout: commandTimeout}},
		"password only":    {url: "redis://:secret@h:6379", want: want{password: "secret", dialTimeout: commandTimeout}},
		"user and pass":    {url: "redis://app:secret@h:6379", want: want{username: "app", password: "secret", dialTimeout: commandTimeout}},
		"encoded password": {url: "redis://:p%40ss%3Aw%2Frd%23%25@h:6379", want: want{password: "p@ss:w/rd#%", dialTimeout: commandTimeout}},
		"database":         {url: "redis://h:6379/3", want: want{database: 3, dialTimeout: commandTimeout}},
		"rediss":           {url: "rediss://h:6379", want: want{tls: true, dialTimeout: commandTimeout}},
		"no retries":       {url: "redis://h:6379?max_retries=0", want: want{noRetry: true, dialTimeout: commandTimeout}},
		"dial timeout":     {url: "redis://h:6379?dial_timeout=7s", want: want{dialTimeout: 7 * time.Second}},
		"invalid database": {url: "redis://h:6379/abc", invalid: true},
		"invalid scheme":   {url: "http://h:6379", invalid: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts, err := clientOptions(tc.url)
			if tc.invalid {
				if err == nil {
					t.Fatal("accepted")
				}
				return
			}
			must(t, err)
			got := want{
				username:    opts.Username,
				password:    opts.Password,
				database:    opts.SelectDB,
				tls:         opts.TLSConfig != nil,
				noRetry:     opts.DisableRetry,
				dialTimeout: opts.Dialer.Timeout,
			}
			if got != tc.want {
				t.Errorf("options = %+v, want %+v", got, tc.want)
			}
			if !opts.DisableCache || !opts.ForceSingleClient || !opts.AlwaysPipelining {
				t.Error("fixed options changed")
			}
		})
	}
}

func TestMaxRetriesControlsReadRetries(t *testing.T) {
	for query, wantSent := range map[string]int32{"": 1 + maxReadRetries, "?max_retries=0": 1} {
		t.Run("query="+query, func(t *testing.T) {
			server := startProxy(t, serverAddress(t), nil)
			c, err := New(Config{URL: server.url() + query})
			must(t, err)
			t.Cleanup(func() { _ = c.Close() })
			var sent atomic.Int32
			server.on(func(args []string) proxyAction {
				if args[0] != "GET" {
					return forwardCommand
				}
				sent.Add(1)
				return cutBeforeForward
			})
			if _, _, err := c.Get(context.Background(), "k"); err == nil {
				t.Fatal("get succeeded")
			}
			if n := sent.Load(); n != wantSent {
				t.Errorf("GET sent %d times, want %d", n, wantSent)
			}
		})
	}
}

func TestDatabaseIsolation(t *testing.T) {
	address := serverAddress(t)
	open := func(path string) *Client {
		c, err := New(Config{URL: "redis://" + address + path})
		must(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	zero, three := open("/0"), open("/3")
	ctx := context.Background()
	key := testKey(t, "k")

	for i := range 8 {
		suffix := strconv.Itoa(i)
		must(t, three.Set(ctx, key+suffix, "three", time.Minute))
		expectValue(t, zero, key+suffix, "", false)
		expectValue(t, three, key+suffix, "three", true)
	}
}

func startAuthServer(t *testing.T, password string) (address string) {
	t.Helper()
	container(t)
	name := "vk-auth-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	docker(t, "run", "-d", "--name", name, "-p", "127.0.0.1::6379", "ghcr.io/dragonflydb/dragonfly:v2.2.0",
		"--maxmemory=256mb", "--proactor_threads=1", "--requirepass="+password)
	out, err := exec.Command("docker", "port", name, "6379/tcp").Output()
	must(t, err)
	address, _, _ = strings.Cut(strings.TrimSpace(string(out)), "\n")
	return address
}

func TestAuthentication(t *testing.T) {
	const password = "p@ss:w/rd#%"
	address := startAuthServer(t, password)
	url := func(user *neturl.Userinfo) string {
		return (&neturl.URL{Scheme: "redis", User: user, Host: address}).String()
	}

	var c *Client
	eventually(t, "auth server", 20*time.Second, func() bool {
		var err error
		c, err = New(Config{URL: url(neturl.UserPassword("", password))})
		return err == nil
	})
	must(t, c.Close())

	c, err := New(Config{URL: url(neturl.UserPassword("default", password))})
	must(t, err)
	must(t, c.Set(context.Background(), "k", "v", time.Minute))
	must(t, c.Close())

	for name, user := range map[string]*neturl.Userinfo{
		"no password":    nil,
		"wrong password": neturl.UserPassword("", "nope"),
		"wrong user":     neturl.UserPassword("nobody", password),
	} {
		if c, err := New(Config{URL: url(user)}); err == nil {
			_ = c.Close()
			t.Errorf("%s: connected", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
}

func selfSigned(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	must(t, err)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}

func TestRediss(t *testing.T) {
	server := startProxy(t, serverAddress(t), selfSigned(t))
	address := server.listener.Addr().String()

	if c, err := New(Config{URL: "rediss://" + address}); err == nil {
		_ = c.Close()
		t.Fatal("accepted an untrusted certificate")
	}
	c, err := New(Config{URL: "rediss://" + address + "?skip_verify=true"})
	must(t, err)
	t.Cleanup(func() { _ = c.Close() })
	key := testKey(t, "k")
	must(t, c.Set(context.Background(), key, "v", time.Minute))
	expectValue(t, c, key, "v", true)
}
