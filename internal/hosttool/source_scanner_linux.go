//go:build linux

package hosttool

import (
	"context"
	"errors"
	"io"
)

// StartSourceScanner carries the scanner's data in and its bounded report
// out of one D3-owned container. The sandbox authorizes the image, observes
// the guest and retires the container before returning a report.
func (e *Executor) StartSourceScanner(ctx context.Context, id string, input io.Reader) ([]byte, error) {
	if e == nil || ctx == nil || input == nil || !validDockerContainerID(id) {
		return nil, errors.New("protected source scanner start is invalid")
	}
	if key, owner := e.DockerRecoveryLabel(); key == "" || owner == "" {
		return nil, errors.New("protected source scanner requires D3 recovery")
	}
	stream, ok := input.(io.ReadCloser)
	if !ok {
		return nil, errors.New("protected source scanner requires closeable input")
	}
	output, err := e.runCaptured(ctx, stream, "docker", "start", "--attach", "--interactive", "--", id)
	if err != nil {
		return nil, err
	}
	if len(output.stderr) != 0 {
		return nil, errors.New("protected source scanner emitted diagnostics")
	}
	return output.Stdout(), nil
}
