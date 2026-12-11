// Command dscd connects to a DSC alarm panel through an IT-100 module,
// tracks its state, and runs hooks on its events.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/daemon"
	"github.com/adamroach/go-dsc/internal/logging"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v3"
)

func main() {
	if err := newRootCmd().Execute(); err != nil {
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	var configPath string
	root := &cobra.Command{
		Use:   "dscd",
		Short: "Connect a DSC alarm panel to your network through an IT-100",
		Long: `dscd talks to a DSC PowerSeries panel through an IT-100 integration module,
tracks the state of its zones and partitions, and runs hooks on its events.

Configuration comes from a YAML file (--config, or dscd.yaml in the working
directory, $XDG_CONFIG_HOME/dscd or /etc/dscd), overridden by DSC_* environment
variables (serial.device is DSC_SERIAL_DEVICE), overridden by flags.
See configs/dscd.example.yaml.`,
		SilenceUsage: true,
	}
	root.PersistentFlags().StringVarP(&configPath, "config", "c", "", "config file")
	root.PersistentFlags().String("log-level", "", "log level: debug, info, warn, error")
	root.PersistentFlags().String("log-format", "", "log format: json or console")

	load := func(cmd *cobra.Command) (*config.Config, error) {
		return config.Load(configPath, cmd.Flags())
	}
	root.AddCommand(newServeCmd(load, &configPath), newConfigCmd(load, &configPath), newVersionCmd())
	return root
}

type loader func(*cobra.Command) (*config.Config, error)

func newServeCmd(load loader, configPath *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the daemon",
		Long: `Run the daemon until interrupted. SIGHUP reloads the configuration: names,
access codes, hooks and the log level change at once; other changes need a
restart.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := load(cmd)
			if err != nil {
				return err
			}
			log, level, err := logging.New(cfg.Log.Level, cfg.Log.Format)
			if err != nil {
				return err
			}
			defer log.Sync()
			if f := config.File(*configPath); f != "" {
				log.Info("loaded configuration", zap.String("file", f))
			}

			d, err := daemon.New(cfg, daemon.Options{Log: log, Level: level, Version: buildVersion()})
			if err != nil {
				return err
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			go reloadOnHUP(ctx, log, d, func() (*config.Config, error) { return load(cmd) })
			return d.Run(ctx)
		},
	}
	cmd.Flags().String("device", "", "IT-100 serial port (serial.device)")
	cmd.Flags().Int("baud", 0, "IT-100 speed (serial.baud)")
	cmd.Flags().String("address", "", "IT-100 network bridge host:port, instead of --device (tcp.address)")
	cmd.Flags().String("listen", "", `HTTP API and dashboard address; "" turns it off (http.listen)`)
	cmd.Flags().String("grpc-listen", "", `gRPC API address; "" turns it off (grpc.listen)`)
	return cmd
}

func reloadOnHUP(ctx context.Context, log *zap.Logger, d *daemon.Daemon, load func() (*config.Config, error)) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			cfg, err := load()
			if err != nil {
				log.Error("reloading configuration; keeping the old one", zap.Error(err))
				continue
			}
			d.Reload(cfg)
		}
	}
}

func newConfigCmd(load loader, configPath *string) *cobra.Command {
	cmd := &cobra.Command{Use: "config", Short: "Check or show the configuration"}
	validate := &cobra.Command{
		Use:   "validate",
		Short: "Check the configuration and report every problem",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := load(cmd); err != nil {
				return err
			}
			src := config.File(*configPath)
			if src == "" {
				src = "defaults and environment"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "configuration OK (%s)\n", src)
			return nil
		},
	}
	printCmd := &cobra.Command{
		Use:   "print",
		Short: "Print the effective configuration, with secrets redacted",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := load(cmd)
			if err != nil {
				return err
			}
			return printYAML(cmd.OutOrStdout(), cfg.Redacted().Map())
		},
	}
	for _, c := range []*cobra.Command{validate, printCmd} {
		c.Flags().String("device", "", "IT-100 serial port (serial.device)")
		c.Flags().Int("baud", 0, "IT-100 speed (serial.baud)")
		c.Flags().String("address", "", "IT-100 network bridge host:port (tcp.address)")
	}
	cmd.AddCommand(validate, printCmd)
	return cmd
}

func printYAML(w io.Writer, v any) error {
	enc := yaml.NewEncoder(w)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		return err
	}
	return enc.Close()
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "dscd %s\n", buildVersion())
		},
	}
}

// buildVersion is the module version and VCS revision from the build info.
func buildVersion() string {
	version, rev := "(unknown)", ""
	if bi, ok := debug.ReadBuildInfo(); ok {
		version = bi.Main.Version
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" {
				rev = " " + s.Value
			}
		}
	}
	return version + rev
}
