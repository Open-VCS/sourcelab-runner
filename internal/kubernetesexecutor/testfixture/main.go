//go:build linux

// Command testfixture is the immutable sandbox smoke-test image entrypoint.
// It does not implement runner jobs or accept arbitrary commands.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"time"
)

const result = "/tmp/sourcelab-cluster-proof-complete"

func tcp(target string) error {
	conn, err := net.DialTimeout("tcp", target, time.Second)
	if err != nil {
		return err
	}
	return conn.Close()
}

func resolve(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ips, err := (&net.Resolver{PreferGo: true}).LookupIPAddr(ctx, name+".")
	if len(ips) == 0 && err == nil {
		return errors.New("empty DNS answer")
	}
	return err
}

func probe(args []string) error {
	if len(args) != 4 {
		return errors.New("expected DNS, API, node, and egress targets")
	}
	if os.Geteuid() != 65532 || os.Getegid() != 65532 {
		return errors.New("unexpected sandbox identity")
	}
	if _, err := os.Stat("/var/run/secrets/kubernetes.io/serviceaccount/token"); !os.IsNotExist(err) {
		return errors.New("unexpected Kubernetes token path")
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs("/work", &fs); err != nil {
		return err
	}
	if fs.Type != 0x01021994 || fs.Blocks*uint64(fs.Bsize) > 256*1024*1024 {
		return fmt.Errorf("work must be bounded by a 256 MiB tmpfs (reported type=%#x bytes=%d)", fs.Type, fs.Blocks*uint64(fs.Bsize))
	}
	if err := checkWorkLimit(); err != nil {
		return err
	}
	if err := os.WriteFile("/sandbox-root-must-not-be-writable", []byte("bad"), 0600); !errors.Is(err, syscall.EROFS) {
		return fmt.Errorf("root filesystem is not read-only: %w", err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := tcp(listener.Addr().String()); err != nil {
		return fmt.Errorf("loopback control failed: %w", err)
	}
	if err := resolve(args[0]); err == nil {
		return errors.New("sandbox could resolve cluster DNS")
	}
	for _, target := range args[1:] {
		if err := tcp(target); err == nil {
			return fmt.Errorf("sandbox could reach %s", target)
		}
	}
	return os.WriteFile(result, []byte("passed\n"), 0600)
}

func checkWorkLimit() error {
	f, err := os.CreateTemp("/work", "proof-fill")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	block := make([]byte, 1024*1024)
	for i := 0; i <= 256; i++ {
		n, err := f.Write(block)
		if i == 256 && n == 0 && errors.Is(err, syscall.ENOSPC) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("work volume stopped at %d MiB + %d bytes: %w", i, n, err)
		}
	}
	return errors.New("work volume accepted more than 256 MiB")
}

func serve() error {
	listener, err := net.Listen("tcp4", "0.0.0.0:8080")
	if err != nil {
		return err
	}
	defer listener.Close()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		conn.Close()
	}
}

func run(args []string) error {
	switch {
	case len(args) == 1 && args[0] == "listen":
		return serve()
	case len(args) == 1 && args[0] == "--wait-for-staged-input":
		deadline := time.Now().Add(time.Minute)
		for time.Now().Before(deadline) {
			f, err := os.Open(result)
			if err == nil {
				defer f.Close()
				_, err = io.Copy(os.Stdout, io.LimitReader(f, 16))
				return err
			}
			if !os.IsNotExist(err) {
				return err
			}
			time.Sleep(100 * time.Millisecond)
		}
		return errors.New("proof did not complete before fixture deadline")
	case len(args) > 0 && args[0] == "probe":
		return probe(args[1:])
	case len(args) == 2 && args[0] == "connect":
		return tcp(args[1])
	case len(args) == 2 && args[0] == "resolve":
		return resolve(args[1])
	default:
		return errors.New("invalid proof fixture command")
	}
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
