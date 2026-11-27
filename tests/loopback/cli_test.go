//go:build integration && linux

package loopback

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

type loopbackCLI struct {
	t      *testing.T
	ctx    context.Context
	binary string
}

func newLoopbackCLI(t *testing.T, ctx context.Context, f *fixture) loopbackCLI {
	t.Helper()
	if err := os.Mkdir(f.runtime, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", f.runtime)
	t.Setenv("XDG_STATE_HOME", filepath.Join(f.dir, "state"))

	binary := filepath.Join(f.dir, "ssh-proxy")
	build := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-o", binary, "./cmd/ssh-proxy")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build binary: %v\n%s", err, out)
	}
	return loopbackCLI{t: t, ctx: ctx, binary: binary}
}

func (c loopbackCLI) startDaemon() func() {
	c.t.Helper()
	var log bytes.Buffer
	daemon := exec.CommandContext(c.ctx, c.binary, "daemon")
	daemon.Stderr = &log
	if err := daemon.Start(); err != nil {
		c.t.Fatal(err)
	}
	stopped := false
	stop := func() {
		c.t.Helper()
		if stopped {
			return
		}
		stopped = true
		_ = daemon.Process.Signal(syscall.SIGTERM)
		if err := daemon.Wait(); err != nil {
			c.t.Errorf("daemon exit: %v\n%s", err, &log)
		}
	}
	c.t.Cleanup(stop)
	waitFor(c.t, "daemon availability", func() bool {
		return exec.CommandContext(c.ctx, c.binary, "list").Run() == nil
	})
	return stop
}

func (c loopbackCLI) run(args ...string) []byte {
	c.t.Helper()
	output, err := exec.CommandContext(c.ctx, c.binary, args...).CombinedOutput()
	if err != nil {
		c.t.Fatalf("ssh-proxy %v: %v\n%s", args, err, output)
	}
	return output
}
