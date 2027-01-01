package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"time"
)

type server struct {
	c       *config
	s       *supervisor
	auth    *gatekeeper
	volume  bool
	need    int64 // Free space for a release like the one in the image.
	proxy   http.Handler
	deploys deploys
}

func newServer(c *config, s *supervisor, volume bool) *server {
	transport := &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 256} // And no proxy.
	s.stopped = transport.CloseIdleConnections
	auth := &gatekeeper{c: c, transport: issuerTransport{keep: 10 * time.Second}}
	_, block, err := space(c.data)
	if err != nil {
		block = 4096
	}
	return &server{c: c, s: s, auth: auth, volume: volume, need: size(c.bundled, block) + c.minFree, proxy: &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host = "http", fmt.Sprintf("127.0.0.1:%d", c.childPort)
			// The app sees the request as it came: ReverseProxy drops these headers and cleans the query.
			r.Out.Host = r.In.Host
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if values, ok := r.In.Header[name]; ok {
					r.Out.Header[name] = values
				}
			}
		},
		// Never the URL: it may hold secrets, such as OAuth codes.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				log.Printf("forwarding failed: %v", err)
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}}
}

// ServeHTTP compares whole paths. http.ServeMux would redirect some of the app's, such as those with a double slash.
func (h *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/_launch/version":
		reply(w, http.StatusOK, map[string]any{"hash": h.c.hash, "release": name(h.s.running()), "volume": h.volume,
			"room": h.room()})
	case "/_launch/release":
		if who := h.allow(w, r, h.c.ref); who != nil {
			if !isCommit(who.SHA) {
				http.Error(w, "the token names no commit", http.StatusBadRequest)
				return
			}
			body := http.MaxBytesReader(w, r.Body, h.c.maxBytes)
			swap, refused := h.s.receive(who.SHA, body)
			// A proxy may answer 502 instead of passing on a reply that comes before it has sent the whole upload.
			io.Copy(io.Discard, body)
			if swap == nil {
				reply(w, http.StatusInternalServerError, refused)
				return
			}
			h.deploys.begin(w, swap)
		}
	case "/_launch/restart":
		if h.allow(w, r, h.c.restartRef) != nil {
			h.deploys.begin(w, h.s.restart)
		}
	case "/_launch/status":
		h.deploys.status(w, r)
	default:
		if h.s.gate.enter(r.Context()) != nil {
			return
		}
		defer h.s.gate.leave()
		w.Header()["Content-Type"] = nil // Otherwise net/http guesses one when the app sends none.
		h.proxy.ServeHTTP(w, r)
	}
}

// room tells whether a release is likely to fit on the volume. If not, CI deploys an image, which frees the space that
// uploads take.
func (h *server) room() bool {
	free, _, err := space(h.c.data)
	return err == nil && free >= h.need
}

func (h *server) allow(w http.ResponseWriter, r *http.Request, ref string) *claims {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return nil
	}
	if r.Header.Get("Prefer") != "respond-async" {
		// The action of v0.1.0 would take the early answer for a successful deploy.
		http.Error(w, "use the action of the same version as the launcher (Prefer: respond-async is missing)", http.StatusBadRequest)
		return nil
	}
	who, err := h.auth.verify(r.Context(), r.Header.Get("Authorization"), ref)
	switch {
	case errors.Is(err, errForbidden):
		http.Error(w, err.Error(), http.StatusForbidden)
		return nil
	case err != nil:
		log.Printf("token refused: %v", err)
		http.Error(w, "the token is not valid here", http.StatusUnauthorized)
		return nil
	case !h.volume:
		// Without one there may be several pods, of which this reaches a single one.
		http.Error(w, "no volume is mounted at LAUNCH_DATA: deploy an image", http.StatusConflict)
		return nil
	}
	return who
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
