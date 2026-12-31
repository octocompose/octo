// Package main provides the octo-git-verify pre-receive and CI verifier.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	octogit "github.com/octocompose/octo/git"
)

var version = "dev"

func main() {
	err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "octo-git-verify: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	fs := flag.NewFlagSet("octo-git-verify", flag.ContinueOnError)
	fs.SetOutput(stderr)

	defaultDir := os.Getenv("GIT_DIR")
	if defaultDir == "" {
		defaultDir = "."
	}

	dir := fs.String("dir", defaultDir, "Git repository directory (working tree or bare)")
	prefix := fs.String("prefix", "", "Module root prefix inside the repository")
	skew := fs.Duration("skew", 5*time.Minute, "Maximum allowed commit timestamp skew (0 disables)")
	allowDelete := fs.Bool("allow-delete", false, "Allow ref deletion")
	showVersion := fs.Bool("version", false, "Print version and exit")

	err := fs.Parse(args)
	if err != nil {
		return err
	}
	if *showVersion {
		_, err = fmt.Fprintf(stdout, "octo-git-verify %s\n", version)
		return err
	}

	scanner := bufio.NewScanner(stdin)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return fmt.Errorf("line %d: expected '<oldRev> <newRev> <ref>', got %q", lineNum, line)
		}
		oldRev, newRev, ref := fields[0], fields[1], fields[2]

		if newRev == octogit.ZeroSHA {
			if *allowDelete {
				continue
			}

			return fmt.Errorf("ref %s: deletion is not allowed", ref)
		}

		cfg := octogit.Config{
			Dir:    *dir,
			Prefix: *prefix,
			Skew:   *skew,
		}
		if oldRev != octogit.ZeroSHA {
			pin, err := octogit.LoadPinHash(ctx, cfg, oldRev)
			if err != nil {
				return fmt.Errorf("ref %s: loading pin at %s: %w", ref, oldRev, err)
			}
			cfg.Pin = pin
		} else {
			err = octogit.CheckSharedRoot(ctx, *dir, newRev)
			if err != nil {
				return fmt.Errorf("ref %s: %w", ref, err)
			}
		}

		_, err = octogit.Verify(ctx, cfg, oldRev, newRev)
		if err != nil {
			return fmt.Errorf("ref %s: %w", ref, err)
		}
	}

	return scanner.Err()
}
