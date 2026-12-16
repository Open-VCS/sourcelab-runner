package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"golang.org/x/sys/windows/svc"
)

// The Runner signals ready after its configuration, identity and executor
// are verified, not merely when SCM has started the executable.
type runnerService struct {
	run     func(context.Context, func()) error
	log     *log.Logger
	timeout time.Duration
}

func (h runnerService) Execute(_ []string, requests <-chan svc.ChangeRequest, statuses chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	readySignal := make(chan struct{})
	var ready <-chan struct{} = readySignal
	finished := make(chan error, 1)
	var once sync.Once
	go func() { finished <- h.run(ctx, func() { once.Do(func() { close(readySignal) }) }) }()
	state := svc.Status{State: svc.StartPending, CheckPoint: 1, WaitHint: 5000}
	statuses <- state
	timer := time.NewTimer(h.timeout)
	defer timer.Stop()
	deadline := timer.C
	pulse := time.NewTicker(2 * time.Second)
	defer pulse.Stop()
	stop := func() {
		cancel()
		ready = nil
		state = svc.Status{State: svc.StopPending, CheckPoint: 1, WaitHint: 5000}
		statuses <- state
		timer.Reset(h.timeout)
		deadline = timer.C
	}
	for {
		select {
		case <-ready:
			ready = nil
			timer.Stop()
			deadline = nil
			state = svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
			statuses <- state
		case request, ok := <-requests:
			if !ok {
				requests = nil
				if state.State != svc.StopPending {
					stop()
				}
				continue
			}
			switch request.Cmd {
			case svc.Interrogate:
				statuses <- state
			case svc.Stop, svc.Shutdown:
				if state.State != svc.StopPending {
					stop()
				}
			}
		case <-pulse.C:
			if state.State == svc.StartPending || state.State == svc.StopPending {
				state.CheckPoint++
				statuses <- state
			}
		case err := <-finished:
			if err != nil && !(state.State == svc.StopPending && errors.Is(err, context.Canceled)) {
				h.log.Printf("Windows Runner service stopped: %v", err)
				return false, 1
			}
			if state.State != svc.StopPending {
				h.log.Print("Windows Runner service exited without a stop request")
				return false, 1
			}
			return false, 0
		case <-deadline:
			h.log.Printf("Windows Runner service timed out in state %d", state.State)
			return false, 1
		}
	}
}
