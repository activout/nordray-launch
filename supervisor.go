package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"
)

const notRecorded = "the release runs, but a restart of the pod will not use it"

type result struct {
	OK      bool   `json:"ok"`
	Release string `json:"release"`
	StopMs  int64  `json:"stopMs"`
	StartMs int64  `json:"startMs"`
	Error   string `json:"error,omitempty"`
}

// supervisor runs one app process at a time and holds requests while it is being replaced.
type supervisor struct {
	c        *config
	releases releases
	gate     *gate
	health   *http.Client
	stopped  func() // Called when the app has stopped, to drop connections to it.

	begun  chan struct{}   // Closed when the app has started for the first time.
	life   context.Context // Ends when this process is to stop.
	fatal  chan error      // The app is gone and cannot be brought back.
	retry  time.Duration   // Between attempts to bring an app back.
	upload sync.Mutex      // Held for a whole deploy. Taken before change.
	change sync.Mutex      // Held while the app is started, replaced or stopped, but not while an upload is received.
	app    *process

	mu      sync.Mutex
	release string // The uploaded release that runs; empty for the one in the image.
}

func newSupervisor(c *config, life context.Context) *supervisor {
	return &supervisor{
		c: c, releases: releases{c}, gate: newGate(), begun: make(chan struct{}), life: life, stopped: func() {},
		fatal: make(chan error, 1), retry: 5 * time.Second,
		health: &http.Client{
			Timeout:       2 * time.Second,
			Transport:     &http.Transport{DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (s *supervisor) running() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.release
}

func (s *supervisor) setRunning(release string) {
	s.mu.Lock()
	s.release = release
	s.mu.Unlock()
}

func name(release string) string {
	if release == "" {
		return "bundled"
	}
	return release
}

// begin starts the app for the first time: the last upload, or else the release in the image.
func (s *supervisor) begin() error {
	s.change.Lock()
	defer s.change.Unlock()
	release := s.releases.current()
	err := s.start(release)
	if err != nil && release != "" && s.life.Err() == nil {
		// Once more, since what failed may have been temporary and the release in the image is older.
		log.Printf("release %s does not start, trying again: %v", release, err)
		if err = s.start(release); err != nil && s.life.Err() == nil {
			log.Printf("release %s does not start, using the one in the image: %v", release, err)
			release = ""
			err = s.start(release)
		}
	}
	if err != nil {
		return err
	}
	s.setRunning(release)
	log.Printf("running release %s", name(release))
	close(s.begun)
	s.gate.open()
	return nil
}

// awaitBegin waits for begin, which cleans the volume and settles which release runs.
func (s *supervisor) awaitBegin() error {
	select {
	case <-s.begun:
		return nil
	case <-s.life.Done():
		return errors.New("shutting down")
	}
}

// receive unpacks an upload and returns what replaces the running app with it, which must then be called. An upload that
// cannot be used gives nil and the reason.
func (s *supervisor) receive(release string, body io.Reader) (swap func(report func(result)), refused result) {
	if err := s.awaitBegin(); err != nil {
		return nil, s.refuse("not started", err)
	}
	s.upload.Lock()
	defer func() {
		if swap == nil {
			s.upload.Unlock()
		}
	}()
	previous := s.running()                           // Only a deploy changes it.
	s.releases.prune(previous, s.releases.recorded()) // What an interrupted upload left takes space.
	if previous != "" && s.releases.recorded() != previous {
		// The volume was full when it was uploaded.
		if err := s.releases.keep(previous); err != nil {
			return nil, s.refuse(notRecorded, err)
		}
	}
	if release != previous {
		if err := s.releases.extract(release, body); err != nil {
			return nil, s.refuse("unpacking failed", err)
		}
	}
	return func(report func(result)) {
		defer s.upload.Unlock()
		if release == previous {
			report(result{OK: true, Release: release})
			return
		}
		s.swap(release, previous, report)
	}, result{}
}

// swap replaces the running app with an unpacked release. If it does not start, the previous one is put back.
func (s *supervisor) swap(release, previous string, report func(result)) {
	s.change.Lock()
	defer s.change.Unlock()
	if err := s.check(); err != nil {
		s.releases.remove(release)
		report(s.refuse("LAUNCH_CHECK failed", err))
		return
	}
	r := s.replace(release)
	if r.OK {
		if err := s.releases.keep(release); err != nil {
			log.Printf("release %s runs but could not be recorded: %v", release, err)
			r.OK, r.Error = false, notRecorded+": "+err.Error()
		}
		s.gate.open()
		report(r)
		return
	}
	report(r) // Before the previous one is back: if that fails too, the container ends and the reason with it.
	s.bringBack(previous)
	s.releases.remove(release)
}

// restart starts the running release again, so that it reads its configuration and secrets anew.
func (s *supervisor) restart(report func(result)) {
	if err := s.awaitBegin(); err != nil {
		report(s.refuse("not started", err))
		return
	}
	s.change.Lock()
	defer s.change.Unlock()
	if err := s.check(); err != nil {
		report(s.refuse("LAUNCH_CHECK failed", err))
		return
	}
	r := s.replace(s.running())
	if r.OK {
		s.gate.open()
	}
	report(r)
	if !r.OK {
		s.bringBack(s.running())
	}
}

func (s *supervisor) refuse(what string, err error) result {
	log.Printf("%s, the app keeps running: %v", what, err)
	return result{Release: name(s.running()), Error: what + ": " + err.Error()}
}

func (s *supervisor) check() error {
	if len(s.c.check) == 0 {
		return nil
	}
	return run(s.c.check, s.c.bundled, childEnv(""), s.c.startTimeout)
}

// replace stops the app and starts a release. Requests are held from here until the gate is opened again.
func (s *supervisor) replace(release string) result {
	s.gate.close()
	clock := time.Now()
	s.gate.drain(s.c.drainTimeout)
	s.stop()
	r := result{Release: name(release), StopMs: time.Since(clock).Milliseconds()}
	clock = time.Now()
	err := s.start(release)
	r.StartMs = time.Since(clock).Milliseconds()
	if err != nil {
		log.Printf("release %s: stopped the old app in %d ms, does not start: %v", name(release), r.StopMs, err)
		r.Release, r.Error = name(s.running()), err.Error()
		return r
	}
	log.Printf("release %s: stopped the old app in %d ms, started in %d ms", name(release), r.StopMs, r.StartMs)
	s.setRunning(release)
	r.OK = true
	return r
}

// bringBack starts the release that ran before. What stops it may be temporary, such as a store of secrets that does not
// answer, so it tries a few times before it gives up and lets the platform restart the pod.
func (s *supervisor) bringBack(release string) {
	var err error
	for attempt := range 4 {
		if attempt > 0 {
			select {
			case <-time.After(s.retry):
			case <-s.life.Done():
				return
			}
		}
		if err = s.start(release); err == nil {
			log.Printf("release %s runs again", name(release))
			s.gate.open()
			return
		}
		log.Printf("release %s does not start again: %v", name(release), err)
	}
	s.fail(err)
}

func (s *supervisor) fail(err error) {
	select {
	case s.fatal <- err:
	default:
	}
}

// start starts a release and waits until it is healthy. If it is not, nothing of it is left running.
func (s *supervisor) start(release string) error {
	app, err := startProcess(s.c.command, s.releases.path(release), childEnv(release))
	if err != nil {
		return err
	}
	if err := s.awaitHealth(app); err != nil {
		app.stop(s.c.stopTimeout)
		return err
	}
	s.app = app
	go func() {
		<-app.done
		// An app that dies on its own ends the pod, as when it was the pod's only process.
		s.change.Lock()
		defer s.change.Unlock()
		if s.app == app {
			s.fail(fmt.Errorf("the app exited unexpectedly: %s", app.result()))
		}
	}()
	return nil
}

func (s *supervisor) awaitHealth(app *process) error {
	timeout := time.After(s.c.startTimeout)
	for {
		if s.healthy() && !app.exited() {
			return nil
		}
		select {
		case <-app.done:
			return fmt.Errorf("the app ended: %s", app.result())
		case <-s.life.Done():
			return errors.New("shutting down")
		case <-timeout:
			return fmt.Errorf("the app was not healthy after %s", s.c.startTimeout)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s *supervisor) healthy() bool {
	response, err := s.health.Get(fmt.Sprintf("http://127.0.0.1:%d%s", s.c.childPort, s.c.healthPath))
	if err != nil {
		return false
	}
	response.Body.Close()
	return response.StatusCode/100 == 2
}

func (s *supervisor) stop() {
	if app := s.app; app != nil {
		s.app = nil
		app.stop(s.c.stopTimeout)
		s.stopped()
	}
}

// end stops the app for good. The life context must have ended, so that a swap in progress gives up.
func (s *supervisor) end() {
	s.gate.drain(s.c.drainTimeout)
	s.change.Lock()
	defer s.change.Unlock()
	s.stop()
}
