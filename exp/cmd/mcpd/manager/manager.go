// Package manager handles server process management for mcpd.
package manager

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// ProcessMode defines the lifecycle mode for server processes
type ProcessMode string

const (
	// ModeSingle starts one server process for all connections
	ModeSingle ProcessMode = "once"

	// ModePerConnection starts a new server process for each connection
	ModePerConnection ProcessMode = "per-connection"
)

// ServerManager manages server processes
type ServerManager struct {
	// Configuration
	Command   string
	Args      []string
	Mode      ProcessMode
	PidFile   string
	LogFile   string
	TraceFile *os.File

	// Active processes
	processes map[string]*serverProcess
	mu        sync.Mutex
}

type serverProcess struct {
	cmd      *exec.Cmd
	stdin    *os.File
	stdout   *os.File
	done     chan struct{}
	waitErr  error // set before closing done
	stopOnce sync.Once
}

// New creates a new ServerManager
func New(command string, args []string, mode ProcessMode) *ServerManager {
	return &ServerManager{
		Command:   command,
		Args:      args,
		Mode:      mode,
		processes: make(map[string]*serverProcess),
	}
}

// WithPidFile sets the PID file path
func (m *ServerManager) WithPidFile(path string) *ServerManager {
	m.PidFile = path
	return m
}

// WithLogFile sets the log file path
func (m *ServerManager) WithLogFile(path string) *ServerManager {
	m.LogFile = path
	return m
}

// WithTraceFile sets the trace file
func (m *ServerManager) WithTraceFile(file *os.File) *ServerManager {
	m.TraceFile = file
	return m
}

// StartServer starts a server process and sets up its standard streams.
// The manager waits for the command. Use WaitServer to retrieve its exit status.
func (m *ServerManager) StartServer(ctx context.Context, id string) (*exec.Cmd, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.Mode == ModeSingle {
		for _, p := range m.processes {
			return p.cmd, nil
		}
	}
	if m.processes[id] != nil {
		return nil, fmt.Errorf("server with ID %s already exists", id)
	}

	cmd := exec.CommandContext(ctx, m.Command, m.Args...)
	cmd.Cancel = nil // Cancel the whole process group below.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = os.Stderr
	if m.LogFile != "" {
		logFile, err := os.OpenFile(m.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			return nil, fmt.Errorf("open server log: %w", err)
		}
		defer logFile.Close()
		cmd.Stderr = logFile
	}

	// Own both pipes so Wait can reap an exited child while the socket
	// handler is still reading its final output.
	childIn, stdin, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create server stdin: %w", err)
	}
	defer childIn.Close()
	stdout, childOut, err := os.Pipe()
	if err != nil {
		stdin.Close()
		return nil, fmt.Errorf("create server stdout: %w", err)
	}
	defer childOut.Close()

	cmd.Stdin = childIn
	cmd.Stdout = childOut
	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, fmt.Errorf("start server: %w", err)
	}

	p := &serverProcess{cmd: cmd, stdin: stdin, stdout: stdout, done: make(chan struct{})}
	m.processes[id] = p
	stop := context.AfterFunc(ctx, func() { p.stop(id) })
	go func() {
		p.waitErr = cmd.Wait()
		stop()
		close(p.done)
	}()

	pid := cmd.Process.Pid
	if m.PidFile != "" {
		if err := os.MkdirAll(filepath.Dir(m.PidFile), 0755); err != nil {
			slog.Error("Failed to create PID file directory", "error", err)
		} else if err := os.WriteFile(m.PidFile, []byte(fmt.Sprintf("%d\n", pid)), 0644); err != nil {
			slog.Error("Failed to write PID file", "error", err)
		}
	}

	slog.Info("Started server process", "id", id, "pid", pid, "command", m.Command, "mode", m.Mode)
	return cmd, nil
}

func (m *ServerManager) process(id string) (*serverProcess, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.processes[id]
	if p == nil {
		return nil, fmt.Errorf("server with ID %s not found", id)
	}
	return p, nil
}

// CreateServerSession returns the pipes opened for the server at startup.
// A shared server uses the same pipes for its entire lifetime.
func (m *ServerManager) CreateServerSession(id string) (io.WriteCloser, io.ReadCloser, error) {
	p, err := m.process(id)
	if err != nil {
		return nil, nil, err
	}
	return p.stdin, p.stdout, nil
}

// WaitServer waits for the server to exit and returns the command's exit error.
func (m *ServerManager) WaitServer(id string) error {
	p, err := m.process(id)
	if err != nil {
		return err
	}
	<-p.done
	return p.waitErr
}

// StopServer stops the server and closes its pipes.
func (m *ServerManager) StopServer(id string) error {
	p, err := m.process(id)
	if err != nil {
		return err
	}
	m.stopServer(id, p)
	return nil
}

// StopAllServers stops the running server processes and closes their pipes.
func (m *ServerManager) StopAllServers() {
	var wg sync.WaitGroup
	m.mu.Lock()
	for id, p := range m.processes {
		wg.Go(func() { m.stopServer(id, p) })
	}
	m.mu.Unlock()
	wg.Wait()
}

func (m *ServerManager) stopServer(id string, p *serverProcess) {
	p.stop(id)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.processes[id] == p {
		delete(m.processes, id)
		if len(m.processes) == 0 && m.PidFile != "" {
			if err := os.Remove(m.PidFile); err != nil && !os.IsNotExist(err) {
				slog.Error("Failed to remove PID file", "file", m.PidFile, "error", err)
			}
		}
	}
}

func (p *serverProcess) stop(id string) {
	p.stopOnce.Do(func() {
		select {
		case <-p.done:
		default:
			p.signal(syscall.SIGTERM)
		}
		p.stdin.Close()
		p.stdout.Close()
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			slog.Warn("Server did not exit, forcing termination", "id", id, "pid", p.cmd.Process.Pid)
			p.signal(syscall.SIGKILL)
			<-p.done
		}
	})
}

// The child's process group includes any subprocesses it has started.
func (p *serverProcess) signal(sig syscall.Signal) {
	if err := syscall.Kill(-p.cmd.Process.Pid, sig); err != nil {
		if err := p.cmd.Process.Signal(sig); err != nil && err != os.ErrProcessDone {
			slog.Error("Failed to signal server", "pid", p.cmd.Process.Pid, "error", err)
		}
	}
}
