// nordray-launch owns a container's port and volume and runs the app as a child process. It replaces the app with an
// uploaded release without the container restarting: requests wait while the old process stops and the new one starts.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("nordray-launch: ")
	args := os.Args[1:]
	switch {
	case len(args) == 1 && args[0] == "noop":
		return // For LAUNCH_CHECK: succeeds when the command that starts it does.
	case len(args) > 1 && args[0] == "--":
	default:
		log.Print("usage: nordray-launch -- <command> [arguments]")
		os.Exit(2)
	}
	c, err := readConfig(os.Getenv, args[1:])
	if err != nil {
		log.Print(err)
		os.Exit(2)
	}
	if err := serve(c); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func serve(c *config) error {
	life, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if os.Getpid() == 1 {
		go func() {
			for range time.Tick(10 * time.Second) {
				reapOrphans()
			}
		}()
	}

	volume := hasVolume(c.data)
	if !volume {
		log.Printf("no volume is mounted at %s: uploads and restarts are refused", c.data)
	}
	s := newSupervisor(c, life)
	web := &http.Server{
		Addr: fmt.Sprintf(":%d", c.port), Handler: newServer(c, s, volume), ReadHeaderTimeout: 30 * time.Second,
	}
	go func() {
		if err := web.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			s.fail(err)
		}
	}()
	// Requests that arrive before the app is healthy wait for it.
	go func() {
		if err := s.begin(); err != nil && life.Err() == nil {
			s.fail(err)
		}
	}()

	var err error
	select {
	case <-life.Done():
	case err = <-s.fatal:
		stop()
	}
	// No new requests; the running ones get as long as during a swap.
	go web.Shutdown(context.Background())
	s.end()
	finished, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if web.Shutdown(finished) != nil {
		web.Close()
	}
	return err
}
