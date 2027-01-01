package main

import (
	"crypto/rand"
	"net/http"
	"strings"
	"sync"
)

const keptDeploys = 20

// deploys are the swaps that CI has started and asks about, each by a token that only the one who started it has. They are
// kept in memory alone: after a restart of the container the answer is that the token is unknown, and CI runs the job again.
type deploys struct {
	mu      sync.Mutex
	tokens  []string // The oldest first.
	results map[string]*result
}

// begin runs work in the background and answers at once: a proxy would not wait for a slow start.
func (d *deploys) begin(w http.ResponseWriter, work func(report func(result))) {
	token := rand.Text()
	d.mu.Lock()
	if d.results == nil {
		d.results = map[string]*result{}
	}
	d.tokens, d.results[token] = append(d.tokens, token), nil
	if len(d.tokens) > keptDeploys {
		delete(d.results, d.tokens[0])
		d.tokens = d.tokens[1:]
	}
	d.mu.Unlock()
	go work(func(r result) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if _, ok := d.results[token]; ok {
			d.results[token] = &r
		}
	})
	reply(w, http.StatusAccepted, map[string]string{"token": token})
}

// status answers how the deploy went whose token is in the Authorization header.
func (d *deploys) status(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	outcome, ok := d.results[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	d.mu.Unlock()
	switch {
	case !ok:
		reply(w, http.StatusNotFound, map[string]string{"error": "unknown deploy"})
	case outcome == nil:
		reply(w, http.StatusOK, map[string]bool{"done": false})
	default:
		reply(w, http.StatusOK, struct {
			Done bool `json:"done"`
			result
		}{true, *outcome})
	}
}
