package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/cybertec-postgresql/pg_timetable/internal/pgengine"
)

type commander interface {
	CombinedOutput(context.Context, string, ...string) ([]byte, error)
}

type realCommander struct{}

// time given to a cancelled program to exit on SIGTERM before it is killed
const programWaitDelay = 5 * time.Second

// CombinedOutput executes program command and returns combined stdout and stderr
func (c realCommander) CombinedOutput(ctx context.Context, command string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stdin = nil
	if runtime.GOOS != "windows" { // no SIGTERM there, keep the default kill
		cmd.Cancel = func() error {
			time.AfterFunc(programWaitDelay, func() { _ = cmd.Process.Kill() })
			return cmd.Process.Signal(syscall.SIGTERM)
		}
	}
	return cmd.CombinedOutput()
}

// Cmd executes a command
var Cmd commander = realCommander{}

// ExecuteProgramCommand executes program command and returns status code,
// output and error if any.
//
// Each loop value is resolved into a separate variable before unmarshalling
// into argv. The unresolved `val` is the only string passed to
// LogTaskExecution. v1 substitutes into argv; the documentation notes the
// resulting argv exposure on the worker host.
func (sch *Scheduler) ExecuteProgramCommand(ctx context.Context, task *pgengine.ChainTask, paramValues []string) error {
	var err error
	var exitCode int
	command := strings.TrimSpace(task.Command)
	if command == "" {
		return errors.New("program command cannot be empty")
	}
	if len(paramValues) == 0 { //mimic empty param
		paramValues = []string{""}
	}
	for _, val := range paramValues {
		task.StartedAt = time.Now() // reset start time for each parameter set execution
		exitCode = 0
		params := []string{}
		if val > "" {
			resolved, _, rerr := sch.pgengine.ResolveSecretsJSON(ctx, val)
			if rerr != nil {
				return rerr
			}
			if err := json.Unmarshal([]byte(resolved), &params); err != nil {
				return err
			}
		}
		out, e := Cmd.CombinedOutput(ctx, command, params...) // #nosec
		if e != nil {
			exitCode = -1
			if exitErr, isOK := errors.AsType[*exec.ExitError](e); isOK {
				exitCode = exitErr.ExitCode()
			}
			err = errors.Join(err, e) // accumulate errors for all param sets
		}
		sch.pgengine.LogTaskExecution(context.Background(), task, exitCode, string(out), val)
	}
	return err
}
