package webshell

import (
	"context"
	"errors"
	"io"
)

var ErrCorruptRecording = errors.New("corrupt webshell recording")

// Recordings keeps sensitive terminal output separate from the session list.
// Open must only return complete, unexpired recordings of closed sessions.
type Recordings interface {
	Start(ctx context.Context, id string, cols, rows uint16) (Recording, error)
	Available(id string) bool
	Open(ctx context.Context, id string) (io.ReadCloser, error)
}

// Recording deliberately has no input method. Copies of the SSH output and
// accepted terminal sizes are ordered before the recording is published.
type Recording interface {
	Output([]byte)
	Resize(cols, rows uint16)
	Close() error
}
