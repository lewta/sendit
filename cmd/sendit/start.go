package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lewta/sendit/internal/config"
	"github.com/lewta/sendit/internal/engine"
	"github.com/lewta/sendit/internal/metrics"
	"github.com/lewta/sendit/internal/pidfile"
	"github.com/lewta/sendit/internal/tui"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
)

// --- start ---

func runTUI(
	ctx context.Context,
	runEngine func(context.Context),
	runUI func(context.Context) error,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	engineDone := make(chan struct{})
	go func() {
		defer close(engineDone)
		runEngine(ctx)
	}()

	uiErr := runUI(ctx)
	cancel()
	<-engineDone
	return uiErr
}

func startCmd() *cobra.Command {
	var policyFlags configPolicyFlags
	var (
		cfgPath     string
		foreground  bool
		logLevel    string
		dryRun      bool
		capturePath string
		duration    time.Duration
		tuiFlag     bool
	)

	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start the traffic generator",
		Long: `Start the traffic generator engine.

Targets can be defined inline in the config YAML under 'targets:',
loaded from a plain-text file via 'targets_file:', or both combined.

Configs are trusted operator input by default. --config-trust=restricted
selects an operator-granted policy; YAML capability_requests only narrow it.
SIGHUP retains the last accepted ceiling and cannot restore removed grants.
Restricted mode enforces configured secondary reads, auth environment names,
local result/PCAP outputs, and the operator-owned per-user PID path. It is not
a process sandbox or a general target network allow-list; review the remaining
boundaries in the security docs.

targets_file format (one entry per line):
  <url> <type> [weight]

  url     Full URL (https://, wss://) or bare hostname for dns targets
  type    http | browser | dns | websocket | grpc | sftp
  weight  Optional positive integer (default: target_defaults.weight)
  #       Lines beginning with '#' and blank lines are ignored

Example targets_file:
  https://example.com  http  5
  example.com          dns

Default field values for file-loaded targets (method, timeout, resolver,
etc.) are configured under 'target_defaults:' in the YAML.

HTTP targets support http.http_version: 0 (automatic), 1 (HTTP/1.1), or
2 (HTTPS-only HTTP/2, without HTTP/1 fallback). Dry-run shows configured
policy; debug logs and JSONL http_protocol report the actual response.

SFTP connection setup (SSH handshake and SFTP startup) honors sftp.timeout_s
and shutdown cancellation; both map to status 504.

CSV and JSONL output remove URL userinfo and omit associated error text.
Other URL data, bodies, messages, metadata, and logs are not redacted.

Targets may define 'vars' candidate lists and 'vars_file' mappings to
newline-delimited files. {{uuid}}, {{timestamp}}, {{seq}}, and custom
{{name}} values expand per request in URLs, HTTP/gRPC bodies, and WebSocket
send messages. Relative vars_file paths use the config file's directory.

On SIGINT, SIGTERM, duration expiry, or TUI quit, sendit stops dispatch,
waits for in-flight workers to exit, and flushes output before returning.
Active network requests receive the canceled context and may abort.

Send SIGHUP to reload the config without restarting. Targets, rate limits,
backoff, and pacing are updated atomically with no dropped requests. Changes
to output settings, pacing mode, or resource limits (workers, cpu, memory)
require a restart.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			operatorAccess, err := policyFlags.build(cmd)
			if err != nil {
				return err
			}
			var loadOptions []config.LoadOption
			if capturePath != "" {
				loadOptions = append(loadOptions, config.WithPCAPOverride(capturePath))
			}
			cfg, err := config.LoadWithPolicy(cfgPath, operatorAccess, loadOptions...)
			if err != nil {
				return err
			}

			// burst mode requires --duration so runs are always time-bounded.
			if cfg.Pacing.Mode == "burst" && duration == 0 {
				return fmt.Errorf("--duration is required when pacing.mode is burst (e.g. --duration 5m)")
			}
			if err := reportConfigPolicy(cmd, cfg, dryRun); err != nil {
				return err
			}

			if dryRun {
				return printDryRun(cfgPath, cfg, duration)
			}

			// CLI flag overrides config log level.
			lvl := cfg.Daemon.LogLevel
			if logLevel != "" {
				lvl = logLevel
			}
			initLogger(lvl, cfg.Daemon.LogFormat)

			if !foreground {
				if cfg.Daemon.PIDFile == "" {
					cfg.Daemon.PIDFile, err = pidfile.DefaultPath()
					if err != nil {
						return err
					}
				}
				pidOwner, err := pidfile.Acquire(cfg.Daemon.PIDFile)
				if err != nil {
					return fmt.Errorf("acquiring PID file %s: %w", cfg.Daemon.PIDFile, err)
				}
				defer func() {
					if err := pidOwner.Close(); err != nil {
						log.Error().Err(err).Msg("cleaning up PID file")
					}
				}()
			}

			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			// If --duration is set, wrap the context so the engine auto-stops.
			if duration > 0 {
				var durationCancel context.CancelFunc
				ctx, durationCancel = context.WithTimeout(ctx, duration)
				defer durationCancel()
				log.Info().Dur("duration", duration).Msg("run will auto-stop after duration")
			}

			var m *metrics.Metrics
			if cfg.Metrics.Enabled {
				m = metrics.New()
				go m.ServeHTTP(ctx, cfg.Metrics.BindAddress, cfg.Metrics.PrometheusPort)
			} else {
				m = metrics.Noop()
			}

			eng, err := engine.New(cfg, m)
			if err != nil {
				return fmt.Errorf("creating engine: %w", err)
			}

			// Hot-reload on SIGHUP.
			reloadOptions := append([]config.LoadOption(nil), loadOptions...)
			reloadOptions = append(reloadOptions, config.WithActiveOutput(cfg.Output))
			sighupCh := make(chan os.Signal, 1)
			signal.Notify(sighupCh, syscall.SIGHUP)
			go func() {
				currentAccess := cfg.Access()
				for {
					select {
					case <-ctx.Done():
						signal.Stop(sighupCh)
						return
					case <-sighupCh:
						log.Info().Str("config", cfgPath).Msg("SIGHUP received, reloading config")
						nextAccess, err := reloadConfig(cfgPath, currentAccess, eng.Reload, reloadOptions...)
						if err != nil {
							log.Error().Err(err).Msg("hot-reload: replacement rejected, keeping current")
							continue
						}
						currentAccess = nextAccess
					}
				}
			}()

			if tuiFlag {
				fi, err := os.Stdout.Stat()
				isTerminal := err == nil && (fi.Mode()&os.ModeCharDevice) != 0
				if isTerminal {
					zerolog.SetGlobalLevel(zerolog.Disabled)
					st := tui.NewState()
					eng.SetObserver(st.Record)
					return runTUI(ctx, eng.Run, func(ctx context.Context) error {
						return tui.Run(ctx, st, cfg)
					})
				}
				log.Warn().Msg("--tui: stdout is not a terminal, falling back to plain output")
			}

			eng.Run(ctx)
			return nil
		},
	}

	cmd.Flags().StringVarP(&cfgPath, "config", "c", "config/example.yaml", "Path to YAML config file")
	cmd.Flags().BoolVar(&foreground, "foreground", false, "Skip writing the PID file (process always runs in foreground)")
	cmd.Flags().StringVar(&logLevel, "log-level", "", "Override log level (debug|info|warn|error)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print config summary with non-printable path and URL characters escaped, without sending traffic")
	cmd.Flags().StringVar(&capturePath, "capture", "", "Write a synthetic PCAP file while running (e.g. capture.pcap); finalised on clean shutdown")
	cmd.Flags().DurationVar(&duration, "duration", 0, "Auto-stop after this wall-clock duration (e.g. 5m, 30s); required when pacing.mode is burst")
	cmd.Flags().BoolVar(&tuiFlag, "tui", false, "Enable the terminal UI (requires a TTY; warns and falls back to plain output otherwise)")
	policyFlags.register(cmd)

	return cmd
}
