// Command bdp-provision creates a fresh, dedicated, anonymous loopback
// journal for a separately launched bd serve --protocol bdp.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/steveyegge/beads/internal/rc8read"
)

func run(ctx context.Context, args []string) (string, error) {
	if len(args) != 4 {
		return "", errors.New("usage: bdp-provision ABSOLUTE_WORKSPACE DOLT_PORT ABSOLUTE_CATALOG SHA256")
	}
	port, err := strconv.Atoi(args[1])
	if err != nil || strconv.Itoa(port) != args[1] || port < 1 || port > 65535 {
		return "", errors.New("expected a decimal loopback Dolt port")
	}
	return rc8read.ProvisionBound(ctx, args[0], port, args[2], args[3])
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	epoch, err := run(ctx, os.Args[1:])
	cancel()
	if err == nil {
		_, err = os.Stdout.WriteString(epoch + "\n")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "provisioning failed:", err)
		os.Exit(1)
	}
}
