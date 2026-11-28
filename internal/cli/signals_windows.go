//go:build windows

package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// InterruptContext cancels on Ctrl+C and Ctrl+Break (the Go runtime maps
// both to os.Interrupt on Windows) and on console close, logoff and
// shutdown (mapped to syscall.SIGTERM), so a move can save its journal
// inside the limited cleanup window Windows grants on those events.
func InterruptContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}
