package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Yash-Awasthi/open-board/pkg/station"
)

// Exit codes that say the command did not run, as env and timeout use them.
const (
	exitBusy     = 75
	exitCannot   = 126
	exitNotFound = 127
)

// cappedVars are read by tools that would otherwise start a worker per core.
var cappedVars = []string{"GOMAXPROCS", "CARGO_BUILD_JOBS", "CMAKE_BUILD_PARALLEL_LEVEL", "CTEST_PARALLEL_LEVEL",
	"PYTEST_XDIST_AUTO_NUM_WORKERS", "OMP_NUM_THREADS", "RAYON_NUM_THREADS"}

// cmdRun runs a build or a test suite once the machine has cores for it. All
// sessions share one queue in the broker. Without a broker the command just runs.
func cmdRun(g global, args []string) int {
	split := len(args)
	for i, a := range args {
		if a == "--" {
			split = i
			break
		}
	}
	fs := newFlags("run")
	cores := fs.Int("cores", 0, "cores it needs")
	wait := fs.Duration("wait", 0, "give up after this long in the queue")
	pos, ok := parse(fs, args[:split])
	if !ok {
		return 2
	}
	if len(pos) > 0 || split >= len(args)-1 {
		return misuse("usage: ob run [--cores <n>] [--wait <time>] -- <command> [args...]")
	}
	command := args[split+1:]
	program, err := exec.LookPath(command[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "ob run: %v\n", err)
		return exitNotFound
	}

	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	dir, _ := os.Getwd()
	turn := &turn{url: strings.TrimRight(g.server, "/") + "/api/run", ask: map[string]any{
		"label": runLabel(command), "folder": filepath.Base(dir), "cores": *cores,
	}}
	granted, err := turn.take(ctx, stop, *wait)
	switch {
	case errors.Is(err, errBusy):
		fmt.Fprintf(os.Stderr, "ob run: still no free cores after %s; try again later\n", *wait)
		return exitBusy
	case err != nil:
		fmt.Fprintf(os.Stderr, "ob run: running without a turn: %v\n", err)
	default:
		go turn.keep(ctx, granted)
	}
	return runCommand(program, command, granted)
}

// runLabel is the program and its subcommand. The rest may hold secrets.
func runLabel(command []string) string {
	label := strings.TrimSuffix(filepath.Base(command[0]), ".exe")
	if len(command) > 1 && !strings.ContainsAny(command[1], `-=/\.:`) {
		label += " " + command[1]
	}
	return label
}

var errBusy = errors.New("busy")

// turn is a place in the broker's queue. It lasts as long as its connection.
type turn struct {
	url    string
	ask    map[string]any
	resp   *http.Response
	answer *json.Decoder
}

func (t *turn) open(ctx context.Context) error {
	body, err := json.Marshal(t.ask)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: time.Second}).DialContext}}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("the broker is not reachable")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return fmt.Errorf("the broker answered %s", resp.Status)
	}
	t.resp, t.answer = resp, json.NewDecoder(resp.Body)
	return nil
}

// take waits for the turn and returns its number of cores.
func (t *turn) take(ctx context.Context, stop context.CancelCauseFunc, patience time.Duration) (int, error) {
	if patience > 0 {
		timer := time.AfterFunc(patience, func() { stop(errBusy) })
		defer timer.Stop()
	}
	if err := t.open(ctx); err != nil {
		if context.Cause(ctx) != nil {
			err = context.Cause(ctx)
		}
		return 0, err
	}
	said := 0
	for {
		var now station.Place
		if err := t.answer.Decode(&now); err != nil {
			t.resp.Body.Close()
			if context.Cause(ctx) != nil {
				return 0, context.Cause(ctx)
			}
			return 0, errors.New("the broker went away")
		}
		if now.Granted > 0 {
			return now.Granted, nil
		}
		// Each line costs the reader, so only progress is worth one.
		if said == 0 || now.Place < said {
			said = now.Place
			fmt.Fprintf(os.Stderr, "ob run: waiting for %d cores, number %d in the queue (%d of %d in use, short of %s)\n",
				now.Cores, now.Place, now.Used, now.Budget, now.Why)
		}
	}
}

// keep holds the turn while the command runs, and tells a restarted broker of it.
func (t *turn) keep(ctx context.Context, cores int) {
	t.ask["cores"], t.ask["started"] = cores, true
	for try := 0; try < 10; try++ {
		if t.resp != nil {
			var end station.Place
			_ = t.answer.Decode(&end) // blocks until the broker is gone
			if end.Granted > 0 {
				try = 0
				_ = t.answer.Decode(&end)
			}
			t.resp.Body.Close()
			t.resp = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
		_ = t.open(ctx)
	}
}

func runCommand(program string, command []string, cores int) int {
	env := os.Environ()
	if cores > 0 {
		env = capEnv(env, cores)
	} else {
		cores = max(1, runtime.NumCPU()/2)
	}
	for i := range command {
		command[i] = strings.ReplaceAll(command[i], "{cores}", strconv.Itoa(cores))
	}
	cmd := exec.Command(program)
	cmd.Args, cmd.Env = command, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	err := startTied(cmd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ob run: %v\n", err)
		return exitCannot
	}
	go func() {
		for s := range signals {
			_ = cmd.Process.Signal(s)
		}
	}()
	err = cmd.Wait()
	untie()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return fail(err)
	}
	return exitCode(cmd.ProcessState)
}

// capEnv lowers what the variables allow to cores; a lower value stays.
func capEnv(env []string, cores int) []string {
	for _, name := range cappedVars {
		if n, err := strconv.Atoi(os.Getenv(name)); err != nil || n <= 0 || n > cores {
			env = append(env, name+"="+strconv.Itoa(cores)) // the last one counts
		}
	}
	return env
}
