package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var testBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "hakrawler-bin-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	testBin = filepath.Join(dir, "hakrawler")
	cmd := exec.Command("go", "build", "-o", testBin, ".")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build failed:", err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func TestSubsScopeFilter(t *testing.T) {
	filter := subsScopeFilter("example.com")
	inScope := []string{
		"http://example.com",
		"https://example.com/",
		"https://example.com/path",
		"https://example.com?x=1",
		"https://example.com#frag",
		"https://example.com:8443/path",
		"https://www.example.com/",
		"https://a.b.example.com/foo",
		"HTTP://WWW.EXAMPLE.COM/foo",
	}
	outOfScope := []string{
		"https://example.com.other.org/",
		"https://other.org/https://example.com",
		"https://other.org/?next=https://example.com",
		"https://notexample.com/",
		"https://example.com.evil.com/login",
		"https://evil-example.com/",
		"ftp://example.com/",
	}
	for _, u := range inScope {
		if !filter.MatchString(u) {
			t.Errorf("expected in-scope URL to match: %s", u)
		}
	}
	for _, u := range outOfScope {
		if filter.MatchString(u) {
			t.Errorf("expected out-of-scope URL to be rejected: %s", u)
		}
	}
}

func TestParseProxyURL(t *testing.T) {
	u, err := parseProxyURL("http://127.0.0.1:8080")
	if err != nil {
		t.Fatalf("valid proxy rejected: %v", err)
	}
	if u.Host != "127.0.0.1:8080" {
		t.Fatalf("unexpected host: %s", u.Host)
	}

	for _, raw := range []string{":", "not-a-url", "://bad", "http://", "127.0.0.1:8080"} {
		if _, err := parseProxyURL(raw); err == nil {
			t.Errorf("expected invalid proxy %q to fail", raw)
		}
	}
}

func TestResolveProxyFallsBackToEnv(t *testing.T) {
	t.Setenv("PROXY", "http://127.0.0.1:8080")
	u, err := resolveProxy("")
	if err != nil {
		t.Fatalf("PROXY env rejected: %v", err)
	}
	if u == nil || u.Host != "127.0.0.1:8080" {
		t.Fatalf("expected PROXY env to be used, got %#v", u)
	}

	u, err = resolveProxy("http://127.0.0.1:9090")
	if err != nil {
		t.Fatalf("flag proxy rejected: %v", err)
	}
	if u.Host != "127.0.0.1:9090" {
		t.Fatalf("flag proxy should override PROXY, got %s", u.Host)
	}
}

func TestSubsDoesNotCrawlOutOfScopeHost(t *testing.T) {
	var oosHits atomic.Int32
	oosLn, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Fatalf("ipv6 listen failed: %v", err)
	}
	oos := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oosHits.Add(1)
		fmt.Fprint(w, `<html><a href="/oos-child">x</a></html>`)
	}))
	oos.Listener = oosLn
	oos.Start()
	defer oos.Close()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `<html><a href="/in-scope">in</a><a href="%s/leak?u=%s/">oos</a></html>`, oos.URL, "http://"+r.Host)
	}))
	defer target.Close()

	out, err := runHakrawler(t, []string{"-subs", "-d", "2", "-u"}, target.URL+"/\n", directEnv())
	if err != nil {
		t.Fatalf("hakrawler failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, target.URL+"/in-scope") {
		t.Fatalf("expected in-scope URL in output:\n%s", out)
	}
	if strings.Contains(out, oos.URL+"/oos-child") {
		t.Fatalf("out-of-scope host was crawled:\n%s", out)
	}
	if oosHits.Load() != 0 {
		t.Fatalf("out-of-scope host was crawled %d times", oosHits.Load())
	}
}

func TestTimeoutStopsCrawl(t *testing.T) {
	var hits atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		time.Sleep(250 * time.Millisecond)
		var b strings.Builder
		b.WriteString("<html>")
		for i := 0; i < 12; i++ {
			fmt.Fprintf(&b, `<a href="/p%d">l</a>`, i)
		}
		b.WriteString("</html>")
		fmt.Fprint(w, b.String())
	}))
	defer slow.Close()

	start := time.Now()
	out, err := runHakrawler(t, []string{"-timeout", "1", "-d", "3", "-t", "4"}, slow.URL+"/\n", directEnv())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("hakrawler failed: %v\n%s", err, out)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("timeout did not stop crawl promptly, elapsed %s", elapsed)
	}

	after := hits.Load()
	time.Sleep(800 * time.Millisecond)
	if hits.Load() != after {
		t.Fatalf("crawl kept requesting after exit: before=%d after=%d", after, hits.Load())
	}
}

func TestTimeoutDoesNotOverlapNextURL(t *testing.T) {
	var slowHitsAfter atomic.Int32
	var secondStarted atomic.Bool

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		if secondStarted.Load() {
			slowHitsAfter.Add(1)
		}
		time.Sleep(200 * time.Millisecond)
		fmt.Fprint(w, `<html><a href="/a">a</a><a href="/b">b</a><a href="/c">c</a><a href="/d">d</a></html>`)
	}))
	defer slow.Close()

	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		secondStarted.Store(true)
		fmt.Fprint(w, `<html><a href="/done">d</a></html>`)
	}))
	defer fast.Close()

	input := slow.URL + "/\n" + fast.URL + "/\n"
	out, err := runHakrawler(t, []string{"-timeout", "1", "-d", "3", "-t", "4"}, input, directEnv())
	if err != nil {
		t.Fatalf("hakrawler failed: %v\n%s", err, out)
	}
	if slowHitsAfter.Load() != 0 {
		t.Fatalf("timed-out crawl kept running during next URL: %d requests", slowHitsAfter.Load())
	}
}

func TestInvalidProxyRejected(t *testing.T) {
	cmd := exec.Command(testBin, "-proxy", "not-a-url")
	cmd.Stdin = strings.NewReader("http://127.0.0.1/\n")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected invalid -proxy to fail, output:\n%s", out)
	}
	if !strings.Contains(string(out), "Error parsing proxy URL") {
		t.Fatalf("expected proxy validation error, got:\n%s", out)
	}
}

func TestProxyEnvIsHonoured(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var proxied atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			proxied.Add(1)
			conn.Close()
		}
	}()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><a href="/in-scope">in</a></html>`)
	}))
	defer target.Close()

	env := append(os.Environ(), "PROXY=http://"+ln.Addr().String())
	_, _ = runHakrawler(t, nil, target.URL+"/\n", env)
	if proxied.Load() == 0 {
		t.Fatal("PROXY environment variable was ignored")
	}
}

func TestDefaultCrawlFindsLinks(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `<html><a href="/in-scope">in</a></html>`)
	}))
	defer target.Close()

	out, err := runHakrawler(t, nil, target.URL+"/\n", directEnv())
	if err != nil {
		t.Fatalf("hakrawler failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, target.URL+"/in-scope") {
		t.Fatalf("expected default crawl output to include discovered link:\n%s", out)
	}
}

func TestMetaRefreshIsFollowed(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			http.NotFound(w, r)
		case "/":
			fmt.Fprint(w, `<html><head><meta http-equiv="Refresh" content="0; URL='/home'"></head></html>`)
		case "/home":
			fmt.Fprint(w, `<html><a href="/from-refresh">next</a></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer target.Close()

	out, err := runHakrawler(t, []string{"-d", "2"}, target.URL+"/\n", directEnv())
	if err != nil {
		t.Fatalf("hakrawler failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, target.URL+"/home") {
		t.Fatalf("expected meta refresh target in output:\n%s", out)
	}
	if !strings.Contains(out, target.URL+"/from-refresh") {
		t.Fatalf("expected links on the meta refresh target in output:\n%s", out)
	}
}

func directEnv() []string {
	return append(os.Environ(), "PROXY=")
}

func runHakrawler(t *testing.T, args []string, stdin string, env []string) (string, error) {
	t.Helper()
	cmd := exec.Command(testBin, args...)
	cmd.Stdin = strings.NewReader(stdin)
	if env != nil {
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}
