package main

import (
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// process is a command in its own process group, so that a wrapper's children are stopped with it.
type process struct {
	cmd  *exec.Cmd
	done chan struct{} // Closed when it has exited and been waited for.
}

// ours are the processes that are waited for by exec.Cmd, which the reaper must leave alone.
var ours = struct {
	sync.Mutex
	pids map[int]bool
}{pids: map[int]bool{}}

func startProcess(command []string, dir string, env []string) (*process, error) {
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, env, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	ours.Lock()
	defer ours.Unlock()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	ours.pids[cmd.Process.Pid] = true
	p := &process{cmd: cmd, done: make(chan struct{})}
	go func() {
		cmd.Wait()
		ours.Lock()
		delete(ours.pids, cmd.Process.Pid)
		ours.Unlock()
		close(p.done)
	}()
	return p, nil
}

func (p *process) signal(s syscall.Signal) error { return syscall.Kill(-p.cmd.Process.Pid, s) }

func (p *process) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *process) result() string { return p.cmd.ProcessState.String() }

// stop asks the app to finish and kills what is left of it after the timeout. It returns when all of its group is gone, not
// only the command itself: a wrapper may end before the app that it started, which still has the port and the volume.
func (p *process) stop(timeout time.Duration) {
	const pause = 10 * time.Millisecond
	if p.gone() {
		return
	}
	p.signal(syscall.SIGTERM)
	for deadline := time.Now().Add(timeout); !p.gone() && time.Now().Before(deadline); {
		time.Sleep(pause)
	}
	for !p.gone() {
		if errors.Is(p.signal(syscall.SIGKILL), syscall.EPERM) {
			// It runs as another user. Starting the next app beside it could damage data, so end the container with it.
			log.Fatal("the app cannot be stopped: not permitted")
		}
		time.Sleep(pause)
	}
}

// gone tells whether nothing is left of the process group.
func (p *process) gone() bool {
	if !p.exited() {
		return false
	}
	// As process 1, this process becomes the parent of a wrapper's children. Until it has waited for them they remain in
	// the group, although dead. The command itself has been waited for already.
	for {
		if pid, err := syscall.Wait4(-p.cmd.Process.Pid, nil, syscall.WNOHANG, nil); pid <= 0 || err != nil {
			break
		}
	}
	return errors.Is(p.signal(0), syscall.ESRCH)
}

// run waits for a command that should end by itself.
func run(command []string, dir string, env []string, timeout time.Duration) error {
	p, err := startProcess(command, dir, env)
	if err != nil {
		return err
	}
	select {
	case <-p.done:
	case <-time.After(timeout):
		p.signal(syscall.SIGKILL)
		<-p.done
		return errors.New("timed out")
	}
	if !p.cmd.ProcessState.Success() {
		return errors.New(p.result())
	}
	return nil
}

// reapOrphans removes dead processes whose parent died before them. In a container they end up with process 1.
func reapOrphans() {
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	ours.Lock()
	defer ours.Unlock()
	for _, file := range stats {
		text, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		// pid (name) state parent ...: the name may hold spaces and parentheses.
		fields := strings.Fields(string(text[strings.LastIndexByte(string(text), ')')+1:]))
		pid, err := strconv.Atoi(filepath.Base(filepath.Dir(file)))
		if err != nil || len(fields) < 2 || fields[0] != "Z" || fields[1] != strconv.Itoa(os.Getpid()) || ours.pids[pid] {
			continue
		}
		syscall.Wait4(pid, nil, syscall.WNOHANG, nil)
	}
}
