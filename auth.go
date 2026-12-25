package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

type claims struct {
	Repository string `json:"repository"`
	Ref        string `json:"ref"`
	SHA        string `json:"sha"`
}

// gatekeeper checks the OIDC token of a CI job.
type gatekeeper struct {
	c         *config
	transport issuerTransport
	mu        sync.Mutex
	verifier  *oidc.IDTokenVerifier
}

var errForbidden = errors.New("this repository or ref may not do this")

// verify returns the token's claims if it is valid and names the right repository and ref.
func (g *gatekeeper) verify(ctx context.Context, header, ref string) (*claims, error) {
	c := g.c
	if c.issuer == "" || c.audience == "" || c.repository == "" || ref == "" {
		return nil, errForbidden
	}
	raw, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		return nil, errors.New("no bearer token")
	}
	verifier, err := g.get()
	if err != nil {
		return nil, err
	}
	token, err := verifier.Verify(ctx, raw)
	if err != nil {
		return nil, err
	}
	var who claims
	if err := token.Claims(&who); err != nil {
		return nil, err
	}
	if who.Repository != c.repository || !refMatches(ref, who.Ref) {
		return nil, errForbidden
	}
	return &who, nil
}

// get asks the issuer for its keys at the first upload rather than at start-up, so that the app starts without it.
func (g *gatekeeper) get() (*oidc.IDTokenVerifier, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.verifier == nil {
		ctx := oidc.ClientContext(context.Background(), &http.Client{
			Timeout: 10 * time.Second, Transport: &g.transport,
		})
		provider, err := oidc.NewProvider(ctx, g.c.issuer)
		if err != nil {
			return nil, err
		}
		g.verifier = provider.Verifier(&oidc.Config{ClientID: g.c.audience})
	}
	return g.verifier, nil
}

func refMatches(allowed, ref string) bool {
	if prefix, ok := strings.CutSuffix(allowed, "*"); ok {
		return prefix != "" && strings.HasPrefix(ref, prefix)
	}
	return ref == allowed
}
