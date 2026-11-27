package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/mmgghh/ssh-proxy/internal/cli"
	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/openssh"
	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/sshconfig"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
	"github.com/mmgghh/ssh-proxy/internal/tui"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	var err error
	if len(args) > 0 && (args[0] == "daemon" || args[0] == "dashboard") {
		if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
			fmt.Fprintf(os.Stdout, "Usage: ssh-proxy %s\n", args[0])
			return 0
		}
		if len(args) != 1 {
			fmt.Fprintf(os.Stderr, "Usage: ssh-proxy %s\n", args[0])
			return 2
		}
		if args[0] == "daemon" {
			err = daemon(ctx)
		} else {
			err = tui.Run(ctx, control.Client{}, os.Stdin, os.Stdout)
		}
	} else {
		return cli.Run(ctx, control.Client{}, args, os.Stdout, os.Stderr)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ssh-proxy: %v\n", err)
		return 1
	}
	return 0
}

func daemon(ctx context.Context) error {
	socketPath, err := control.DefaultPath()
	if err != nil {
		return err
	}
	socket, err := control.Acquire(socketPath)
	if err != nil {
		return err
	}
	defer socket.Close()
	statePath, err := profile.DefaultStatePath()
	if err != nil {
		return err
	}
	manager, err := supervisor.OpenManager(profile.Store{Path: statePath}, openssh.Client{
		RuntimeDir: filepath.Dir(socketPath),
	}, supervisor.RuntimeOptions{})
	if err != nil {
		return err
	}
	defer manager.Close()
	server := control.Server{
		Manager:  manager,
		Importer: profile.Importer{Resolver: sshconfig.Resolver{TraceHostMatches: true}},
	}
	return server.Serve(ctx, socket)
}
