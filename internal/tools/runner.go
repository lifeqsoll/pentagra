package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	DefaultCommandTimeout = 3 * time.Second
	MaxCommandOutputBytes = 64 << 10
)

var ErrOutputLimit = errors.New("command output exceeded its limit")

type Runner interface {
	Run(ctx context.Context, executable string, args, env []string, dir string) ([]byte, error)
}

// ExecRunner executes an argument vector directly, with bounded runtime and output.
// Environment entries are applied over the current process environment by key.
type ExecRunner struct {
	Timeout            time.Duration
	Environment        []string
	InheritEnvironment bool
}

func (runner *ExecRunner) Run(ctx context.Context, executable string, args, env []string, dir string) ([]byte, error) {
	if strings.TrimSpace(executable) == "" || strings.ContainsRune(executable, 0) {
		return nil, fmt.Errorf("invalid executable")
	}
	for _, argument := range args {
		if strings.ContainsRune(argument, 0) {
			return nil, fmt.Errorf("invalid command argument")
		}
	}
	timeout := runner.Timeout
	if timeout <= 0 {
		timeout = DefaultCommandTimeout
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(commandCtx, executable, args...)
	configureToolProcessLifetime(command)
	defer cleanupToolProcessLifetime(command)
	command.Dir = dir
	var baseEnvironment []string
	if runner.InheritEnvironment {
		baseEnvironment = os.Environ()
	}
	command.Env = mergeEnvironment(baseEnvironment, runner.Environment, env)
	output := &cappedBuffer{limit: MaxCommandOutputBytes}
	command.Stdout = output
	command.Stderr = output
	err := command.Run()
	data := output.Bytes()
	if output.Exceeded() {
		return data, ErrOutputLimit
	}
	if commandCtx.Err() != nil {
		return data, commandCtx.Err()
	}
	if err != nil {
		return data, err
	}
	return data, nil
}

type cappedBuffer struct {
	mu       sync.Mutex
	buffer   bytes.Buffer
	limit    int
	exceeded bool
}

func (buffer *cappedBuffer) Write(data []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	remaining := buffer.limit - buffer.buffer.Len()
	if remaining > len(data) {
		remaining = len(data)
	}
	if remaining > 0 {
		_, _ = buffer.buffer.Write(data[:remaining])
	}
	if remaining < len(data) {
		buffer.exceeded = true
	}
	return len(data), nil
}

func (buffer *cappedBuffer) Bytes() []byte {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return append([]byte(nil), buffer.buffer.Bytes()...)
}

func (buffer *cappedBuffer) Exceeded() bool {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.exceeded
}

func mergeEnvironment(base []string, overrides ...[]string) []string {
	values := make(map[string]string, len(base))
	for _, item := range base {
		key, value, ok := strings.Cut(item, "=")
		if ok && key != "" {
			values[key] = value
		}
	}
	for _, group := range overrides {
		for _, item := range group {
			key, value, ok := strings.Cut(item, "=")
			if ok && key != "" && !strings.ContainsRune(key, 0) && !strings.ContainsRune(value, 0) {
				values[key] = value
			}
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, key+"="+values[key])
	}
	return result
}

var _ io.Writer = (*cappedBuffer)(nil)
