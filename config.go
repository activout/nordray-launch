package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type config struct {
	port, childPort int
	healthPath      string

	bundled string // The release in the image.
	data    string // The volume; releases are kept in data/releases.
	require string // A file every release must contain.

	hash  string // Of everything in the image but the app: a change needs a new image.
	image string // The commit the image was built from.

	issuer, audience, repository, ref, restartRef string

	startTimeout, drainTimeout, stopTimeout time.Duration
	maxBytes                                int64
	minFree                                 int64 // Left on the volume for the app while a release is unpacked.

	check   []string // Must succeed before the running app is stopped.
	command []string // Starts the app, in the release's directory.
}

func readConfig(getenv func(string) string, command []string) (*config, error) {
	var firstErr error
	text := func(name, fallback string) string {
		if v := getenv("LAUNCH_" + name); v != "" {
			return v
		}
		return fallback
	}
	number := func(name string, fallback int64) int64 {
		v := getenv("LAUNCH_" + name)
		if v == "" {
			return fallback
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if (err != nil || n <= 0) && firstErr == nil {
			firstErr = fmt.Errorf("LAUNCH_%s must be a positive number", name)
		}
		return n
	}
	duration := func(name string, fallback time.Duration) time.Duration {
		v := getenv("LAUNCH_" + name)
		if v == "" {
			return fallback
		}
		d, err := time.ParseDuration(v)
		if (err != nil || d <= 0) && firstErr == nil {
			firstErr = fmt.Errorf("LAUNCH_%s must be a duration such as 30s", name)
		}
		return d
	}

	image := getenv("SOURCE_VERSION")
	if image == "" {
		image = "dev"
	}
	c := &config{
		port:         int(number("PORT", 8080)),
		childPort:    int(number("CHILD_PORT", 8081)),
		healthPath:   text("HEALTH_PATH", "/healthz"),
		bundled:      text("BUNDLED", "/app/release"),
		data:         text("DATA", "/data"),
		require:      text("REQUIRE", ""),
		hash:         text("HASH", "dev"),
		image:        text("IMAGE", image),
		issuer:       text("ISSUER", ""),
		audience:     strings.TrimRight(text("AUDIENCE", ""), "/"),
		repository:   text("REPOSITORY", ""),
		ref:          text("REF", ""),
		startTimeout: duration("START_TIMEOUT", 60*time.Second),
		drainTimeout: duration("DRAIN_TIMEOUT", 3*time.Second),
		stopTimeout:  duration("STOP_TIMEOUT", 15*time.Second),
		maxBytes:     number("MAX_BYTES", 300_000_000),
		minFree:      number("MIN_FREE", 100_000_000),
		check:        strings.Fields(text("CHECK", "")),
		command:      command,
	}
	c.restartRef = text("RESTART_REF", c.ref)
	if firstErr != nil {
		return nil, firstErr
	}
	if len(command) == 0 {
		return nil, fmt.Errorf("no command: use nordray-launch -- <command> [arguments]")
	}
	if c.port == c.childPort {
		return nil, fmt.Errorf("LAUNCH_PORT and LAUNCH_CHILD_PORT must differ")
	}
	if !strings.HasPrefix(c.healthPath, "/") {
		return nil, fmt.Errorf("LAUNCH_HEALTH_PATH must start with /")
	}
	if u, err := url.Parse(c.issuer); c.issuer != "" && (err != nil || !isSecure(u) || strings.ContainsAny(c.issuer, "?#")) {
		return nil, fmt.Errorf("LAUNCH_ISSUER must be an https URL without a query or fragment")
	}
	if !filepath.IsAbs(c.bundled) || !filepath.IsAbs(c.data) {
		return nil, fmt.Errorf("LAUNCH_BUNDLED and LAUNCH_DATA must be absolute paths")
	}
	if c.require != "" && !filepath.IsLocal(c.require) {
		return nil, fmt.Errorf("LAUNCH_REQUIRE must be a path inside the release")
	}
	return c, nil
}

// childEnv is the app's environment: this process's without its own settings.
func childEnv(release string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "LAUNCH_") || (release != "" && name == "SOURCE_VERSION") {
			continue
		}
		env = append(env, kv)
	}
	if release != "" {
		env = append(env, "SOURCE_VERSION="+release)
	}
	return env
}
