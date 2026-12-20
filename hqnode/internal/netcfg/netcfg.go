package netcfg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultDNS                 = "1.1.1.1:53,8.8.8.8:53"
	DefaultFailThreshold       = 5
	DefaultRetryInterval       = 10 * time.Second
	DefaultPrimaryProbePeriod  = 2 * time.Minute
	DefaultHealthCheckInterval = 15 * time.Second
)

type Config struct {
	DNS                 string // comma-separated DNS servers, e.g. "1.1.1.1:53,8.8.8.8:53"
	OutboundIface       string // optional primary interface name for outbound traffic, e.g. "tun-nl-music"
	DNSIface            string // optional primary interface name for DNS queries (defaults to OutboundIface)
	BackupOutboundIface string // optional backup interface name for outbound failover, e.g. "tun-jp2-rp"
	BackupDNSIface      string // optional backup interface name for DNS failover (defaults to BackupOutboundIface)

	// Optional failover tuning (defaults: 5 consecutive failures, 10s apart; 2m recovery probe).
	FailThreshold       int
	RetryInterval       time.Duration
	PrimaryProbePeriod  time.Duration
	HealthCheckInterval time.Duration
	ProbeFunc           func(ctx context.Context, outIface, dnsIface string) error
}

type FailoverStatus struct {
	PrimaryOutbound string `json:"primary_outbound,omitempty"`
	BackupOutbound  string `json:"backup_outbound,omitempty"`
	ActiveOutbound  string `json:"active_outbound,omitempty"`
	OnBackup        bool   `json:"on_backup"`
}

type Manager struct {
	dnsServers          []string
	outboundIface       string
	dnsIface            string
	backupOutboundIface string
	backupDNSIface      string
	failThreshold       int
	retryInterval       time.Duration
	primaryProbePeriod  time.Duration
	healthCheckInterval time.Duration
	probeFunc           func(ctx context.Context, outIface, dnsIface string) error

	resolver     *net.Resolver
	proxyURL     string
	proxyLn      net.Listener
	proxySrv     *http.Server
	proxyTr      *http.Transport
	defaultTr    *http.Transport
	dnsIdx       atomic.Uint32
	usingBackup  atomic.Bool
	failSignalCh chan struct{}
	closeOnce    sync.Once
	closeCh      chan struct{}

	mu sync.Mutex
}

func ParseDNSServers(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		raw = DefaultDNS
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(p); err != nil {
			p = net.JoinHostPort(p, "53")
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		out = []string{"1.1.1.1:53", "8.8.8.8:53"}
	}
	return out
}

func New(cfg Config) (*Manager, error) {
	servers := ParseDNSServers(cfg.DNS)
	outIface := strings.TrimSpace(cfg.OutboundIface)
	dnsIface := strings.TrimSpace(cfg.DNSIface)
	if dnsIface == "" {
		dnsIface = outIface
	}
	backupOut := strings.TrimSpace(cfg.BackupOutboundIface)
	backupDNS := strings.TrimSpace(cfg.BackupDNSIface)
	if backupDNS == "" {
		backupDNS = backupOut
	}
	if backupOut == outIface {
		backupOut = ""
		backupDNS = ""
	}
	failThreshold := cfg.FailThreshold
	if failThreshold <= 0 {
		failThreshold = DefaultFailThreshold
	}
	retryInterval := cfg.RetryInterval
	if retryInterval <= 0 {
		retryInterval = DefaultRetryInterval
	}
	probePeriod := cfg.PrimaryProbePeriod
	if probePeriod <= 0 {
		probePeriod = DefaultPrimaryProbePeriod
	}
	healthInterval := cfg.HealthCheckInterval
	if healthInterval <= 0 {
		healthInterval = DefaultHealthCheckInterval
	}

	m := &Manager{
		dnsServers:          servers,
		outboundIface:       outIface,
		dnsIface:            dnsIface,
		backupOutboundIface: backupOut,
		backupDNSIface:      backupDNS,
		failThreshold:       failThreshold,
		retryInterval:       retryInterval,
		primaryProbePeriod:  probePeriod,
		healthCheckInterval: healthInterval,
		failSignalCh:        make(chan struct{}, 1),
		closeCh:             make(chan struct{}),
	}
	if cfg.ProbeFunc != nil {
		m.probeFunc = cfg.ProbeFunc
	} else {
		m.probeFunc = m.defaultProbe
	}

	m.resolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return m.dialDNS(ctx, network)
		},
	}

	// Override Go's global default resolver and HTTP transport so all Go code uses our custom DNS & interface.
	net.DefaultResolver = m.resolver
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr := base.Clone()
		tr.DialContext = m.DialContext
		m.defaultTr = tr
		http.DefaultTransport = tr
	}

	if err := m.startProxy(); err != nil {
		return nil, err
	}

	if m.backupOutboundIface != "" {
		go m.failoverLoop()
		log.Printf("netcfg: custom DNS=%v outbound_iface=%q dns_iface=%q backup_iface=%q backup_dns_iface=%q local_proxy=%s",
			m.dnsServers, m.outboundIface, m.dnsIface, m.backupOutboundIface, m.backupDNSIface, m.proxyURL)
	} else {
		log.Printf("netcfg: custom DNS=%v outbound_iface=%q dns_iface=%q local_proxy=%s",
			m.dnsServers, m.outboundIface, m.dnsIface, m.proxyURL)
	}
	return m, nil
}

func (m *Manager) Status() FailoverStatus {
	out, _ := m.activeIfaces()
	return FailoverStatus{
		PrimaryOutbound: m.outboundIface,
		BackupOutbound:  m.backupOutboundIface,
		ActiveOutbound:  out,
		OnBackup:        m.usingBackup.Load(),
	}
}

func (m *Manager) activeIfaces() (outIface, dnsIface string) {
	if m.backupOutboundIface != "" && m.usingBackup.Load() {
		return m.backupOutboundIface, m.backupDNSIface
	}
	return m.outboundIface, m.dnsIface
}

func (m *Manager) notifyPrimaryError() {
	if m.backupOutboundIface == "" || m.usingBackup.Load() {
		return
	}
	select {
	case m.failSignalCh <- struct{}{}:
	default:
	}
}

func (m *Manager) closeIdleConns() {
	if m.proxyTr != nil {
		m.proxyTr.CloseIdleConnections()
	}
	if m.defaultTr != nil {
		m.defaultTr.CloseIdleConnections()
	}
}

func (m *Manager) defaultProbe(ctx context.Context, outIface, dnsIface string) error {
	var lastErr error
	// Verify real internet reachability through the target tunnel interface via HTTPS port on public DNS resolvers.
	for _, srv := range m.dnsServers {
		host, _, err := net.SplitHostPort(srv)
		if err != nil {
			continue
		}
		isV6 := strings.Contains(host, ":")
		d := &net.Dialer{
			Timeout:   6 * time.Second,
			LocalAddr: ifaceLocalAddr(outIface, "tcp", isV6),
			Control:   bindControl(outIface),
		}
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
		if err == nil {
			_ = conn.Close()
			return nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no probe targets")
	}
	return lastErr
}

func (m *Manager) failoverLoop() {
	for {
		if !m.usingBackup.Load() {
			// Steady state on primary: wait for periodic check or immediate error signal.
			timer := time.NewTimer(m.healthCheckInterval)
			select {
			case <-m.closeCh:
				timer.Stop()
				return
			case <-m.failSignalCh:
				timer.Stop()
			case <-timer.C:
			}

			if err := m.runProbe(m.outboundIface, m.dnsIface); err == nil {
				continue
			} else {
				log.Printf("netcfg: primary iface %q probe failed (1/%d): %v", m.outboundIface, m.failThreshold, err)
			}

			fails := 1
			for fails < m.failThreshold {
				t := time.NewTimer(m.retryInterval)
				select {
				case <-m.closeCh:
					t.Stop()
					return
				case <-t.C:
				}
				if err := m.runProbe(m.outboundIface, m.dnsIface); err == nil {
					log.Printf("netcfg: primary iface %q probe succeeded on retry; staying on primary", m.outboundIface)
					fails = 0
					break
				} else {
					fails++
					log.Printf("netcfg: primary iface %q probe failed (%d/%d): %v", m.outboundIface, fails, m.failThreshold, err)
				}
			}

			if fails >= m.failThreshold {
				m.usingBackup.Store(true)
				m.closeIdleConns()
				log.Printf("netcfg: primary iface %q failed %d consecutive times; failing over to backup %q",
					m.outboundIface, m.failThreshold, m.backupOutboundIface)
			}
			continue
		}

		// On backup: probe primary every PrimaryProbePeriod (2 minutes) and fail back immediately once healthy.
		t := time.NewTimer(m.primaryProbePeriod)
		select {
		case <-m.closeCh:
			t.Stop()
			return
		case <-t.C:
		}
		if err := m.runProbe(m.outboundIface, m.dnsIface); err == nil {
			m.usingBackup.Store(false)
			m.closeIdleConns()
			log.Printf("netcfg: primary iface %q recovered; switching back from backup %q",
				m.outboundIface, m.backupOutboundIface)
		} else {
			log.Printf("netcfg: primary iface %q still unreachable during %s probe: %v",
				m.outboundIface, m.primaryProbePeriod, err)
		}
	}
}

func (m *Manager) runProbe(outIface, dnsIface string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	return m.probeFunc(ctx, outIface, dnsIface)
}

func (m *Manager) Resolver() *net.Resolver {
	return m.resolver
}

func (m *Manager) ProxyURL() string {
	return m.proxyURL
}

func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		if m.closeCh != nil {
			close(m.closeCh)
		}
	})
	if m.proxySrv != nil {
		return m.proxySrv.Close()
	}
	return nil
}

// ProxyEnv returns an environment slice with HTTP_PROXY/HTTPS_PROXY/ALL_PROXY pointing to
// the embedded Go proxy so child processes (ytm_helper.py, yt-dlp) use our custom DNS and interface.
func (m *Manager) ProxyEnv(base []string) []string {
	if m == nil || m.proxyURL == "" {
		return base
	}
	skip := map[string]bool{
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
		"http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true,
	}
	out := make([]string, 0, len(base)+8)
	for _, kv := range base {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			if skip[kv[:idx]] {
				continue
			}
		}
		out = append(out, kv)
	}
	out = append(out,
		"HTTP_PROXY="+m.proxyURL,
		"HTTPS_PROXY="+m.proxyURL,
		"ALL_PROXY="+m.proxyURL,
		"NO_PROXY=localhost,127.0.0.1,::1",
		"http_proxy="+m.proxyURL,
		"https_proxy="+m.proxyURL,
		"all_proxy="+m.proxyURL,
		"no_proxy=localhost,127.0.0.1,::1",
	)
	return out
}

func ifaceLocalAddr(ifaceName, network string, preferIPv6 bool) net.Addr {
	if ifaceName == "" {
		return nil
	}
	ifi, err := net.InterfaceByName(ifaceName)
	if err != nil {
		return nil
	}
	addrs, err := ifi.Addrs()
	if err != nil {
		return nil
	}
	var fallback net.IP
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}
		isV4 := ip.To4() != nil
		if preferIPv6 && !isV4 {
			fallback = ip
			break
		}
		if !preferIPv6 && isV4 {
			fallback = ip.To4()
			break
		}
		if fallback == nil {
			fallback = ip
		}
	}
	if fallback == nil {
		return nil
	}
	if strings.HasPrefix(network, "udp") {
		return &net.UDPAddr{IP: fallback}
	}
	return &net.TCPAddr{IP: fallback}
}

func (m *Manager) dialDNS(ctx context.Context, network string) (net.Conn, error) {
	if network == "" {
		network = "udp"
	}
	_, dnsIface := m.activeIfaces()
	n := len(m.dnsServers)
	start := int(m.dnsIdx.Add(1)-1) % n
	var lastErr error
	for i := 0; i < n; i++ {
		srv := m.dnsServers[(start+i)%n]
		host, _, _ := net.SplitHostPort(srv)
		isV6 := strings.Contains(host, ":")
		d := &net.Dialer{
			Timeout:   4 * time.Second,
			LocalAddr: ifaceLocalAddr(dnsIface, network, isV6),
			Control:   bindControl(dnsIface),
		}
		conn, err := d.DialContext(ctx, network, srv)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	m.notifyPrimaryError()
	return nil, fmt.Errorf("custom DNS dial failed (%v): %w", m.dnsServers, lastErr)
}

func (m *Manager) LookupIP(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	// Try lookup; if first DNS server times out, retry once to hit next server in round-robin.
	var lastErr error
	attempts := len(m.dnsServers)
	if attempts < 2 {
		attempts = 2
	}
	for i := 0; i < attempts; i++ {
		subCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		addrs, err := m.resolver.LookupIPAddr(subCtx, host)
		cancel()
		if err == nil && len(addrs) > 0 {
			// Prefer IPv4 first for broader compatibility across containers/VPNs.
			var v4, v6 []net.IP
			for _, a := range addrs {
				if ip4 := a.IP.To4(); ip4 != nil {
					v4 = append(v4, ip4)
				} else {
					v6 = append(v6, a.IP)
				}
			}
			return append(v4, v6...), nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("resolve %q via %v: %w", host, m.dnsServers, lastErr)
}

// DialContext resolves host via our custom DNS and dials out via OutboundIface.
func (m *Manager) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := m.LookupIP(ctx, host)
	if err != nil {
		return nil, err
	}
	outIface, _ := m.activeIfaces()
	var lastErr error
	for _, ip := range ips {
		isV6 := ip.To4() == nil
		d := &net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
			LocalAddr: ifaceLocalAddr(outIface, network, isV6),
			Control:   bindControl(outIface),
		}
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no IP addresses found")
	} else if ctx.Err() == nil {
		m.notifyPrimaryError()
	}
	return nil, lastErr
}

func (m *Manager) startProxy() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("start local proxy: %w", err)
	}
	m.proxyLn = ln
	m.proxyURL = "http://" + ln.Addr().String()

	tr := &http.Transport{
		DialContext:           m.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	m.proxyTr = tr

	m.proxySrv = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				m.handleConnect(w, r)
				return
			}
			m.handleHTTPProxy(w, r, tr)
		}),
	}
	go func() {
		if err := m.proxySrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("netcfg: local proxy stopped: %v", err)
		}
	}()
	return nil
}

func (m *Manager) handleConnect(w http.ResponseWriter, r *http.Request) {
	dst, err := m.DialContext(r.Context(), "tcp", r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = dst.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	src, buf, err := hj.Hijack()
	if err != nil {
		_ = dst.Close()
		return
	}
	_, _ = src.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))

	go func() {
		defer dst.Close()
		defer src.Close()
		if buf != nil && buf.Reader.Buffered() > 0 {
			_, _ = io.CopyN(dst, buf.Reader, int64(buf.Reader.Buffered()))
		}
		_, _ = io.Copy(dst, src)
	}()
	go func() {
		defer dst.Close()
		defer src.Close()
		_, _ = io.Copy(src, dst)
	}()
}

func (m *Manager) handleHTTPProxy(w http.ResponseWriter, r *http.Request, tr *http.Transport) {
	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	outReq.Header.Del("Proxy-Connection")
	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
