// SPDX-License-Identifier: AGPL-3.0-only

package journal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"time"

	"github.com/kushalpandya/wargo/internal/host"
)

// ErrMissing: the host has no journalctl (no systemd).
var ErrMissing = errors.New("journalctl not found")

// runTimeout bounds one journalctl run.
const runTimeout = 20 * time.Second

// Run runs journalctl with args on the host (natively as Wargo's user, in
// container mode as root on the host) and hands its output to read, which
// should read to the end. It returns what journalctl printed on stderr and
// how it exited (waitErr); err is set only when it could not run at all
// (ErrMissing, or a failure to start).
func Run(ctx context.Context, args []string, read func(io.Reader)) (stderr string, waitErr, err error) {
	if _, err := host.LookPath("journalctl"); err != nil {
		return "", nil, ErrMissing
	}
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	cmd := host.Command(ctx, append([]string{"journalctl"}, args...)...)
	var eb bytes.Buffer
	cmd.Stderr = &eb
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", nil, err
	}
	if err := cmd.Start(); err != nil {
		return "", nil, err
	}
	read(out)
	waitErr = cmd.Wait()
	return eb.String(), waitErr, nil
}
