package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"k8s.io/klog/v2"
)

// None of these get as far as to talk to a cluster.
func TestInvalidArguments(t *testing.T) {
	t.Setenv("KUBECONFIG", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("LOOP_REGISTRY_USERNAME", "")
	t.Setenv("LOOP_REGISTRY_PASSWORD", "")

	for args, want := range map[string]string{
		"run":                             "argument",
		"run -p 80 alpine":                "source:target",
		"run alpine":                      "no kubeconfig found",
		"run -n a alpine -- -x --port":    "no kubeconfig found",
		"build":                           "image",
		"build --image a b c":             "argument",
		"build --image A!":                "invalid image",
		"tunnel":                          "argument",
		"tunnel web":                      "web",
		"tunnel --container a web:80":     "--pod",
		"tunnel web:80":                   "no kubeconfig found",
		"docker connect":                  "no kubeconfig found",
		"docker connect a b":              "argument",
		"docker create a --memory x":      "memory",
		"docker delete a b":               "argument",
		"--kubeconfig /nope/x run alpine": "nope",
		"connect a":                       "argument",
		"nope":                            "nope",
	} {
		err := initApp().Run(t.Context(), append([]string{"loop"}, strings.Fields(args)...))

		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("loop %s: got %v, want it to mention %q", args, err, want)
		}
	}
}

func TestVersion(t *testing.T) {
	if appVersion() == "" {
		t.Error("no version")
	}

	version = "1.2.3"
	defer func() { version = "" }()

	if got := appVersion(); got != "1.2.3" {
		t.Errorf("got %q", got)
	}
}

func TestClientHandler(t *testing.T) {
	var buf bytes.Buffer

	ctx, cancel := context.WithCancel(t.Context())

	klog.SetSlogLogger(slog.New(&clientHandler{slog.NewTextHandler(&buf, nil), ctx}))
	defer klog.ClearLogger()

	// The way the client reports a connection that was closed
	report := func(message string) {
		logger := klog.Background().WithName("g").WithValues("a", 1)
		logger.Error(nil, message)
		logger.Info(message)
	}

	report("before")
	cancel()
	report("after")

	if got := buf.String(); !strings.Contains(got, "before") || strings.Contains(got, "after") {
		t.Errorf("got %q", got)
	}
}
