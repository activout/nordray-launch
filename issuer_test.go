package main

import (
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestTokensThatCannotBeVerifiedDoNotFetchTheKeysEachTime(t *testing.T) {
	l := launch(t)
	stranger, _ := rsa.GenerateKey(rand.Reader, 2048)
	var fetches atomic.Int32
	real := http.DefaultTransport
	http.DefaultTransport = roundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/keys" {
			fetches.Add(1)
		}
		return real.RoundTrip(r)
	})
	defer func() { http.DefaultTransport = real }()
	for range 5 {
		status, _ := l.post(t, "/_launch/release", l.sign(token{}, stranger), nil)
		want(t, "forged", status, 401)
	}
	want(t, "fetches", fetches.Load(), int32(1))
	status, _ := l.upload(t, sha("a"), "app")
	want(t, "genuine", status, 200)
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestIssuerAnswersAreKeptForAWhile(t *testing.T) {
	var asked atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		switch r.URL.Path {
		case "/insecure":
			http.Redirect(w, r, "http://keys.test/", http.StatusFound)
		case "/broken":
			panic(http.ErrAbortHandler)
		}
	}))
	defer issuer.Close()
	transport := &issuerTransport{keep: time.Hour}
	client := &http.Client{Transport: transport}
	get := func(path string) error {
		response, err := client.Get(issuer.URL + path)
		if err == nil {
			response.Body.Close()
		}
		return err
	}
	for range 3 {
		if err := get("/"); err != nil {
			t.Fatal(err)
		}
	}
	want(t, "asked", asked.Load(), int32(1))
	if get("/broken") == nil {
		t.Error("a failure was not reported")
	}
	before := asked.Load() // The standard library may have tried twice.
	if get("/broken") == nil {
		t.Error("a failure was not reported again")
	}
	want(t, "asked after a failure", asked.Load(), before)
	if get("/insecure") == nil {
		t.Error("followed a redirect to http")
	}

	// A new key is noticed when the time is up.
	asked.Store(0)
	client.Transport = &issuerTransport{keep: time.Nanosecond}
	for range 2 {
		get("/")
		time.Sleep(time.Millisecond)
	}
	want(t, "asked later", asked.Load(), int32(2))
}

func TestIssuerMustBeSecure(t *testing.T) {
	for issuer, ok := range map[string]bool{
		"": true, "https://ci.test": true, "https://ci.test/api/actions": true, "http://localhost:9000": true,
		"http://127.0.0.1:9000": true, "http://[::1]:9000": true, "http://ci.test": false, "http://localhost.ci.test": false,
		"http://127.0.0.1.ci.test": false, "http://localhost@ci.test": false, "ci.test": false, "https://": false,
		"https://ci.test?x=1": false, "https://ci.test/#x": false, "https://ci.test?": false, "file:///x": false,
	} {
		_, err := readConfig(func(name string) string {
			if name == "LAUNCH_ISSUER" {
				return issuer
			}
			return ""
		}, []string{"app"})
		want(t, issuer, err == nil, ok)
	}
}
