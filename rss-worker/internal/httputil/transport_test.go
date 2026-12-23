package httputil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestSharedTransport_NotNil(t *testing.T) {
	if SharedTransport == nil {
		t.Fatal("SharedTransport is nil")
	}
}

func TestSharedTransport_MaxIdleConns(t *testing.T) {
	if SharedTransport.MaxIdleConns != 100 {
		t.Errorf("MaxIdleConns = %d, want 100", SharedTransport.MaxIdleConns)
	}
}

func TestSharedTransport_MaxIdleConnsPerHost(t *testing.T) {
	if SharedTransport.MaxIdleConnsPerHost != 10 {
		t.Errorf("MaxIdleConnsPerHost = %d, want 10", SharedTransport.MaxIdleConnsPerHost)
	}
}

func TestSharedTransport_IdleConnTimeout(t *testing.T) {
	if SharedTransport.IdleConnTimeout != 90*time.Second {
		t.Errorf("IdleConnTimeout = %v, want 90s", SharedTransport.IdleConnTimeout)
	}
}

func TestSharedTransport_ForceAttemptHTTP2(t *testing.T) {
	if !SharedTransport.ForceAttemptHTTP2 {
		t.Error("ForceAttemptHTTP2 = false, want true")
	}
}

func TestNewClient_Timeout(t *testing.T) {
	client := NewClient(5 * time.Second)
	if client.Timeout != 5*time.Second {
		t.Errorf("Timeout = %v, want 5s", client.Timeout)
	}
}

func TestNewClient_UsesSharedTransport(t *testing.T) {
	client := NewClient(5 * time.Second)
	if client.Transport != SharedTransport {
		t.Error("client.Transport is not SharedTransport (expected same pointer)")
	}
}

func TestNewClientWithRedirectLimit_Timeout(t *testing.T) {
	client := NewClientWithRedirectLimit(7*time.Second, 3)
	if client.Timeout != 7*time.Second {
		t.Errorf("Timeout = %v, want 7s", client.Timeout)
	}
	if client.Transport != SharedTransport {
		t.Error("Transport is not SharedTransport")
	}
	if client.CheckRedirect == nil {
		t.Fatal("CheckRedirect is nil")
	}
}

func TestNewClientWithTransport_UsesSuppliedTransportAndCap(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/0":
			http.Redirect(w, r, "/1", http.StatusFound)
		case "/1":
			http.Redirect(w, r, "/2", http.StatusFound)
		case "/2":
			http.Redirect(w, r, "/3", http.StatusFound)
		case "/3":
			fmt.Fprint(w, "final")
		}
	}))
	defer server.Close()

	custom := &http.Transport{}
	client := NewClientWithTransport(4*time.Second, custom, 1)

	if client.Timeout != 4*time.Second {
		t.Errorf("Timeout = %v, want 4s", client.Timeout)
	}
	if client.Transport != custom {
		t.Error("Transport is not the supplied transport")
	}
	if client.CheckRedirect == nil {
		t.Fatal("CheckRedirect is nil")
	}

	// The cap applies through the supplied transport: stop at the first
	// redirect instead of following to /3.
	resp, err := client.Get(server.URL + "/0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Errorf("StatusCode = %d, want %d (redirect stopped)", resp.StatusCode, http.StatusFound)
	}
}

func TestNewClientWithRedirectLimit_StopsAtLimit(t *testing.T) {
	const maxRedirects = 2

	// Chain of redirects: /0 -> /1 -> /2 -> /3
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/0":
			http.Redirect(w, r, "/1", http.StatusFound)
		case "/1":
			http.Redirect(w, r, "/2", http.StatusFound)
		case "/2":
			http.Redirect(w, r, "/3", http.StatusFound)
		case "/3":
			fmt.Fprint(w, "final")
		}
	}))
	defer server.Close()

	client := NewClientWithRedirectLimit(5*time.Second, maxRedirects)

	resp, err := client.Get(server.URL + "/0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	// With maxRedirects=2, should stop after 2 redirects (at /2) and return that redirect response
	if resp.StatusCode != http.StatusFound {
		t.Errorf("StatusCode = %d, want %d (redirect stopped)", resp.StatusCode, http.StatusFound)
	}
}

func TestNewClientWithRedirectLimit_AllowsWithinLimit(t *testing.T) {
	// One redirect: /start -> /end
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/end", http.StatusFound)
		case "/end":
			fmt.Fprint(w, "done")
		}
	}))
	defer server.Close()

	client := NewClientWithRedirectLimit(5*time.Second, 2)

	resp, err := client.Get(server.URL + "/start")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

// --- RateLimitingTransport tests ---

func TestRateLimitingTransport_SerializesSameHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer server.Close()

	// 5 rps with burst 1 → first request goes through immediately, each
	// subsequent one waits ~200ms.
	client := NewRateLimitedClient(5*time.Second, 5.0, 1, 0)

	start := time.Now()
	const n = 3
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			resp, err := client.Get(server.URL)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)

	// 3 requests at 5 rps, burst 1: second waits ~200ms, third ~400ms.
	// Total should be at least ~350ms. Allow generous slop for CI jitter.
	const minWait = 300 * time.Millisecond
	if elapsed < minWait {
		t.Errorf("elapsed = %v, expected ≥ %v — rate limit not applied", elapsed, minWait)
	}
}

func TestRateLimitingTransport_DifferentHostsIndependent(t *testing.T) {
	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "A")
	}))
	defer serverA.Close()
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "B")
	}))
	defer serverB.Close()

	// 1 rps with burst 1 per host. Two hosts → both first requests land
	// immediately; total wall time should stay well under 1 second.
	client := NewRateLimitedClient(5*time.Second, 1.0, 1, 0)

	start := time.Now()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		resp, err := client.Get(serverA.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	go func() {
		defer wg.Done()
		resp, err := client.Get(serverB.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	wg.Wait()
	elapsed := time.Since(start)

	// Both should complete fast (each host had burst=1 available).
	if elapsed > 500*time.Millisecond {
		t.Errorf("elapsed = %v, expected <500ms — different hosts should not share a limiter", elapsed)
	}
}

func TestRateLimitingTransport_CancelShortCircuits(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer server.Close()

	// 0.5 rps with burst 1 → second request would have to wait ~2s.
	client := NewRateLimitedClient(5*time.Second, 0.5, 1, 0)

	// Burn the burst so the next request has to wait.
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatalf("first request unexpected error: %v", err)
	}
	_ = resp.Body.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}

	// Cancel before sending; Wait should return ctx.Err quickly.
	cancel()
	start := time.Now()
	_, err = client.Do(req)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error from cancelled context, got nil")
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("elapsed = %v, expected fast short-circuit on cancel", elapsed)
	}
}

// TestNewRateLimitingTransport_NilBaseUsesSafeTransport covers the `base == nil`
// branch — callers can pass nil and the transport falls back to SafeTransport
// (the SSRF-aware variant used by all user-content clients).
func TestNewRateLimitingTransport_NilBaseUsesSafeTransport(t *testing.T) {
	rt := NewRateLimitingTransport(nil, 10.0, 1)
	if rt.base != SafeTransport {
		t.Error("nil base should default to SafeTransport")
	}
}

// TestNewRateLimitedClient_ZeroMaxRedirectsSkipsCheckRedirect covers the path
// where maxRedirects==0 — the client should NOT install a CheckRedirect func,
// leaving Go's default (10 redirects) in place.
func TestNewRateLimitedClient_ZeroMaxRedirectsSkipsCheckRedirect(t *testing.T) {
	client := NewRateLimitedClient(5*time.Second, 100.0, 10, 0)
	if client.CheckRedirect != nil {
		t.Error("maxRedirects==0 should leave CheckRedirect nil (Go default)")
	}
}

// TestNewRateLimitedClient_FollowsRedirectWithinLimit covers the `return nil`
// path of CheckRedirect — one redirect under a generous maxRedirects cap
// should be followed to completion.
func TestNewRateLimitedClient_FollowsRedirectWithinLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/end", http.StatusFound)
		case "/end":
			fmt.Fprint(w, "done")
		}
	}))
	defer server.Close()

	client := NewRateLimitedClient(5*time.Second, 100.0, 10, 5)
	resp, err := client.Get(server.URL + "/start")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d, want 200 (redirect followed)", resp.StatusCode)
	}
}

func TestNewRateLimitedClient_AppliesRedirectLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a":
			http.Redirect(w, r, "/b", http.StatusFound)
		case "/b":
			http.Redirect(w, r, "/c", http.StatusFound)
		case "/c":
			fmt.Fprint(w, "done")
		}
	}))
	defer server.Close()

	// maxRedirects=1 means we stop after the first redirect.
	client := NewRateLimitedClient(5*time.Second, 100.0, 10, 1)
	resp, err := client.Get(server.URL + "/a")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusFound {
		t.Errorf("StatusCode = %d, want %d", resp.StatusCode, http.StatusFound)
	}
}

// --- SSRF guard tests ---

func TestIsForbiddenIP(t *testing.T) {
	// allowLoopback is enabled in TestMain so loopback returns false here.
	cases := []struct {
		name string
		ip   net.IP
		want bool
	}{
		{"nil", nil, true},
		{"loopback v4 (exempted in tests)", net.ParseIP("127.0.0.1"), false},
		{"loopback v6 (exempted in tests)", net.ParseIP("::1"), false},
		{"private 10.x", net.ParseIP("10.0.0.1"), true},
		{"private 172.16.x", net.ParseIP("172.16.0.1"), true},
		{"private 192.168.x", net.ParseIP("192.168.1.1"), true},
		{"link-local 169.254.x (AWS IMDS)", net.ParseIP("169.254.169.254"), true},
		{"multicast", net.ParseIP("224.0.0.1"), true},
		{"unspecified v4", net.ParseIP("0.0.0.0"), true},
		{"unspecified v6", net.ParseIP("::"), true},
		{"this-network 0.0.0.1 (routes to localhost on Linux)", net.ParseIP("0.0.0.1"), true},
		{"this-network 0.255.255.255", net.ParseIP("0.255.255.255"), true},
		{"this-network v4-mapped", net.ParseIP("::ffff:0.1.2.3"), true},
		{"public 8.8.8.8", net.ParseIP("8.8.8.8"), false},
		{"public 1.1.1.1", net.ParseIP("1.1.1.1"), false},
		{"ULA v6", net.ParseIP("fc00::1"), true},
		{"link-local v6", net.ParseIP("fe80::1"), true},
		// Ranges the stdlib classifiers miss (forbiddenCIDRs).
		{"CGNAT 100.64.x (RFC 6598)", net.ParseIP("100.64.0.1"), true},
		{"CGNAT end-of-range", net.ParseIP("100.127.255.254"), true},
		{"CGNAT v4-mapped", net.ParseIP("::ffff:100.64.0.1"), true},
		{"NAT64 wrapping IMDS (RFC 6052)", net.ParseIP("64:ff9b::a9fe:a9fe"), true},
		{"6to4 (RFC 3056)", net.ParseIP("2002::1"), true},
		{"Teredo (RFC 4380)", net.ParseIP("2001::1"), true},
		{"benchmarking 198.18.x (RFC 2544)", net.ParseIP("198.18.0.1"), true},
		{"documentation 192.0.2.x (RFC 5737)", net.ParseIP("192.0.2.1"), true},
		{"6to4 relay anycast 192.88.99.x (RFC 7526)", net.ParseIP("192.88.99.1"), true},
		{"Class-E reserved 240.x (RFC 1112)", net.ParseIP("240.0.0.1"), true},
		{"limited broadcast 255.255.255.255", net.ParseIP("255.255.255.255"), true},
		{"Azure WireServer 168.63.129.16 (reachable from GitHub runners)", net.ParseIP("168.63.129.16"), true},
		{"Azure WireServer v4-mapped", net.ParseIP("::ffff:168.63.129.16"), true},
		{"168.63.129.17 is outside the /32", net.ParseIP("168.63.129.17"), false},
		{"IPv4-compatible wrapping IMDS (RFC 4291 ::/96)", net.ParseIP("::169.254.169.254"), true},
		{"IPv4-compatible wrapping a public v4", net.ParseIP("::8.8.8.8"), true},
		{"site-local fec0::1 (RFC 3879)", net.ParseIP("fec0::1"), true},
		{"site-local end of range", net.ParseIP("feff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"), true},
		{"public v6 2001:4860 not blocked", net.ParseIP("2001:4860:4860::8888"), false},
		{"malformed length fails closed", net.IP{0x01}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsForbiddenIP(c.ip); got != c.want {
				t.Errorf("IsForbiddenIP(%v) = %v, want %v", c.ip, got, c.want)
			}
		})
	}
}

func TestIsForbiddenIP_LoopbackToggle(t *testing.T) {
	// Temporarily disable loopback exemption to exercise the blocked branch.
	prev := SetAllowLoopback(false)
	t.Cleanup(func() { SetAllowLoopback(prev) })
	if !IsForbiddenIP(net.ParseIP("127.0.0.1")) {
		t.Error("with allowLoopback=false, 127.0.0.1 should be forbidden")
	}
	if !IsForbiddenIP(net.ParseIP("::1")) {
		t.Error("with allowLoopback=false, ::1 should be forbidden")
	}
}

func TestValidateSSRFTarget_Schemes(t *testing.T) {
	cases := []struct {
		raw     string
		wantErr bool
	}{
		{"https://example.com/path", false},
		{"http://example.com", false},
		{"javascript:alert(1)", true},
		{"data:text/plain,hi", true},
		{"file:///etc/passwd", true},
		{"ftp://example.com", true},
		{"://nohost", true},
	}
	for _, c := range cases {
		t.Run(c.raw, func(t *testing.T) {
			err := ValidateSSRFTarget(c.raw)
			if (err != nil) != c.wantErr {
				t.Errorf("ValidateSSRFTarget(%q) err=%v, wantErr=%v", c.raw, err, c.wantErr)
			}
		})
	}
}

func TestValidateSSRFTarget_EmptyHost(t *testing.T) {
	if err := ValidateSSRFTarget("https://"); err == nil {
		t.Error("expected error on empty host")
	}
}

func TestValidateSSRFTarget_IPLiteralForbidden(t *testing.T) {
	prev := SetAllowLoopback(false)
	t.Cleanup(func() { SetAllowLoopback(prev) })
	for _, u := range []string{
		"http://127.0.0.1/x",
		"http://10.0.0.1/x",
		"http://169.254.169.254/latest/meta-data",
		"http://[::1]/x",
	} {
		if err := ValidateSSRFTarget(u); err == nil {
			t.Errorf("expected SSRF block for %q", u)
		}
	}
}

func TestValidateSSRFTarget_IPLiteralAllowed(t *testing.T) {
	// 8.8.8.8 (Google DNS) is public and routable.
	if err := ValidateSSRFTarget("https://8.8.8.8/"); err != nil {
		t.Errorf("unexpected error for public IP: %v", err)
	}
}

func TestValidateSSRFTarget_LookupError(t *testing.T) {
	prev := lookupIP
	t.Cleanup(func() { lookupIP = prev })
	lookupIP = func(_ context.Context, _ string) ([]net.IP, error) {
		return nil, errors.New("resolve error")
	}
	if err := ValidateSSRFTarget("https://nonexistent.example"); err == nil {
		t.Error("expected resolution error")
	}
}

func TestValidateSSRFTarget_LookupReturnsForbiddenIP(t *testing.T) {
	prev := lookupIP
	t.Cleanup(func() { lookupIP = prev })
	lookupIP = func(_ context.Context, _ string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("10.0.0.1")}, nil
	}
	if err := ValidateSSRFTarget("https://looks-public.example"); err == nil {
		t.Error("expected SSRF block when DNS returns private IP")
	}
}

func TestValidateSSRFTarget_LookupSuccess(t *testing.T) {
	prev := lookupIP
	t.Cleanup(func() { lookupIP = prev })
	lookupIP = func(_ context.Context, _ string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("8.8.8.8")}, nil
	}
	if err := ValidateSSRFTarget("https://example.com"); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestValidateSSRFTarget_ParseError(t *testing.T) {
	// A malformed URL with control chars triggers url.Parse failure.
	if err := ValidateSSRFTarget("ht%tp://bad"); err == nil {
		t.Error("expected parse error")
	}
}

func TestSecureDialContext_RejectsBadAddress(t *testing.T) {
	_, err := SecureDialContext(context.Background(), "tcp", "no-port")
	if err == nil {
		t.Error("expected SplitHostPort error")
	}
}

func TestSecureDialContext_RejectsForbiddenIPLiteral(t *testing.T) {
	prev := SetAllowLoopback(false)
	t.Cleanup(func() { SetAllowLoopback(prev) })
	_, err := SecureDialContext(context.Background(), "tcp", "127.0.0.1:9999")
	if err == nil {
		t.Error("expected SSRF block for loopback")
	}
}

func TestSecureDialContext_RejectsLookupError(t *testing.T) {
	prev := lookupIP
	t.Cleanup(func() { lookupIP = prev })
	lookupIP = func(_ context.Context, _ string) ([]net.IP, error) {
		return nil, errors.New("dns fail")
	}
	_, err := SecureDialContext(context.Background(), "tcp", "example.com:443")
	if err == nil {
		t.Error("expected lookup error")
	}
}

func TestSecureDialContext_RejectsEmptyResolvedIPs(t *testing.T) {
	prev := lookupIP
	t.Cleanup(func() { lookupIP = prev })
	lookupIP = func(_ context.Context, _ string) ([]net.IP, error) {
		return []net.IP{}, nil
	}
	_, err := SecureDialContext(context.Background(), "tcp", "example.com:443")
	if err == nil {
		t.Error("expected error on empty IP list")
	}
}

func TestSecureDialContext_RejectsForbiddenResolvedIP(t *testing.T) {
	prev := lookupIP
	t.Cleanup(func() { lookupIP = prev })
	lookupIP = func(_ context.Context, _ string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("169.254.169.254")}, nil
	}
	_, err := SecureDialContext(context.Background(), "tcp", "looks-public.example:443")
	if err == nil {
		t.Error("expected SSRF block")
	}
}

func TestSecureDialContext_ConnectsToAllowedHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	host, port, err := net.SplitHostPort(server.URL[len("http://"):])
	if err != nil {
		t.Fatal(err)
	}
	// SecureDialContext + 127.0.0.1 works under the test loopback exemption.
	conn, err := SecureDialContext(context.Background(), "tcp", net.JoinHostPort(host, port))
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
}

func TestNewRateLimitedClient_RedirectsValidatedPerHop(t *testing.T) {
	// Build a redirect chain whose final hop points at a forbidden host. The
	// CheckRedirect should catch and reject it before the dial.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client := NewRateLimitedClient(5*time.Second, 100.0, 10, 3)
	resp, err := client.Get(server.URL + "/start")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected redirect-to-IMDS to be blocked")
	}
}
