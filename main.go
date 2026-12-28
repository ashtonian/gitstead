package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/alecthomas/kong"
	"github.com/ashtonian/gitstead/internal/cmd"
	"github.com/ashtonian/gitstead/internal/gitenv"
	"github.com/ashtonian/pkg/config/kongprovider"
	"github.com/willabides/kongplete"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	// Before anything starts a child: under a git hook or `rebase --exec`
	// the environment names the caller's repository, and every git command
	// would follow it there.
	err := gitenv.Unset()
	if err != nil {
		fmt.Fprintln(os.Stderr, "gitstead:", err)
		os.Exit(1)
	}

	info, _ := debug.ReadBuildInfo()
	ver := cmd.Version(version, commit, date, info)
	cli := &cmd.CLI{}
	options := []kong.Option{
		kong.Name("gitstead"),
		kong.Description("Find, clone and keep in sync every repo you work on, then launch coding agents on them side by side."),
		kong.UsageOnError(),
		kong.Vars{
			"version": ver,
		},
	}
	// Under --json, stdout carries only the one document: help and usage go
	// to stderr, and help, which exits 0, is the document too. A shell asking
	// for completions passes its own arguments, so it is left alone.
	wantsJSON := cmd.WantsJSON(os.Args[1:]) && os.Getenv("COMP_LINE") == ""
	if wantsJSON {
		var help bytes.Buffer
		options = append(options,
			kong.Writers(io.MultiWriter(os.Stderr, &help), os.Stderr),
			kong.Exit(func(code int) {
				if code == 0 {
					cmd.HelpDocument(os.Stdout, help.String())
				}
				os.Exit(code)
			}))
	}
	parser := kong.Must(cli, options...)

	// Shell completion: handles `install-completions` and, when the shell sets
	// COMP_LINE, prints candidates and exits. Predictors complete repo keys,
	// tags, sets, and workspace names for fields tagged `predictor:"..."`.
	kongplete.Complete(parser, cmd.CompletionPredictors()...)

	ctx, err := parser.Parse(os.Args[1:])
	if err != nil && wantsJSON {
		cmd.UsageError(os.Stdout, err)
	}
	parser.FatalIfErrorf(err)

	// Cancel in-flight git/API operations on Ctrl-C / SIGTERM. The first signal
	// restores the default behavior, so a second one ends a stuck run.
	rootCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(rootCtx, stop)

	run := &cmd.Context{
		Config:     cli.Config,
		State:      cli.State,
		Verbose:    cli.Verbose,
		Quiet:      cli.Quiet,
		Flags:      kongprovider.New(ctx, cmd.ConfigFlags),
		VersionStr: ver,
		Ctx:        rootCtx,
		JSON:       cli.JSON,
	}
	if cli.JSON {
		// stdout carries only the result; what commands print for people
		// goes to stderr, as quietly as --quiet makes it.
		run.Out, os.Stdout = os.Stdout, os.Stderr
		run.Quiet = true
	}
	run.Logger() // before the command, so everything logs by config's log settings
	err = ctx.Run(run)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
	}
	cmd.SyncMuxyProjects(run)
	code := cmd.Conclude(run, err)
	if code != 0 {
		os.Exit(code)
	}
}
