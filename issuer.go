package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// issuerTransport fetches the issuer's metadata and keys. The OIDC library asks for the keys again at every token that it
// cannot verify, and anyone can send one, so each answer, also a failure, is used again for a while.
type issuerTransport struct {
	keep time.Duration // Also the longest that a new key goes unnoticed.

	mu      sync.Mutex
	answers map[string]issuerAnswer
}

type issuerAnswer struct {
	until  time.Time
	status int
	header http.Header
	body   []byte
	err    error
}

func (t *issuerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	// Here rather than for the issuer alone, since its metadata and redirects name other URLs.
	if !isSecure(r.URL) {
		return nil, errors.New("the issuer and its keys must be fetched over https")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	key := r.URL.String()
	a, ok := t.answers[key]
	if !ok || time.Now().After(a.until) {
		a = fetch(r)
		a.until = time.Now().Add(t.keep)
		for k, old := range t.answers {
			if time.Now().After(old.until) {
				delete(t.answers, k)
			}
		}
		if t.answers == nil {
			t.answers = map[string]issuerAnswer{}
		}
		t.answers[key] = a
	}
	if a.err != nil {
		return nil, a.err
	}
	return &http.Response{
		StatusCode: a.status, Status: http.StatusText(a.status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: a.header.Clone(), Body: io.NopCloser(bytes.NewReader(a.body)), ContentLength: int64(len(a.body)), Request: r,
	}, nil
}

func fetch(r *http.Request) issuerAnswer {
	response, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		return issuerAnswer{err: err}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return issuerAnswer{status: response.StatusCode, header: response.Header, body: body, err: err}
}

// isSecure tells whether nobody on the network can change what u answers: https, or this machine for tests.
func isSecure(u *url.URL) bool {
	host := u.Hostname()
	return host != "" && (u.Scheme == "https" ||
		u.Scheme == "http" && (host == "localhost" || net.ParseIP(host).IsLoopback()))
}
