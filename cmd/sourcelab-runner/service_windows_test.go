package main

import (
	"context"
	"io"
	"log"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

func TestRunnerServiceReportsReadyAfterValidationAndWaitsForShutdown(t *testing.T) {
	validate := make(chan struct{})
	cleanup := make(chan struct{})
	requests := make(chan svc.ChangeRequest, 2)
	states := make(chan svc.Status, 8)
	exited := make(chan uint32, 1)
	h := runnerService{log: log.New(io.Discard, "", 0), timeout: 5 * time.Second,
		run: func(ctx context.Context, ready func()) error {
			<-validate
			ready()
			<-ctx.Done()
			<-cleanup
			return ctx.Err()
		}}
	go func() { _, code := h.Execute(nil, requests, states); exited <- code }()
	wait := func(expected svc.State) {
		t.Helper()
		select {
		case state := <-states:
			if state.State != expected {
				t.Fatalf("got %v, want %v", state.State, expected)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("missing service state %v", expected)
		}
	}
	wait(svc.StartPending)
	close(validate)
	wait(svc.Running)
	requests <- svc.ChangeRequest{Cmd: svc.Stop}
	wait(svc.StopPending)
	select {
	case code := <-exited:
		t.Fatalf("service exited before worker cleanup, code %d", code)
	default:
	}
	close(cleanup)
	select {
	case code := <-exited:
		if code != 0 {
			t.Fatalf("normal stop returned code %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("service did not exit after cleanup")
	}
}
