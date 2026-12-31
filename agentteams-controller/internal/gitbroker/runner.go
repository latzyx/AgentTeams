package gitbroker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
)

// Runner abstracts git command execution so tests can use a fake or real
// runner. Dir is the working directory; env is appended to the controlled
// base environment built by the broker.
type Runner interface {
	Run(ctx context.Context, dir string, env []string, args ...string) (stdout, stderr []byte, err error)
	RunLimited(ctx context.Context, dir string, env []string, maxBytes int, args ...string) (stdout []byte, truncated bool, stderr []byte, err error)
}

// ExecRunner runs the local git binary.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, dir string, env []string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), env...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	return out.Bytes(), errb.Bytes(), err
}

func (ExecRunner) RunLimited(ctx context.Context, dir string, env []string, maxBytes int, args ...string) ([]byte, bool, []byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), env...)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, nil, err
	}
	var out bytes.Buffer
	truncated := false
	buf := make([]byte, 32*1024)
	for {
		n, rerr := stdout.Read(buf)
		if n > 0 {
			if maxBytes > 0 && out.Len()+n > maxBytes {
				remain := maxBytes - out.Len()
				if remain > 0 {
					out.Write(buf[:remain])
				}
				truncated = true
				break
			}
			out.Write(buf[:n])
		}
		if rerr != nil {
			break
		}
	}
	// Kill remaining output if truncated, then wait. A truncated read may leave
	// the child blocked; close the pipe and terminate through the context
	// cancel path is not available here, so use Process.Kill.
	if truncated {
		_ = cmd.Process.Kill()
	}
	werr := cmd.Wait()
	if truncated {
		return out.Bytes(), true, errb.Bytes(), nil
	}
	if werr != nil {
		return out.Bytes(), false, errb.Bytes(), werr
	}
	return out.Bytes(), false, errb.Bytes(), nil
}

func (e ExecRunner) errText(err error, stderr []byte) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(string(stderr))
	if msg == "" {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			msg = strings.TrimSpace(string(ee.Stderr))
		}
	}
	if len(msg) > 300 {
		msg = msg[len(msg)-300:]
	}
	msg = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 32 {
			return -1
		}
		return r
	}, msg)
	if msg == "" {
		return err.Error()
	}
	return msg
}
