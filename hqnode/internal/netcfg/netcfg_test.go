package netcfg

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestParseDNSServers(t *testing.T) {
	got := ParseDNSServers("1.1.1.1, 8.8.8.8:5353")
	if len(got) != 2 || got[0] != "1.1.1.1:53" || got[1] != "8.8.8.8:5353" {
		t.Fatalf("unexpected parsed DNS servers: %v", got)
	}
	def := ParseDNSServers("")
	if len(def) != 2 || def[0] != "1.1.1.1:53" || def[1] != "8.8.8.8:53" {
		t.Fatalf("unexpected default DNS servers: %v", def)
	}
}

func TestProxyHTTPAndConnect(t *testing.T) {
	mgr, err := New(Config{DNS: "1.1.1.1:53,8.8.8.8:53"})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer mgr.Close()

	// 1. Test plain HTTP proxying
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello-hqnode"))
	}))
	defer ts.Close()

	proxyParsed, err := url.Parse(mgr.ProxyURL())
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed)},
	}
	resp, err := client.Get(ts.URL)
	if err != nil {
		t.Fatalf("GET via proxy failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello-hqnode" {
		t.Fatalf("unexpected body: %q", string(body))
	}

	// 2. Test HTTP CONNECT tunneling
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	defer echoLn.Close()
	go func() {
		conn, err := echoLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(conn, conn)
	}()

	pConn, err := net.Dial("tcp", proxyParsed.Host)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer pConn.Close()
	_, _ = pConn.Write([]byte("CONNECT " + echoLn.Addr().String() + " HTTP/1.1\r\nHost: " + echoLn.Addr().String() + "\r\n\r\n"))
	br := bufio.NewReader(pConn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "200") {
		t.Fatalf("unexpected CONNECT response: %q err=%v", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil || line == "\r\n" {
			break
		}
	}
	_, _ = pConn.Write([]byte("ping\n"))
	reply, err := br.ReadString('\n')
	if err != nil || reply != "ping\n" {
		t.Fatalf("unexpected tunnel echo: %q err=%v", reply, err)
	}

	// 3. Test ProxyEnv replaces existing proxy vars
	env := mgr.ProxyEnv([]string{"PATH=/usr/bin", "HTTPS_PROXY=http://old:1234"})
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "http://old:1234") {
		t.Fatalf("old HTTPS_PROXY was not replaced")
	}
	if !strings.Contains(joined, "HTTPS_PROXY="+mgr.ProxyURL()) {
		t.Fatalf("new HTTPS_PROXY missing")
	}
}
