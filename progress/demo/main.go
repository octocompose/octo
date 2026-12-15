// Command demo exercises octo/progress modes, layouts, leveled logs, and external input/subprocesses.
package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/octocompose/octo/progress"
)

func main() {
	cmd := &cli.Command{
		Name:  "progress-demo",
		Usage: "Exercise octo/progress modes, trees, bars, logs, and external commands/input",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "mode",
				Aliases: []string{"m"},
				Value:   "auto",
				Usage:   "Progress mode: auto, plain, json, quiet",
			},
			&cli.BoolFlag{
				Name:  "no-color",
				Usage: "Disable ANSI colors and unicode glyphs (forces pure ASCII)",
			},
			&cli.StringFlag{
				Name:    "scenario",
				Aliases: []string{"s"},
				Value:   "all",
				Usage:   "Scenario: all, bars, tree, suspend, stdin",
			},
			&cli.StringFlag{
				Name:    "exec",
				Aliases: []string{"e"},
				Usage:   "External shell command to run inside Suspend/Unsuspend (direct TTY passthrough)",
			},
			&cli.StringFlag{
				Name:  "pipe-exec",
				Usage: "External shell command whose output streams into a child task status",
			},
			&cli.BoolFlag{
				Name:  "stdin",
				Usage: "Read external lines from stdin concurrently (formats: 'id status text', '!warn msg', '!err msg', '!info msg', or raw log line)",
			},
			&cli.DurationFlag{
				Name:  "speed",
				Value: 150 * time.Millisecond,
				Usage: "Delay per animation step",
			},
			&cli.BoolFlag{
				Name:  "fail",
				Usage: "End a task in Error status and finish with Done(false)",
			},
		},
		Action: runDemo,
	}

	err := cmd.Run(context.Background(), os.Args)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func runDemo(ctx context.Context, cmd *cli.Command) error {
	out := os.Stderr
	mode := cmd.String("mode")
	noColor := cmd.Bool("no-color")
	scenario := cmd.String("scenario")
	execCmd := cmd.String("exec")
	pipeCmd := cmd.String("pipe-exec")
	readStdin := cmd.Bool("stdin") || scenario == "stdin"
	step := cmd.Duration("speed")
	fail := cmd.Bool("fail")

	var opts []progress.Option
	if noColor {
		opts = append(opts, progress.WithNoColor(true))
	}

	var p progress.Processor
	switch mode {
	case "auto":
		p = progress.Auto(out, opts...)
	case "plain":
		p = progress.Plain(out)
	case "json":
		p = progress.JSON(out)
	case "quiet":
		p = progress.Quiet(out)
	default:
		return fmt.Errorf("unknown --mode %q (expected auto, plain, json, quiet)", mode)
	}

	p.Start(ctx, "demo/"+scenario)
	ok := !fail
	defer func() {
		p.Done(ok)
	}()

	var stdinWG sync.WaitGroup
	if readStdin {
		stdinWG.Add(1)
		go func() {
			defer stdinWG.Done()
			feedStdin(p, os.Stdin)
		}()
	}

	var runErr error
	switch scenario {
	case "all":
		runErr = runAll(ctx, p, out, step, execCmd, pipeCmd, fail)
	case "bars":
		runBars(p, step)
	case "tree":
		runTree(p, step, fail)
	case "suspend":
		runErr = runSuspend(ctx, p, out, step, execCmd)
	case "stdin":
		p.On(progress.Event{ID: "stdin", Text: "Waiting for stdin lines (EOF to finish)", Status: progress.Working})
		stdinWG.Wait()
		p.On(progress.Event{ID: "stdin", Text: "EOF reached", Status: progress.Done})
		return nil
	default:
		ok = false
		return fmt.Errorf("unknown --scenario %q (expected all, bars, tree, suspend, stdin)", scenario)
	}

	if readStdin {
		stdinWG.Wait()
	}
	if runErr != nil {
		ok = false
		return runErr
	}

	return nil
}

func runAll(ctx context.Context, p progress.Processor, out io.Writer, step time.Duration, execCmd string, pipeCmd string, fail bool) error {
	runBars(p, step)
	p.Print(progress.LevelInfo, "info: preflight checks complete")
	p.Print(progress.LevelWarn, "warning: mariadb tag v12 is deprecated; bind v13")

	// Simulate slog / partial writes through Writer().
	_, _ = p.Writer().Write([]byte("slog: checking "))
	time.Sleep(step)
	_, _ = p.Writer().Write([]byte("remote cache...\n"))

	runTree(p, step, fail)

	if pipeCmd != "" {
		err := runPipedExec(ctx, p, pipeCmd)
		if err != nil {
			return err
		}
	}

	err := runSuspend(ctx, p, out, step, execCmd)
	if err != nil {
		return err
	}

	if fail {
		p.Print(progress.LevelError, "error: simulated failure requested via --fail")
	}

	return nil
}

func runBars(p progress.Processor, step time.Duration) {
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := int64(0); i <= 100; i += 20 {
			p.On(progress.Event{
				ID:      "docker.io/library/mariadb:13",
				Text:    "Pulling",
				Details: fmt.Sprintf("%d/100 MB", i),
				Status:  progress.Working,
				Current: i,
				Total:   100,
			})
			time.Sleep(step)
		}
		p.On(progress.Event{ID: "docker.io/library/mariadb:13", Text: "Pulled", Status: progress.Done})
	}()

	go func() {
		defer wg.Done()
		for pct := 0; pct <= 100; pct += 25 {
			p.On(progress.Event{
				ID:         "ghcr.io/octocompose/pdns:5.1.5",
				Text:       "Extracting",
				Status:     progress.Working,
				Percent:    pct,
				HasPercent: true,
			})
			time.Sleep(step)
		}
		p.On(progress.Event{ID: "ghcr.io/octocompose/pdns:5.1.5", Text: "Ready", Status: progress.Done})
	}()

	wg.Wait()
}

func runTree(p progress.Processor, step time.Duration, fail bool) {
	p.On(progress.Event{ID: "upgrade/pdns", Text: "Upgrading v5.1.4 -> v5.1.5", Status: progress.Working})
	time.Sleep(step)

	p.On(progress.Event{ID: "preflight", ParentID: "upgrade/pdns", Text: "Rendering CUE", Status: progress.Working})
	time.Sleep(step)
	p.On(progress.Event{ID: "preflight", ParentID: "upgrade/pdns", Text: "Valid", Status: progress.Done})

	p.On(progress.Event{ID: "backup", ParentID: "upgrade/pdns", Text: "Snapshotting volumes", Status: progress.Working})
	time.Sleep(step)
	p.On(progress.Event{ID: "backup", ParentID: "upgrade/pdns", Text: "Skipped (no backup ext)", Status: progress.Warning})

	p.On(progress.Event{ID: "migrate", ParentID: "upgrade/pdns", Text: "Running pre-upgrade", Status: progress.Working})
	time.Sleep(step)

	if fail {
		p.On(progress.Event{ID: "migrate", ParentID: "upgrade/pdns", Text: "Exit code 1", Status: progress.Error})
		p.On(progress.Event{ID: "upgrade/pdns", Text: "Rolled back", Status: progress.Error})
		return
	}

	p.On(progress.Event{ID: "migrate", ParentID: "upgrade/pdns", Text: "Migrated", Status: progress.Done})
	p.On(progress.Event{ID: "upgrade/pdns", Text: "Upgraded to v5.1.5/r1", Status: progress.Done})
}

func runSuspend(ctx context.Context, p progress.Processor, out io.Writer, step time.Duration, execCmd string) error {
	p.On(progress.Event{ID: "external-builder", Text: "Waiting for builder", Status: progress.Working})
	time.Sleep(step)

	p.Suspend()
	defer p.Unsuspend()

	if execCmd != "" {
		c := exec.CommandContext(ctx, "sh", "-c", execCmd) //nolint:gosec // demo intentionally runs user-supplied command
		c.Stdin = os.Stdin
		c.Stdout = out
		c.Stderr = out
		err := c.Run()
		if err != nil {
			p.On(progress.Event{ID: "external-builder", Text: "Builder failed", Details: err.Error(), Status: progress.Error})
			return err
		}
	} else {
		for i := 1; i <= 3; i++ {
			_, _ = fmt.Fprintf(out, "[external-builder] step %d/3 compiling layer...\n", i)
			time.Sleep(step)
		}
	}

	p.On(progress.Event{ID: "external-builder", Text: "Built", Status: progress.Done})
	return nil
}

func runPipedExec(ctx context.Context, p progress.Processor, pipeCmd string) error {
	p.On(progress.Event{ID: "builder", Text: "Building", Status: progress.Working})
	p.On(progress.Event{ID: "builder/output", ParentID: "builder", Text: "Starting", Status: progress.Working})

	c := exec.CommandContext(ctx, "sh", "-c", pipeCmd) //nolint:gosec // demo intentionally runs user-supplied command
	pr, pw := io.Pipe()
	c.Stdout = pw
	c.Stderr = pw

	err := c.Start()
	if err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return err
	}

	doneRead := make(chan struct{})
	go func() {
		defer close(doneRead)
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line != "" {
				p.On(progress.Event{ID: "builder/output", ParentID: "builder", Text: line, Status: progress.Working})
			}
		}
	}()

	waitErr := c.Wait()
	_ = pw.Close()
	<-doneRead
	_ = pr.Close()

	if waitErr != nil {
		p.On(progress.Event{ID: "builder/output", ParentID: "builder", Text: waitErr.Error(), Status: progress.Error})
		p.On(progress.Event{ID: "builder", Text: "Failed", Status: progress.Error})
		return waitErr
	}

	p.On(progress.Event{ID: "builder/output", ParentID: "builder", Text: "Done", Status: progress.Done})
	p.On(progress.Event{ID: "builder", Text: "Built", Status: progress.Done})
	return nil
}

func feedStdin(p progress.Processor, r io.Reader) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "!info "):
			p.Print(progress.LevelInfo, strings.TrimPrefix(line, "!info "))
		case strings.HasPrefix(line, "!warn "):
			p.Print(progress.LevelWarn, strings.TrimPrefix(line, "!warn "))
		case strings.HasPrefix(line, "!err "):
			p.Print(progress.LevelError, strings.TrimPrefix(line, "!err "))
		default:
			parts := strings.SplitN(line, " ", 3)
			if len(parts) >= 2 {
				st, ok := parseStatus(parts[1])
				if ok {
					text := ""
					if len(parts) == 3 {
						text = parts[2]
					}
					p.On(progress.Event{ID: parts[0], Status: st, Text: text})
					continue
				}
			}
			_, _ = p.Writer().Write([]byte(line + "\n"))
		}
	}
}

func parseStatus(s string) (progress.Status, bool) {
	switch strings.ToLower(s) {
	case "working":
		return progress.Working, true
	case "done":
		return progress.Done, true
	case "warn", "warning":
		return progress.Warning, true
	case "err", "error":
		return progress.Error, true
	default:
		return progress.Working, false
	}
}
