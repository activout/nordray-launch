package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// The test binary is also the app that is launched. Files in its release decide how it behaves.
func TestMain(m *testing.M) {
	switch os.Getenv("FAKE") {
	case "app":
		fakeApp()
	case "":
		os.Exit(m.Run())
	}
}

func fakeApp() {
	if _, err := os.Stat("broken"); err == nil {
		os.Exit(3)
	}
	if _, err := os.Stat("slow"); err == nil {
		time.Sleep(time.Second)
	}
	if f, err := os.OpenFile(os.Getenv("FAKE_STARTS"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintln(f, os.Getenv("SOURCE_VERSION"))
		f.Close()
	}
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			if _, err := os.Stat("sick"); err == nil {
				w.WriteHeader(500)
				return
			}
			fmt.Fprint(w, "ok "+os.Getenv("SOURCE_VERSION"))
		case "/env":
			fmt.Fprint(w, strings.Join(os.Environ(), "\n"))
		case "/secret":
			secret, _ := os.ReadFile(os.Getenv("FAKE_SECRET"))
			w.Write(secret)
		case "/slow":
			time.Sleep(700 * time.Millisecond)
			fmt.Fprint(w, "slow")
		case "/stream":
			for i := range 3 {
				fmt.Fprintf(w, "data: %d\n\n", i)
				w.(http.Flusher).Flush()
				time.Sleep(300 * time.Millisecond)
			}
		case "/untyped":
			w.Header()["Content-Type"] = nil
			fmt.Fprint(w, "<html>")
		case "/socket":
			conn, rw, _ := w.(http.Hijacker).Hijack()
			fmt.Fprint(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			line, _ := rw.ReadString('\n')
			fmt.Fprint(conn, "echo "+line)
			conn.Close()
		case "/die":
			os.Exit(4)
		default:
			json.NewEncoder(w).Encode(map[string]any{"uri": r.RequestURI, "host": r.Host, "headers": r.Header})
		}
	})
	web := &http.Server{Addr: "127.0.0.1:" + os.Getenv("FAKE_PORT"), Handler: mux}
	term, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	go func() {
		if err := web.ListenAndServe(); err != http.ErrServerClosed {
			os.Exit(5)
		}
	}()
	<-term.Done()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	web.Shutdown(ctx)
}

const repository = "someone/app"

func sha(c string) string { return strings.Repeat(c, 40) }

type launched struct {
	*httptest.Server
	c      *config
	s      *supervisor
	h      *server
	key    *rsa.PrivateKey
	starts string
	end    func()
}

func launch(t *testing.T, change ...func(*config)) *launched {
	t.Helper()
	l := &launched{starts: filepath.Join(t.TempDir(), "starts")}
	l.key, _ = rsa.GenerateKey(rand.Reader, 2048)
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/keys" {
			json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
				{Key: l.key.Public(), KeyID: "1", Algorithm: "RS256", Use: "sig"}}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"issuer": issuer.URL, "jwks_uri": issuer.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"}})
	}))
	t.Cleanup(issuer.Close)

	listener, _ := net.Listen("tcp", "127.0.0.1:0")
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	exe, _ := os.Executable()
	c, err := readConfig(func(string) string { return "" }, []string{exe})
	if err != nil {
		t.Fatal(err)
	}
	c.childPort, c.bundled, c.data, c.require = port, t.TempDir(), t.TempDir(), "app"
	c.issuer, c.audience, c.repository, c.ref, c.restartRef = issuer.URL, "https://app.test", repository, "refs/tags/v*", "refs/heads/main"
	c.startTimeout, c.drainTimeout, c.stopTimeout = 3*time.Second, time.Second, 3*time.Second
	os.WriteFile(filepath.Join(c.bundled, "app"), nil, 0o644)
	for _, f := range change {
		f(c)
	}
	t.Setenv("FAKE", "app")
	t.Setenv("FAKE_PORT", fmt.Sprint(port))
	t.Setenv("FAKE_STARTS", l.starts)
	t.Setenv("SOURCE_VERSION", c.image)
	t.Setenv("LAUNCH_PRIVATE", "not for the app")

	life, cancel := context.WithCancel(context.Background())
	l.c, l.s = c, newSupervisor(c, life)
	l.s.retry = 100 * time.Millisecond
	l.h = newServer(c, l.s, true)
	l.Server = httptest.NewServer(l.h)
	if err := l.s.begin(); err != nil {
		t.Fatal(err)
	}
	l.end = sync.OnceFunc(func() { cancel(); l.s.end(); l.Close() })
	t.Cleanup(l.end)
	return l
}

type token struct{ sha, repository, ref, audience, issuer string }

func (l *launched) sign(tok token, key *rsa.PrivateKey) string {
	or := func(v, fallback string) string {
		if v == "" {
			return fallback
		}
		return v
	}
	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "1"}}, nil)
	raw, _ := jwt.Signed(signer).Claims(map[string]any{
		"iss": or(tok.issuer, l.c.issuer), "aud": or(tok.audience, l.c.audience), "sub": "job",
		"exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix(),
		"repository": or(tok.repository, repository), "ref": or(tok.ref, "refs/tags/v1"), "sha": or(tok.sha, sha("a")),
	}).Serialize()
	return raw
}

func (l *launched) post(t *testing.T, path, token string, body []byte) (int, string) {
	t.Helper()
	r, _ := http.NewRequest("POST", l.URL+path, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Prefer", "respond-async")
	return do(t, r)
}

func do(t *testing.T, r *http.Request) (int, string) {
	t.Helper()
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	text, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(text)
}

func (l *launched) status(t *testing.T, token string) (int, string) {
	t.Helper()
	r, _ := http.NewRequest("GET", l.URL+"/_launch/status", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return do(t, r)
}

func deployToken(t *testing.T, accepted string) string {
	t.Helper()
	var answer struct{ Token string }
	json.Unmarshal([]byte(accepted), &answer)
	if len(answer.Token) < 20 {
		t.Fatalf("no token in %s", accepted)
	}
	return answer.Token
}

// run posts and, when that is accepted, waits for the outcome: 200 if it went well and 500 if not.
func (l *launched) run(t *testing.T, path, token string, body []byte) (int, string) {
	t.Helper()
	status, text := l.post(t, path, token, body)
	if status != 202 {
		return status, text
	}
	return l.outcome(t, deployToken(t, text))
}

func (l *launched) outcome(t *testing.T, token string) (int, string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		status, text := l.status(t, token)
		want(t, "status of the status", status, 200)
		if strings.Contains(text, `"done":true`) {
			if strings.Contains(text, `"ok":true`) {
				return 200, text
			}
			return 500, text
		}
	}
	t.Fatal("the deploy does not end")
	return 0, ""
}

func (l *launched) upload(t *testing.T, sha string, files ...string) (int, string) {
	t.Helper()
	return l.run(t, "/_launch/release", l.sign(token{sha: sha}, l.key), pack(files...))
}

func (l *launched) get(t *testing.T, path string) string {
	t.Helper()
	response, err := http.Get(l.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	text, _ := io.ReadAll(response.Body)
	return string(text)
}

func (l *launched) startCount() int {
	text, _ := os.ReadFile(l.starts)
	return bytes.Count(text, []byte("\n"))
}

func archive(headers ...tar.Header) []byte {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for _, h := range headers {
		h.Mode = 0o755
		if h.Typeflag == tar.TypeReg {
			h.Size = 1
		}
		w.WriteHeader(&h)
		if h.Size > 0 {
			w.Write([]byte("x"))
		}
	}
	w.Close()
	z.Close()
	return b.Bytes()
}

func pack(files ...string) []byte {
	headers := []tar.Header{{Name: "./", Typeflag: tar.TypeDir}}
	for _, f := range files {
		headers = append(headers, tar.Header{Name: "./" + f, Typeflag: tar.TypeReg})
	}
	return archive(headers...)
}

func want(t *testing.T, what string, got, want any) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

func TestNoRequestFailsDuringSwapsAndFailuresAreRolledBack(t *testing.T) {
	l := launch(t)
	want(t, "at first", l.get(t, "/healthz"), "ok dev")

	stop := make(chan struct{})
	var clients sync.WaitGroup
	for range 8 {
		clients.Go(func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(5 * time.Millisecond):
				}
				response, err := http.Get(l.URL + "/healthz")
				if err != nil {
					t.Error(err)
					return
				}
				io.Copy(io.Discard, response.Body)
				response.Body.Close()
				if response.StatusCode != 200 {
					t.Errorf("status %d", response.StatusCode)
				}
			}
		})
	}

	for _, step := range []struct {
		sha    string
		files  []string
		status int
		runs   string
	}{
		{sha("a"), []string{"app", "deep/down/file"}, 200, sha("a")},
		{sha("b"), []string{"app", "broken"}, 500, sha("a")},
		{sha("c"), []string{"app", "sick"}, 500, sha("a")},
		{sha("d"), []string{"app"}, 200, sha("d")},
	} {
		status, body := l.upload(t, step.sha, step.files...)
		want(t, "status of "+body, status, step.status)
		want(t, "running", l.get(t, "/healthz"), "ok "+step.runs)
		if version := l.get(t, "/_launch/version"); !strings.Contains(version, step.runs) {
			t.Errorf("version is %s", version)
		}
	}
	close(stop)
	clients.Wait()

	// Only the current one is kept.
	found, _ := filepath.Glob(filepath.Join(l.c.data, "releases", "*"))
	want(t, "files", len(found), 2)
}

func TestTheAnswerDoesNotWaitForTheStart(t *testing.T) {
	l := launch(t)
	job := l.sign(token{}, l.key)
	began := time.Now()
	status, body := l.post(t, "/_launch/release", job, pack("app", "slow"))
	want(t, "status", status, 202)
	want(t, "answers before the start", time.Since(began) < 900*time.Millisecond, true)
	first := deployToken(t, body)
	status, body = l.status(t, first)
	want(t, "status while it starts", status, 200)
	want(t, "while it starts", strings.TrimSpace(body), `{"done":false}`)
	status, body = l.outcome(t, first)
	want(t, body, status, 200)
	want(t, "running", l.get(t, "/healthz"), "ok "+sha("a"))

	_, body = l.post(t, "/_launch/release", job, pack("app"))
	second := deployToken(t, body)
	want(t, "the same commit again has a token of its own", second != first, true)
	status, _ = l.outcome(t, second)
	want(t, "again", status, 200)
	want(t, "starts", l.startCount(), 2)
	for what, token := range map[string]string{"none": "", "another": strings.Repeat("A", 26), "the job's": job} {
		status, _ = l.status(t, token)
		want(t, "status with token: "+what, status, 404)
	}
}

func TestAnOlderActionIsRefused(t *testing.T) {
	l := launch(t)
	r, _ := http.NewRequest("POST", l.URL+"/_launch/release", bytes.NewReader(pack("app")))
	r.Header.Set("Authorization", "Bearer "+l.sign(token{}, l.key))
	status, _ := do(t, r)
	want(t, "status", status, 400)
	want(t, "starts", l.startCount(), 1)
}

func TestTheReasonIsKnownThoughNothingStartsAgain(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "down")
	t.Setenv("FLAG", flag)
	l := launch(t, func(c *config) {
		c.command = []string{"sh", "-c", `[ -e "$FLAG" ] && exit 7; exec "$0"`, c.command[0]}
	})
	os.WriteFile(flag, nil, 0o600)
	status, body := l.upload(t, sha("a"), "app")
	want(t, "status", status, 500)
	want(t, "says why in "+body, strings.Contains(body, "exit status 7"), true)
	want(t, "before it has given up", len(l.s.fatal), 0)
	select {
	case <-l.s.fatal:
	case <-time.After(5 * time.Second):
		t.Error("does not give up")
	}
}

func TestOnlyTheLatestDeploysAreRemembered(t *testing.T) {
	var d deploys
	for range keptDeploys + 5 {
		d.begin(httptest.NewRecorder(), func(report func(result)) { report(result{}) })
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	want(t, "tokens", len(d.tokens), keptDeploys)
	want(t, "results", len(d.results), keptDeploys)
}

func TestAnUploadThatCannotRunLeavesTheAppAlone(t *testing.T) {
	l := launch(t)
	good := pack("app")
	for what, body := range map[string][]byte{
		"no required file": pack("other"),
		"not an archive":   []byte("hello"),
		"truncated":        good[:len(good)-12],
		"parent directory": archive(tar.Header{Name: "app", Typeflag: tar.TypeReg}, tar.Header{Name: "../../out", Typeflag: tar.TypeReg}),
		"through a link": archive(tar.Header{Name: "app", Typeflag: tar.TypeReg},
			tar.Header{Name: "link", Linkname: l.c.data, Typeflag: tar.TypeSymlink}, tar.Header{Name: "link/out", Typeflag: tar.TypeReg}),
	} {
		status, _ := l.post(t, "/_launch/release", l.sign(token{}, l.key), body)
		want(t, what, status, 500)
	}
	want(t, "starts", l.startCount(), 1)
	if _, err := os.Stat(filepath.Join(l.c.data, "out")); err == nil {
		t.Error("the archive wrote outside its directory")
	}
	found, _ := filepath.Glob(filepath.Join(l.c.data, "releases", "*"))
	want(t, "files left", len(found), 0)
}

func TestTooLarge(t *testing.T) {
	l := launch(t, func(c *config) { c.maxBytes = 200 })
	status, _ := l.upload(t, sha("a"), strings.Split("app"+strings.Repeat(" f", 1), " ")...)
	want(t, "small", status, 200)
	big := []string{"app"}
	for i := range 201 {
		big = append(big, fmt.Sprint(i))
	}
	status, _ = l.upload(t, sha("b"), big...)
	want(t, "large", status, 500)
}

func TestAFullVolumeKeepsRoomForTheApp(t *testing.T) {
	l := launch(t)
	l.c.minFree = 1 << 60
	status, body := l.upload(t, sha("a"), "app")
	want(t, "status", status, 500)
	if !strings.Contains(body, "the volume is too full") {
		t.Error(body)
	}
	want(t, "starts", l.startCount(), 1)
	found, _ := filepath.Glob(filepath.Join(l.c.data, "releases", "*"))
	want(t, "files left", len(found), 0)

	if v := l.get(t, "/_launch/version"); !strings.Contains(v, `"room":true`) {
		t.Error(v)
	}
	l.h.need = 1 << 60
	if v := l.get(t, "/_launch/version"); !strings.Contains(v, `"room":false`) {
		t.Error(v)
	}
}

func TestTheWholeUploadIsReadBeforeTheAnswer(t *testing.T) {
	l := launch(t)
	l.c.minFree = 1 << 60
	body := &counted{Reader: io.MultiReader(bytes.NewReader(pack("app")), io.LimitReader(rand.Reader, 20_000_000))}
	r, _ := http.NewRequest("POST", l.URL+"/_launch/release", body)
	r.Header.Set("Authorization", "Bearer "+l.sign(token{}, l.key))
	r.Header.Set("Prefer", "respond-async")
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	want(t, "status", response.StatusCode, 500)
	want(t, "read", body.n.Load() > 20_000_000, true)
}

type counted struct {
	io.Reader
	n atomic.Int64
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func TestAReleaseThatCouldNotBeRecordedIsRecordedLater(t *testing.T) {
	l := launch(t)
	l.upload(t, sha("a"), "app")
	inTheWay := l.s.releases.marker() + ".tmp"
	os.MkdirAll(filepath.Join(inTheWay, "x"), 0o755)
	for range 2 { // It runs after the first, but asking again is no success either.
		status, body := l.upload(t, sha("b"), "app")
		want(t, body, status, 500)
		want(t, "running", l.get(t, "/healthz"), "ok "+sha("b"))
		want(t, "recorded", l.s.releases.recorded(), sha("a"))
	}
	os.RemoveAll(inTheWay)
	status, _ := l.upload(t, sha("b"), "app")
	want(t, "status", status, 200)
	want(t, "recorded", l.s.releases.recorded(), sha("b"))
	want(t, "starts", l.startCount(), 3)
}

func TestUploadsAndRestartsWaitForTheFirstStart(t *testing.T) {
	l := launch(t)
	l.upload(t, sha("a"), "app")
	l.end()
	life, cancel := context.WithCancel(context.Background())
	s := newSupervisor(l.c, life)
	defer func() { cancel(); s.end() }()
	results := make(chan result, 2)
	report := func(r result) { results <- r }
	go func() {
		if swap, _ := s.receive(sha("b"), bytes.NewReader(pack("app", "broken"))); swap != nil {
			swap(report)
		}
	}()
	go s.restart(report)
	time.Sleep(200 * time.Millisecond)
	want(t, "finished early", len(results), 0)
	if _, err := os.Stat(s.releases.path(sha("b")) + ".tmp"); err == nil {
		t.Error("unpacked before the start")
	}
	if err := s.begin(); err != nil {
		t.Fatal(err)
	}
	for range 2 { // The restart succeeds, and the broken release gives way to the one that ran before.
		want(t, "release", (<-results).Release, sha("a"))
	}
	want(t, "running", s.running(), sha("a"))
}

func TestUploadsDoNotWaitForAStartThatNeverComes(t *testing.T) {
	life, cancel := context.WithCancel(context.Background())
	s := newSupervisor(&config{}, life)
	cancel()
	swap, _ := s.receive(sha("a"), nil)
	want(t, "deploy", swap == nil, true)
	s.restart(func(r result) { want(t, "restart", r.OK, false) })
}

func TestRoomBeforeTheFirstUpload(t *testing.T) {
	l := launch(t, func(c *config) { c.data = filepath.Join(c.data, "not", "yet"); c.minFree = 1 })
	if v := l.get(t, "/_launch/version"); !strings.Contains(v, `"room":true`) {
		t.Error(v)
	}
	status, body := l.upload(t, sha("a"), "app")
	want(t, body, status, 200)
}

func TestSizeCountsBlocksAndFollowsTheFirstLink(t *testing.T) {
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "sub", "small"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "larger"), make([]byte, 4097), 0o644)
	os.WriteFile(filepath.Join(dir, "empty"), nil, 0o644)
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(dir, link)
	want(t, "directory", size(dir, 4096), int64(5*4096))
	want(t, "link to it", size(link, 4096), int64(5*4096))
}

func TestFootprint(t *testing.T) {
	want(t, "empty", footprint("a", 0, 4096), int64(4096))
	want(t, "one byte", footprint("a", 1, 4096), int64(2*4096))
	want(t, "a full block", footprint("a", 4096, 4096), int64(2*4096))
	want(t, "in directories", footprint("a/b/c", 4097, 4096), int64(5*4096))
}

func TestInterruptedUploadsAreRemoved(t *testing.T) {
	l := launch(t)
	left := filepath.Join(l.c.data, "releases", sha("c")+".tmp")
	os.MkdirAll(left, 0o755)
	l.upload(t, sha("a"), "other") // Refused, but it cleans up first.
	if _, err := os.Stat(left); err == nil {
		t.Error("left before an upload")
	}
	l.upload(t, sha("a"), "app")
	os.MkdirAll(left, 0o755)
	l.end()
	again := launch(t, func(c *config) { c.data = l.c.data })
	want(t, "running", again.get(t, "/healthz"), "ok "+sha("a"))
	if _, err := os.Stat(left); err == nil {
		t.Error("left at start-up")
	}
}

func TestLinksAndModesAreKept(t *testing.T) {
	dir := t.TempDir()
	body := archive(tar.Header{Name: "a/run", Typeflag: tar.TypeReg}, tar.Header{Name: "b", Linkname: "a", Typeflag: tar.TypeSymlink})
	if err := untar(dir, bytes.NewReader(body), 100, 0); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "b/run"))
	if err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Error(info, err)
	}
}

func TestTokens(t *testing.T) {
	l := launch(t)
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	for what, c := range map[string]struct {
		path   string
		raw    string
		status int
	}{
		"repository":           {"release", l.sign(token{repository: "someone/else"}, l.key), 403},
		"branch":               {"release", l.sign(token{ref: "refs/heads/main"}, l.key), 403},
		"pull request":         {"release", l.sign(token{ref: "refs/pull/1/head"}, l.key), 403},
		"audience":             {"release", l.sign(token{audience: "https://other.test"}, l.key), 401},
		"issuer":               {"release", l.sign(token{issuer: "https://other.test"}, l.key), 401},
		"signature":            {"release", l.sign(token{}, other), 401},
		"none":                 {"release", "", 401},
		"commit":               {"release", l.sign(token{sha: "../../etc"}, l.key), 400},
		"restart, wrong ref":   {"restart", l.sign(token{}, l.key), 403},
		"restart, wrong key":   {"restart", l.sign(token{ref: "refs/heads/main"}, other), 401},
		"restart, main branch": {"restart", l.sign(token{ref: "refs/heads/main"}, l.key), 200},
	} {
		status, _ := l.run(t, "/_launch/"+c.path, c.raw, nil)
		want(t, what, status, c.status)
	}
	want(t, "starts", l.startCount(), 2)
	response, _ := http.Get(l.URL + "/_launch/release")
	want(t, "GET", response.StatusCode, 405)
	l.c.repository = ""
	status, _ := l.upload(t, sha("a"), "app")
	want(t, "not configured", status, 403)
}

func TestRefs(t *testing.T) {
	for _, c := range []struct {
		allowed, ref string
		ok           bool
	}{
		{"refs/tags/v*", "refs/tags/v1.2.0", true}, {"refs/tags/v*", "refs/heads/main", false},
		{"refs/heads/*", "refs/heads/a", true}, {"refs/heads/main", "refs/heads/main", true},
		{"refs/heads/main", "refs/heads/main-2", false}, {"*", "refs/heads/main", false}, {"refs/heads/main", "", false},
	} {
		want(t, c.allowed+" "+c.ref, refMatches(c.allowed, c.ref), c.ok)
	}
}

func TestWithoutVolumeNothingIsReplaced(t *testing.T) {
	l := launch(t)
	l.h.volume = false
	status, _ := l.upload(t, sha("a"), "app")
	want(t, "upload", status, 409)
	status, _ = l.post(t, "/_launch/restart", l.sign(token{ref: "refs/heads/main"}, l.key), nil)
	want(t, "restart", status, 409)
	want(t, "app", l.get(t, "/healthz"), "ok dev")
	if v := l.get(t, "/_launch/version"); !strings.Contains(v, `"volume":false`) {
		t.Error(v)
	}
}

func TestMounted(t *testing.T) {
	info := `1 0 0:1 / / rw - overlay overlay rw
2 1 8:1 /x /data rw - ext4 /dev/sda1 rw
3 1 8:1 /y /with\040space rw - ext4 /dev/sda1 rw`
	for dir, ok := range map[string]bool{"/data": true, "/data/": true, "/data/sub": true, "/database": false,
		"/other": false, "/": false, "/with space": true} {
		want(t, dir, mounted(strings.NewReader(info), dir), ok)
	}
}

func TestRestartReadsSecretsAnewAndAFailingCheckKeepsTheApp(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("one"), 0o600)
	t.Setenv("FAKE_SECRET", secret)
	// As nordray-vault does: read the secret, put it in the environment and exec the app.
	l := launch(t, func(c *config) {
		c.command = []string{"sh", "-c", `S=$(cat "$FAKE_SECRET") && export S && exec "$0"`, c.command[0]}
		c.check = []string{"sh", "-c", `cat "$FAKE_SECRET" > /dev/null`}
	})
	restart := func() int {
		status, _ := l.run(t, "/_launch/restart", l.sign(token{ref: "refs/heads/main"}, l.key), nil)
		return status
	}
	has := func(value string) {
		t.Helper()
		if !strings.Contains("\n"+l.get(t, "/env")+"\n", "\nS="+value+"\n") {
			t.Errorf("the app does not have secret %s", value)
		}
	}
	has("one")
	os.WriteFile(secret, []byte("two"), 0o600)
	want(t, "restart", restart(), 200)
	has("two")
	os.Remove(secret)
	want(t, "restart without secrets", restart(), 500)
	status, _ := l.upload(t, sha("a"), "app")
	want(t, "upload without secrets", status, 500)
	has("two")
	want(t, "starts", l.startCount(), 2)
	if strings.Contains(l.get(t, "/env"), "LAUNCH_") {
		t.Error("the app sees LAUNCH_ variables")
	}
}

func TestATemporaryFailureIsRetried(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "down")
	t.Setenv("FLAG", flag)
	l := launch(t, func(c *config) {
		// Fails twice for each time the flag is set.
		c.command = []string{"sh", "-c", `if [ -s "$FLAG" ]; then sed -i.bak 1d "$FLAG"; exit 1; fi; exec "$0"`, c.command[0]}
	})
	os.WriteFile(flag, []byte("1\n2\n3\n"), 0o600)
	status, _ := l.upload(t, sha("a"), "app")
	want(t, "status", status, 500)
	want(t, "app", l.get(t, "/healthz"), "ok dev")
	if len(l.s.fatal) > 0 {
		t.Error("gave up")
	}
}

func TestTheReleaseSurvivesARestartUnlessTheImageIsNew(t *testing.T) {
	l := launch(t)
	status, _ := l.upload(t, sha("a"), "app")
	want(t, "status", status, 200)
	l.end()
	again := func(image string) *launched {
		return launch(t, func(c *config) { c.data, c.image = l.c.data, image })
	}
	second := again("dev")
	want(t, "same image", second.get(t, "/healthz"), "ok "+sha("a"))
	second.end()
	third := again("new")
	want(t, "new image", third.get(t, "/healthz"), "ok new")
	third.end()
	want(t, "the first image again", again("dev").get(t, "/healthz"), "ok dev")
}

func TestABrokenStoredReleaseFallsBackToTheImage(t *testing.T) {
	data := t.TempDir()
	dir := filepath.Join(data, "releases", sha("a"))
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "app"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, "broken"), nil, 0o644)
	os.WriteFile(filepath.Join(data, "releases", "current"), []byte(sha("a")+"\ndev"), 0o644)
	os.MkdirAll(filepath.Join(data, "releases", "of-the-app"), 0o755)
	l := launch(t, func(c *config) { c.data = data })
	want(t, "app", l.get(t, "/healthz"), "ok dev")
	l.upload(t, sha("b"), "app")
	if _, err := os.Stat(filepath.Join(data, "releases", "of-the-app")); err != nil {
		t.Error("removed a directory that is not ours")
	}
}

func TestAnAppThatDiesEndsTheContainer(t *testing.T) {
	l := launch(t)
	response, err := http.Get(l.URL + "/die")
	if err == nil {
		want(t, "status", response.StatusCode, 502)
	}
	select {
	case <-l.s.fatal:
	case <-time.After(2 * time.Second):
		t.Error("nothing happened")
	}
}

func TestTheAppSeesTheRequestAsItCame(t *testing.T) {
	l := launch(t)
	conn, _ := net.Dial("tcp", l.Listener.Addr().String())
	defer conn.Close()
	uri := "//x/%2F/../a?q=1;2&bad=%zz&"
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: visitor.test\r\nX-Real-Ip: 192.0.2.1\r\nX-Forwarded-For: 192.0.2.2\r\n"+
		"X-Forwarded-Proto: https\r\nX-Forwarded-Host: h.test\r\nForwarded: for=192.0.2.3\r\nConnection: close\r\n\r\n", uri)
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	var seen struct {
		URI, Host string
		Headers   http.Header
	}
	json.NewDecoder(response.Body).Decode(&seen)
	want(t, "uri", seen.URI, uri)
	want(t, "host", seen.Host, "visitor.test")
	for name, value := range map[string]string{"X-Real-Ip": "192.0.2.1", "X-Forwarded-For": "192.0.2.2",
		"X-Forwarded-Proto": "https", "X-Forwarded-Host": "h.test", "Forwarded": "for=192.0.2.3"} {
		want(t, name, strings.Join(seen.Headers[name], "|"), value)
	}
	for _, name := range []string{"User-Agent", "Accept-Encoding"} {
		if _, ok := seen.Headers[name]; ok {
			t.Errorf("%s was added", name)
		}
	}
	untyped, _ := http.Get(l.URL + "/untyped")
	if v, ok := untyped.Header["Content-Type"]; ok {
		t.Errorf("Content-Type %v was added", v)
	}
}

func TestStreamsAndSockets(t *testing.T) {
	l := launch(t)
	started := time.Now()
	response, err := http.Get(l.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(response.Body).ReadString('\n')
	want(t, "event", line, "data: 0\n")
	if time.Since(started) > 250*time.Millisecond {
		t.Error("the stream was held back")
	}
	response.Body.Close()

	conn, _ := net.Dial("tcp", l.Listener.Addr().String())
	defer conn.Close()
	fmt.Fprint(conn, "GET /socket HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	reader := bufio.NewReader(conn)
	upgraded, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	want(t, "status", upgraded.StatusCode, 101)
	fmt.Fprint(conn, "hello\n")
	line, _ = reader.ReadString('\n')
	want(t, "socket", line, "echo hello\n")
}

// A shell ends at SIGTERM without waiting for the app that it started.
func TestStopWaitsForTheChildrenOfAWrapper(t *testing.T) {
	for _, test := range []struct {
		name, wrapper, onTerm string
		timeout               time.Duration
		finishes              bool
	}{
		{"finishes", `sh -c "$APP"; exit $?`, "sleep 0.5; echo finished >> log; exit", 5 * time.Second, true},
		{"finishes after its wrapper", `sh -c "$APP" & exit`, "sleep 0.5; echo finished >> log; exit", 5 * time.Second, true},
		{"is killed", `sh -c "$APP"; exit $?`, "", 300 * time.Millisecond, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			app := `trap "` + test.onTerm + `" TERM; echo started > log; while :; do sleep 0.05; done`
			p, err := startProcess([]string{"sh", "-c", test.wrapper}, dir, append(os.Environ(), "APP="+app))
			if err != nil {
				t.Fatal(err)
			}
			log := func() string { text, _ := os.ReadFile(filepath.Join(dir, "log")); return string(text) }
			for deadline := time.Now().Add(5 * time.Second); log() == "" && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
			}
			want(t, "started", strings.Contains(log(), "started"), true)
			if strings.Contains(test.wrapper, "& exit") {
				<-p.done
			}
			p.stop(test.timeout)
			if err := syscall.Kill(-p.cmd.Process.Pid, 0); err == nil {
				t.Error("something of the app is left")
			}
			want(t, "finished", strings.Contains(log(), "finished"), test.finishes)
		})
	}
}

func TestARunningRequestIsFinishedBeforeTheSwap(t *testing.T) {
	l := launch(t)
	answer := make(chan string)
	go func() { answer <- l.get(t, "/slow") }()
	time.Sleep(100 * time.Millisecond)
	status, _ := l.upload(t, sha("a"), "app")
	want(t, "upload", status, 200)
	want(t, "slow request", <-answer, "slow")
}

func TestConfig(t *testing.T) {
	read := func(env map[string]string) error {
		_, err := readConfig(func(n string) string { return env[n] }, []string{"app"})
		return err
	}
	if err := read(nil); err != nil {
		t.Error(err)
	}
	for name, value := range map[string]string{"LAUNCH_PORT": "x", "LAUNCH_CHILD_PORT": "8080", "LAUNCH_STOP_TIMEOUT": "10",
		"LAUNCH_HEALTH_PATH": "healthz", "LAUNCH_DATA": "data", "LAUNCH_REQUIRE": "../x", "LAUNCH_MAX_BYTES": "-1"} {
		if read(map[string]string{name: value}) == nil {
			t.Errorf("%s=%s was accepted", name, value)
		}
	}
}
