//go:build !darwin && !linux

package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
)

func (verifiedProviderLaunch) startProvider(context.Context) (net.Conn, func(), error) {
	return nil, nil, remoteProblem("unsupported", "external providers require macOS or Linux")
}

func providerOwner(os.FileInfo) bool { return false }

func openPersonalFile(path string) (*os.File, error) {
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return dir.Open(filepath.Base(path))
}
