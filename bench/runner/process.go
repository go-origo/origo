package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"time"
)

type stressProcess struct {
	addr, metricsAddr string
	cmd               *exec.Cmd
	coldStart         time.Duration
}

func onCPUs(ctx context.Context, cpus, name string, args ...string) *exec.Cmd {
	if cpus != "" {
		return exec.CommandContext(ctx, "taskset", append([]string{"-c", cpus, name}, args...)...) //nolint:gosec // G204: benchmark harness pins its own child process to configured CPUs
	}
	return exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: benchmark harness executes its own built binary or oha
}

func (cfg config) startStress(ctx context.Context, binary string) (*stressProcess, error) {
	cmd := onCPUs(ctx, cfg.serverCPUs, binary, "-metrics-addr=127.0.0.1:0")
	cmd.Stderr = os.Stderr
	if cfg.gomaxprocs > 0 {
		cmd.Env = append(os.Environ(), fmt.Sprintf("GOMAXPROCS=%d", cfg.gomaxprocs))
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	started := time.Now()
	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		return nil, err
	}

	type readiness struct {
		addr, metrics string
		elapsed       time.Duration
		err           error
	}
	ready := make(chan readiness, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		var result readiness
		if scanner.Scan() {
			result.addr = scanner.Text()
			result.elapsed = time.Since(started)
		}
		if scanner.Scan() {
			result.metrics = scanner.Text()
		}
		result.err = scanner.Err()
		ready <- result
	}()

	timeout, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	process := &stressProcess{cmd: cmd}
	select {
	case result := <-ready:
		for _, addr := range []string{result.addr, result.metrics} {
			if _, _, err := net.SplitHostPort(addr); err != nil {
				process.stop()
				return nil, fmt.Errorf("stress readiness: %w", err)
			}
		}
		if result.err != nil {
			process.stop()
			return nil, result.err
		}
		process.addr, process.metricsAddr, process.coldStart = result.addr, result.metrics, result.elapsed
		return process, nil
	case <-timeout.Done():
		process.stop()
		return nil, fmt.Errorf("stress readiness: %w", timeout.Err())
	}
}

func (p *stressProcess) stop() {
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
}
