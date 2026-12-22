//go:build !darwin && !linux

package main

import (
	"context"
	"net"
	"os"
)

func startProvider(context.Context, []string, bool, string) (net.Conn, func(), error) {
	return nil, nil, remoteProblem("unsupported", "external providers require macOS or Linux")
}

func providerOwner(os.FileInfo) bool { return false }
