//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/windows/svc"
)

const windowsAgentName = "DuobeiAgent"

func runAgentService(ctx context.Context, run func(context.Context) error) error {
	service, err := svc.IsWindowsService()
	if err != nil {
		return fmt.Errorf("detect Windows service: %w", err)
	}
	if !service {
		return run(ctx)
	}
	return svc.Run(windowsAgentName, agentService{ctx: ctx, run: run})
}

type agentService struct {
	ctx context.Context
	run func(context.Context) error
}

func (s agentService) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.run(ctx) }()

	// Running means the worker has started, not that the server is reachable.
	// Network outages are handled by the agent's own reconnect loop.
	running := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	status <- running
loop:
	for {
		select {
		case err := <-done:
			if err != nil && !(ctx.Err() != nil && errors.Is(err, context.Canceled)) {
				return true, 1
			}
			return false, 0
		case <-ctx.Done():
			break loop
		case req, ok := <-requests:
			if !ok || req.Cmd == svc.Stop || req.Cmd == svc.Shutdown {
				break loop
			}
			if req.Cmd == svc.Interrogate {
				status <- running
			}
		}
	}
	status <- svc.Status{State: svc.StopPending, WaitHint: 15000}
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			return true, 1
		}
		return false, 0
	case <-time.After(15 * time.Second):
		return true, 2
	}
}
