package kerberos

import (
	"context"
	"net/http"
	"testing"
)

// scriptedTransport serves one response per call and records every
// request it receives.
type scriptedTransport struct {
	calls    int
	handler  func(call int, req *http.Request) *http.Response
	requests []*http.Request
}

func (s *scriptedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.calls++
	s.requests = append(s.requests, req)
	return s.handler(s.calls, req), nil
}

func negotiateChallenge(req *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{"Www-Authenticate": []string{"Negotiate"}},
		Body:       http.NoBody,
		Request:    req,
	}
}

func ok(req *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    req,
	}
}

// A request that was redirected from another host must not carry a
// SPNEGO token by default: the 401 Negotiate challenge is returned to
// the caller (the redirect layer) without a reactive retry, because the
// suppression branch bypasses the round tripper entirely.
func TestCrossHostRedirectSuppressesReactiveAuthByDefault(t *testing.T) {
	next := &scriptedTransport{handler: func(call int, req *http.Request) *http.Response {
		if call == 1 {
			return negotiateChallenge(req)
		}
		return ok(req)
	}}
	rt := NewSPNEGORoundTripper("", next, 0, false)

	req, err := http.NewRequestWithContext(
		WithRedirectOrigin(context.Background(), "original.example.com"),
		"GET", "https://other.example.com/", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 (challenge passed through, no retry)", resp.StatusCode)
	}
	if next.calls != 1 {
		t.Errorf("transport calls = %d, want 1 (no reactive retry on suppressed cross-host redirect)", next.calls)
	}
}

// With the opt-in (keep_token_on_redirect), the same cross-host
// redirect goes through the normal round-trip logic: a 401 Negotiate
// challenge triggers the reactive retry.
func TestKeepTokenOnRedirectBypassesSuppression(t *testing.T) {
	next := &scriptedTransport{handler: func(call int, req *http.Request) *http.Response {
		if call == 1 {
			return negotiateChallenge(req)
		}
		return ok(req)
	}}
	rt := NewSPNEGORoundTripper("", next, 0, false).WithKeepTokenOnRedirectWhen(true)

	req, err := http.NewRequestWithContext(
		WithRedirectOrigin(context.Background(), "original.example.com"),
		"GET", "https://other.example.com/", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200 (reactive retry must run)", resp.StatusCode)
	}
	if next.calls != 2 {
		t.Errorf("transport calls = %d, want 2 (initial + reactive retry)", next.calls)
	}
}

// The conditional builder must leave suppression intact when cond is
// false — the manifest default.
func TestKeepTokenOnRedirectWhenFalseKeepsSuppression(t *testing.T) {
	next := &scriptedTransport{handler: func(call int, req *http.Request) *http.Response {
		if call == 1 {
			return negotiateChallenge(req)
		}
		return ok(req)
	}}
	rt := NewSPNEGORoundTripper("", next, 0, false).WithKeepTokenOnRedirectWhen(false)

	req, err := http.NewRequestWithContext(
		WithRedirectOrigin(context.Background(), "original.example.com"),
		"GET", "https://other.example.com/", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 (suppression intact when cond is false)", resp.StatusCode)
	}
	if next.calls != 1 {
		t.Errorf("transport calls = %d, want 1", next.calls)
	}
}
