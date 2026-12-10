package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/vask-ai/vask/internal/daemon"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/version"
)

func main() {
	socketPath := flag.String("socket", "", "Unix domain socket path (default $XDG_RUNTIME_DIR/vask/vaskd.sock)")
	dataDir := flag.String("data-dir", "", "SQLite data directory (default $XDG_DATA_HOME/vask)")
	configDir := flag.String("config-dir", "", "Vault configuration directory (default $XDG_CONFIG_HOME/vask, or <data-dir>/config when --data-dir is set)")
	runnerBin := flag.String("runner-bin", "", "Path to vask-runner executable")
	allowDegraded := flag.Bool("allow-degraded-sandbox", false, "Allow degraded sandbox execution when kernel lacks Landlock/seccomp")
	ollamaBaseURL := flag.String("ollama-base-url", "", "Base URL for local Ollama discovery/API")
	openAIBaseURL := flag.String("openai-base-url", "", "Base URL for OpenAI-compatible provider")
	geminiBaseURL := flag.String("gemini-base-url", "", "Base URL for native Gemini provider")
	allowEnvFallback := flag.Bool("allow-env-fallback", false, "Allow supported provider API keys from the environment if missing in vault")
	webAddr := flag.String("web-addr", "", "Enable embedded Web UI HTTP/WebSocket gateway on address (e.g. 127.0.0.1:8787)")
	webAllowRemote := flag.Bool("web-allow-remote", false, "Allow binding --web-addr to non-loopback addresses (token auth still required)")
	showVersion := flag.Bool("version", false, "print vaskd version and exit")
	showHealth := flag.Bool("health", false, "print vaskd daemon health status and exit")
	flag.Parse()
	if flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "vaskd accepts flags only; see vaskd --help")
		os.Exit(2)
	}

	setFlags := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})

	if *showVersion {
		fmt.Println(version.FormatBinary("vaskd", ipc.ProtocolVersion))
		return
	}
	if *showHealth {
		fmt.Printf("ok vaskd=%s commit=%s ipc=%s\n", daemon.DaemonVersion, daemon.DaemonCommit, ipc.ProtocolVersion)
		return
	}

	resolvedConfigDir := *configDir
	if resolvedConfigDir == "" && *dataDir != "" {
		resolvedConfigDir = filepath.Join(*dataDir, "config")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	d, err := daemon.New(ctx, daemon.Config{
		SocketPath:           *socketPath,
		DataDir:              *dataDir,
		ConfigDir:            resolvedConfigDir,
		RunnerBin:            *runnerBin,
		AllowDegradedSandbox: *allowDegraded,
		OllamaBaseURL:        *ollamaBaseURL,
		OpenAIBaseURL:        *openAIBaseURL,
		GeminiBaseURL:        *geminiBaseURL,
		AllowEnvFallback:     *allowEnvFallback,
		WebAddr:              *webAddr,
		HasWebAddr:           setFlags["web-addr"],
		WebAllowRemote:       *webAllowRemote,
		HasWebAllowRemote:    setFlags["web-allow-remote"],
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "vaskd startup error: %v\n", err)
		os.Exit(1)
	}

	if err := d.ListenAndServe(); err != nil {
		_ = d.Close()
		fmt.Fprintf(os.Stderr, "vaskd server error: %v\n", err)
		os.Exit(1)
	}
	if err := d.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "vaskd shutdown warning: %v\n", err)
		os.Exit(1)
	}
}
