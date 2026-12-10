package larkcli

import (
	"io"
	"os/exec"
)

type ConsumeRunner interface {
	Start(binary string, args ...string) (ConsumeProcess, error)
}

type ConsumeProcess interface {
	Stdout() io.Reader
	Stderr() io.Reader
	CloseStdin() error
	Wait() error
}

type execConsumeRunner struct{}

func (execConsumeRunner) Start(binary string, args ...string) (_ ConsumeProcess, err error) {
	// Listen owns cancellation through stdin EOF. CommandContext would kill the child.
	cmd := exec.Command(binary, args...)
	var pipes []io.Closer
	defer func() {
		if err != nil {
			for _, pipe := range pipes {
				_ = pipe.Close()
			}
		}
	}()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	pipes = append(pipes, stdin)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	pipes = append(pipes, stdout)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	pipes = append(pipes, stderr)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &execConsumeProcess{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr}, nil
}

type execConsumeProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser
}

func (p *execConsumeProcess) Stdout() io.Reader { return p.stdout }
func (p *execConsumeProcess) Stderr() io.Reader { return p.stderr }
func (p *execConsumeProcess) CloseStdin() error { return p.stdin.Close() }
func (p *execConsumeProcess) Wait() error       { return p.cmd.Wait() }
