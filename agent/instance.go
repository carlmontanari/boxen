package agent

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	boxenerrors "github.com/carlmontanari/boxen/errors"
	boxenprofile "github.com/carlmontanari/boxen/profile"
)

const instanceStdoutLog = "instance_stdout.log"

type instanceStderr struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *instanceStderr) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.buf.Write(p)
}

func (s *instanceStderr) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.buf.String()
}

func (a *Agent) startInstance(ctx context.Context, isPackaging bool) (*os.Process, error) {
	var err error

	a.stdoutF, err = os.Create(instanceStdoutLog)
	if err != nil {
		return nil, err
	}

	var launchArgs []string
	if isPackaging {
		launchArgs, err = boxenprofile.QemuArgsFromProfile(a.p, true)
	} else {
		launchArgs, err = a.p.QemuArgs(false)
	}
	if err != nil {
		return nil, err
	}

	a.l.Info("starting vm")

	logArgs := make([]string, 0, len(launchArgs))
	for _, arg := range launchArgs {
		if len(logArgs) > 0 && !strings.HasPrefix(arg, "-") {
			logArgs[len(logArgs)-1] += " " + arg
		} else {
			logArgs = append(logArgs, arg)
		}
	}

	a.l.Debug("vm launch command", "command", qemuBinary, "args", strings.Join(logArgs, "\n"))

	var stderrBuf instanceStderr

	cmd := exec.CommandContext(ctx, qemuBinary, launchArgs...) //nolint: gosec
	cmd.Stdout = a.stdoutF
	cmd.Stderr = &stderrBuf

	err = cmd.Start()
	if err != nil {
		return nil, err
	}

	stderrIgnore := []string{}
	if a.p.Packaging != nil {
		stderrIgnore = a.p.Packaging.StdErrIgnore
	}

	if err := a.checkInstanceStartup(ctx, &stderrBuf, stderrIgnore); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()

		return nil, err
	}

	return cmd.Process, nil
}

// checkInstanceStartup treats unexpected stderr output within the startup window as fatal.
func (a *Agent) checkInstanceStartup(
	ctx context.Context, stderr *instanceStderr, ignore []string,
) error {
	ticker := time.NewTicker(stderrCheckInterval)
	defer ticker.Stop()
	timeout := time.NewTimer(stderrCheckDuration)
	defer timeout.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout.C:
			return nil
		case <-ticker.C:
			stderrOut := stderr.String()
			if stderrOut == "" {
				continue
			}

			a.l.Debug("read from stderr", "content", stderrOut)
			for line := range strings.SplitSeq(stderrOut, "\n") {
				if strings.TrimSpace(line) == "" {
					continue
				}

				if slices.ContainsFunc(ignore, func(sub string) bool {
					return strings.Contains(line, sub)
				}) {
					continue
				}

				return fmt.Errorf(
					"%w: stderr contains output, assuming failure. stderr: %q",
					boxenerrors.ErrBoxen,
					stderrOut,
				)
			}
		}
	}
}
