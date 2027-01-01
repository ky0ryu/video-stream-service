package api

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ky0ryu/video-upload-service/internal/handler"
)

// The limit is part of the client contract, so it is restated here instead of
// borrowed from the handler: raising the cap must break this test, which is what
// keeps the documented number and the served one from drifting apart.
const (
	contractMaxTitle = 200
	contractMaxDesc  = 2000
)

// rawPost sends a request with arbitrary headers and a tiny body. It is separate
// from postUpload because these tests care about headers in and status out.
func rawPost(t *testing.T, url string, headers map[string]string) (int, http.Header) {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader("x"))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header
}

func TestUploadRequiresTheBearerToken(t *testing.T) {
	srv := newTestServer(t).URL + "/upload"

	cases := map[string]map[string]string{
		"no header at all":     {},
		"empty header":         {"Authorization": ""},
		"wrong token":          {"Authorization": "Bearer not-the-token"},
		"right token words":    {"Authorization": "Bearer " + testToken + "x"},
		"wrong scheme":         {"Authorization": "Basic " + testToken},
		"token without scheme": {"Authorization": testToken},
	}
	for label, headers := range cases {
		code, resp := rawPost(t, srv, headers)
		if code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", label, code)
		}
		if resp.Get("WWW-Authenticate") == "" {
			t.Errorf("%s: no WWW-Authenticate challenge to tell clients how to authenticate", label)
		}
	}

	// rejected requests answer with the same JSON envelope as every other error
	if code, body := postUpload(t, srv, "wrong-token", map[string]string{"title": "x"}, false); code != http.StatusUnauthorized || !strings.Contains(body, "Unauthorized") {
		t.Errorf("status %d body %q: want the rendered 401 from ErrorHandler", code, body)
	}
}

func TestUploadAcceptsTheConfiguredToken(t *testing.T) {
	env := newTestEnv(t)
	code, body := postUpload(t, env.URL+"/upload", testToken, map[string]string{"title": "ok"}, false)

	if code == http.StatusUnauthorized || code == http.StatusForbidden {
		t.Fatalf("valid token was rejected: status %d body %q", code, body)
	}
	// The request carries no file, so the handler's own 400 is what separates
	// "the guard let it through" from "the guard stopped it".
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want the handler's 400 for the missing file (body %q)", code, body)
	}
}

// An unset token must not mean "anonymous is fine": ingest answers 503.
func TestUploadWithNoTokenConfiguredIsUnavailable(t *testing.T) {
	cfg := testConfig()
	cfg.IngestToken = ""
	srv := newTestEnvWith(t, cfg).URL + "/upload"

	for _, tc := range []struct {
		label   string
		headers map[string]string
	}{
		{"no header", nil},
		{"a bearer token anyway", map[string]string{"Authorization": "Bearer " + testToken}},
	} {
		if code, _ := rawPost(t, srv, tc.headers); code != http.StatusServiceUnavailable {
			t.Errorf("%s: status = %d, want 503", tc.label, code)
		}
	}

	// the response says what is wrong, rather than looking like a broken client
	if code, body := postUpload(t, srv, testToken, map[string]string{"title": "x"}, false); !strings.Contains(body, "Ingest is not configured") {
		t.Errorf("status %d body %q: want the reason stated", code, body)
	}
}

func TestThrottleRejectsAboveTheBurst(t *testing.T) {
	cfg := testConfig()
	// effectively frozen refill: whatever the burst allows is all a client gets
	cfg.IngestRateRPS = 0.000001
	srv := newTestEnvWith(t, cfg).URL + "/upload"

	for i := range ingestBurst {
		if code, _ := rawPost(t, srv, nil); code != http.StatusUnauthorized {
			t.Fatalf("request %d inside the burst: status = %d, want 401", i+1, code)
		}
	}

	code, resp := rawPost(t, srv, nil)
	if code != http.StatusTooManyRequests {
		t.Fatalf("request %d: status = %d, want 429", ingestBurst+1, code)
	}
	if resp.Get("Retry-After") == "" {
		t.Error("429 without Retry-After leaves clients guessing")
	}
}

// The throttle runs before the token check, otherwise the token is what gets
// brute forced at line speed.
func TestThrottleRunsBeforeAuthentication(t *testing.T) {
	cfg := testConfig()
	cfg.IngestRateRPS = 0.000001
	srv := newTestEnvWith(t, cfg).URL + "/upload"

	for range ingestBurst {
		rawPost(t, srv, map[string]string{"Authorization": "Bearer wrong"})
	}

	if code, _ := rawPost(t, srv, map[string]string{"Authorization": "Bearer wrong"}); code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429: the limiter must not let a guesser through as 401", code)
	}
}

// Playback is public and many requests per viewer; gating it would break the
// player, so the guards belong to ingest only.
func TestPlaybackStaysOpenAndUnthrottled(t *testing.T) {
	cfg := testConfig()
	cfg.IngestRateRPS = 0.000001
	srv := newTestEnvWith(t, cfg)

	for i := range 50 {
		resp, err := http.Get(srv.URL + handler.VideosRoute + "/" + testID)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("playback request %d: status = %d, want 200 (body %q)", i, resp.StatusCode, body)
		}
	}
}

// X-Forwarded-For is only believed from a listed proxy. Without that, one client
// could mint a fresh throttle bucket per request by changing a header.
func TestForwardedForIsOnlyBelievedFromTrustedProxies(t *testing.T) {
	spoofed := func(n int) map[string]string {
		return map[string]string{"X-Forwarded-For": "203.0.113." + string(rune('0'+n%10))}
	}

	t.Run("no proxies trusted", func(t *testing.T) {
		cfg := testConfig()
		cfg.IngestRateRPS = 0.000001
		srv := newTestEnvWith(t, cfg).URL + "/upload"

		var saw429 bool
		for i := range ingestBurst + 3 {
			if code, _ := rawPost(t, srv, spoofed(i)); code == http.StatusTooManyRequests {
				saw429 = true
				break
			}
		}
		if !saw429 {
			t.Fatal("forged X-Forwarded-For headers each bought a fresh bucket")
		}
	})

	t.Run("loopback listed", func(t *testing.T) {
		cfg := testConfig()
		cfg.IngestRateRPS = 0.000001
		cfg.TrustedProxies = []string{"127.0.0.0/8"}
		srv := newTestEnvWith(t, cfg).URL + "/upload"

		for i := range ingestBurst + 3 {
			if code, _ := rawPost(t, srv, spoofed(i)); code == http.StatusTooManyRequests {
				t.Fatalf("request %d: status 429, want the proxy's forwarded addresses to be counted separately", i+1)
			}
		}
	})
}

// The caps run before the file is looked at, and this fixture's validator rejects
// every file with 415, so a 400 here can only be the caps talking.
func TestOversizedTextFieldsAreRejected(t *testing.T) {
	env := newTestEnvWithValidator(t, testConfig(), rejectValidator{})

	cases := map[string]map[string]string{
		"title": {"title": strings.Repeat("a", contractMaxTitle+1), "description": "fine"},
		"descr": {"title": "fine", "description": strings.Repeat("b", contractMaxDesc+1)},
		"runes": {"title": strings.Repeat("\u00e9", contractMaxTitle+1)},
		"both":  {"title": strings.Repeat("c", contractMaxTitle+1), "description": strings.Repeat("d", contractMaxDesc+1)},
	}
	for label, fields := range cases {
		code, body := postUpload(t, env.URL+"/upload", testToken, fields, true)
		if code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (body %q)", label, code, body)
		}
	}
}

// The caps count characters, not bytes: a title of 200 characters in a two-byte
// script has to fit a 200 character limit, so the validator gets to answer instead.
func TestBoundaryLengthFieldsAreAccepted(t *testing.T) {
	env := newTestEnvWithValidator(t, testConfig(), rejectValidator{})

	code, body := postUpload(t, env.URL+"/upload", testToken, map[string]string{
		"title":       strings.Repeat("\u00e9", contractMaxTitle),
		"description": strings.Repeat("\u00fc", contractMaxDesc),
	}, true)

	if code == http.StatusBadRequest {
		t.Fatalf("boundary-length fields rejected: %q", body)
	}
	if code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415 from the validator: the caps must pass these through (body %q)", code, body)
	}
}

func TestLimiterRefillsOverTime(t *testing.T) {
	t0 := time.Now()
	lim := newLimiter(2, 2, 10) // 2 requests/second, burst 2

	for i := range 2 {
		if ok, _ := lim.allow("client", t0); !ok {
			t.Fatalf("request %d: denied while the burst still had tokens", i+1)
		}
	}

	ok, wait := lim.allow("client", t0)
	if ok {
		t.Fatal("third request in the same instant must be denied")
	}
	if wait <= 0 || wait > 500*time.Millisecond {
		t.Errorf("Retry-After = %v, want about 500ms for the next token", wait)
	}

	// half a second at 2/s buys exactly one token
	if ok, _ := lim.allow("client", t0.Add(500*time.Millisecond)); !ok {
		t.Error("no token after a full refill interval")
	}
	if ok, _ := lim.allow("client", t0.Add(500*time.Millisecond)); ok {
		t.Error("two tokens after one refill interval")
	}
}

func TestLimiterNeverRefillsAboveBurst(t *testing.T) {
	t0 := time.Now()
	lim := newLimiter(10, 3, 10)
	lim.allow("client", t0)

	allowed := 0
	for range 5 {
		if ok, _ := lim.allow("client", t0.Add(time.Hour)); ok {
			allowed++
		}
	}
	if allowed != 3 {
		t.Errorf("after an idle hour, %d requests allowed, want the burst of 3", allowed)
	}
}

// The table is what an address-spraying client would grow, so it must stay bounded
// and evict the client it has not seen longest.
func TestLimiterTableIsBounded(t *testing.T) {
	t0 := time.Now()
	lim := newLimiter(1, 1, 2)

	lim.allow("a", t0)
	lim.allow("b", t0)
	lim.allow("a", t0.Add(time.Millisecond)) // "a" becomes the newest, "b" the oldest
	lim.allow("c", t0.Add(2*time.Millisecond))

	if got := len(lim.buckets); got > 2 {
		t.Fatalf("table grew to %d buckets, max is 2", got)
	}
	if ok, _ := lim.allow("a", t0.Add(3*time.Millisecond)); ok {
		t.Error("a kept its bucket but was denied anyway, or eviction removed the wrong client")
	}
	if ok, _ := lim.allow("b", t0.Add(3*time.Millisecond)); !ok {
		t.Error("b should have been evicted, giving it a fresh bucket on return")
	}
}

// Eviction touches a map and a list together; this keeps them consistent while
// several requests share the table, and gives -race something to check.
func TestLimiterIsSafeUnderConcurrency(t *testing.T) {
	lim := newLimiter(1000, 100, 50)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := range 200 {
				lim.allow(fmt.Sprintf("client-%d-%d", i%3, j%9), time.Now())
			}
		}(i)
	}
	wg.Wait()

	lim.mu.Lock()
	defer lim.mu.Unlock()
	if len(lim.buckets) > 50 {
		t.Errorf("table grew to %d buckets under load, cap is 50", len(lim.buckets))
	}
	if lim.seen.Len() != len(lim.buckets) {
		t.Errorf("seen list holds %d entries, buckets holds %d", lim.seen.Len(), len(lim.buckets))
	}
}

func TestClientKey(t *testing.T) {
	cases := map[string]string{
		"203.0.113.7":                            "203.0.113.7",
		"::ffff:203.0.113.7":                     "203.0.113.7",
		"2001:db8:1234:5678:1111:2222:3333:4444": "2001:db8:1234:5678::",
		"2001:db8:1234:5678:9999:aaaa:bbbb:cccc": "2001:db8:1234:5678::",
		"2001:db8:1234:5679::1":                  "2001:db8:1234:5679::",
		"not-an-address":                         "not-an-address",
	}
	for in, want := range cases {
		if got := clientKey(in); got != want {
			t.Errorf("clientKey(%q) = %q, want %q", in, got, want)
		}
	}
}
