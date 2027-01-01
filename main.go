package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/go-cli/tty"
	"github.com/adrianliechti/loop/app"
	"github.com/adrianliechti/loop/app/build"
	"github.com/adrianliechti/loop/app/connect"
	"github.com/adrianliechti/loop/app/docker"
	"github.com/adrianliechti/loop/app/run"
	"github.com/adrianliechti/loop/app/tunnel"
	remoterun "github.com/adrianliechti/loop/pkg/remote/run"

	"github.com/lmittmann/tint"
	"k8s.io/klog/v2"
)

// version is set by the linker on release builds.
var version string

// exitInterrupted is what a shell reports for a program ended by Ctrl+C.
const exitInterrupted = 130

func main() {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}

	// Sent when the terminal is closed, unless started with nohup. Without this,
	// pods and entries of the hosts file would be left behind.
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}

	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()

	// The first signal starts the cleanup. Stop listening then, so that a second
	// one ends the process in case the cluster does not respond anymore. Not at
	// once though: with "timeout" or "make", the same signal may arrive twice.
	context.AfterFunc(ctx, func() {
		time.Sleep(time.Second)
		stop()
	})

	initLogger(ctx)

	err := initApp().Run(ctx, os.Args)

	if err == nil {
		return
	}

	// The container has already told what went wrong.
	if exit, ok := errors.AsType[*remoterun.ExitError](err); ok {
		os.Exit(exit.Code)
	}

	if errors.Is(err, cli.ErrUserAborted) || ctx.Err() != nil && errors.Is(err, context.Canceled) {
		os.Exit(exitInterrupted)
	}

	cli.Fatal(err)
}

func initLogger(ctx context.Context) {
	logger := slog.New(tint.NewTextHandler(os.Stderr, &tint.Options{Level: slog.LevelInfo, TimeFormat: time.Kitchen, NoColor: !tty.IsTerminal(os.Stderr) || os.Getenv("NO_COLOR") != ""}))

	slog.SetDefault(logger)

	// Used by the Kubernetes client
	klog.SetSlogLogger(slog.New(&clientHandler{logger.Handler(), ctx}))
}

// clientHandler drops what the Kubernetes client logs during shutdown, which is
// nothing but complaints about the connections we have closed.
type clientHandler struct {
	slog.Handler

	ctx context.Context
}

func (h *clientHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.ctx.Err() == nil && h.Handler.Enabled(ctx, level)
}

// Handle has to check as well, because klog writes errors without asking.
func (h *clientHandler) Handle(ctx context.Context, record slog.Record) error {
	if h.ctx.Err() != nil {
		return nil
	}

	return h.Handler.Handle(ctx, record)
}

func (h *clientHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &clientHandler{h.Handler.WithAttrs(attrs), h.ctx}
}

func (h *clientHandler) WithGroup(name string) slog.Handler {
	return &clientHandler{h.Handler.WithGroup(name), h.ctx}
}

func initApp() cli.Command {
	return cli.Command{
		Name:  "loop",
		Usage: "Loop",

		Suggest: true,
		Version: appVersion(),

		HideHelpCommand:       true,
		EnableShellCompletion: true,

		Flags: []cli.Flag{
			app.KubeconfigFlag,
			app.ContextFlag,
		},

		Commands: []*cli.Command{
			connect.Command,
			tunnel.Command,

			run.Command,

			build.Command,
			docker.Command,
		},
	}
}

// appVersion falls back to what "go install" and "go build" record.
func appVersion() string {
	if version != "" {
		return version
	}

	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}

	return "dev"
}
