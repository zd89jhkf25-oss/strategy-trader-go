// Command strategy-trader is the desktop client for the strategy data
// service. Run with no arguments it starts the local web UI; subcommands
// cover setup, connectivity self-check, headless running and emergencies.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/app"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/config"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/gui"
)

const version = "0.1.0"

func main() {
	fs := flag.NewFlagSet("strategy-trader", flag.ContinueOnError)
	headless := fs.Bool("headless", false, "start the UI server without opening a browser (gui mode)")
	showVersion := fs.Bool("version", false, "print version")
	guiCfg := fs.String("config", "config.yaml", "config file path (put -config after the subcommand for init/test/run/status/flatten)")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	if *showVersion {
		fmt.Println("strategy-trader", version)
		return
	}

	cmd := "gui"
	var cmdArgs []string
	if fs.NArg() > 0 {
		cmd = fs.Arg(0)
		cmdArgs = fs.Args()[1:]
	}
	var err error
	switch cmd {
	case "gui":
		err = runGUI(*guiCfg, *headless)
	case "init":
		err = cmdInit(newCmdFlags("init", &cmdArgs))
	case "test":
		err = cmdTest(newCmdFlags("test", &cmdArgs))
	case "run":
		err = cmdRun(newCmdFlags("run", &cmdArgs))
	case "status":
		err = cmdStatus(newCmdFlags("status", &cmdArgs))
	case "flatten":
		err = cmdFlatten(newCmdFlags("flatten", &cmdArgs))
	default:
		err = fmt.Errorf("unknown command %q (supported: init, test, run, status, flatten)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// cmdFlags owns the per-subcommand flag set; every subcommand accepts
// -config so the path can follow the subcommand name.
type cmdFlags struct {
	fs      *flag.FlagSet
	cfgPath *string
	yes     *bool
	args    *[]string
}

func newCmdFlags(name string, args *[]string) *cmdFlags {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	cfg := fs.String("config", "config.yaml", "config file path")
	yes := fs.Bool("yes", false, "skip the confirmation prompt (flatten)")
	return &cmdFlags{fs: fs, cfgPath: cfg, yes: yes, args: args}
}

func (c *cmdFlags) parse() error { return c.fs.Parse(*c.args) }
func (c *cmdFlags) path() string { return *c.cfgPath }

func logPathFor(cfgPath string) string {
	return filepath.Join(filepath.Dir(cfgPath), "strategy-trader.log")
}

func loadRequired(cfgPath string) (*config.Config, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("config: %w (run `strategy-trader init` and edit %s)", err, cfgPath)
	}
	return cfg, nil
}

func runGUI(cfgPath string, headless bool) error {
	ring := app.NewLogRing(500)
	app.SetupLogging(ring, logPathFor(cfgPath))
	srv, err := gui.New(cfgPath, ring)
	if err != nil {
		return err
	}
	if headless {
		fmt.Println(srv.URL())
	}
	slog.Info("strategy-trader UI ready", "version", version, "url", srv.URL())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		fmt.Println("shutting down")
		srv.RequestShutdown()
	}()
	return srv.Start(headless)
}

func cmdInit(cf *cmdFlags) error {
	if err := cf.parse(); err != nil {
		return err
	}
	cfgPath := cf.path()
	if _, err := os.Stat(cfgPath); err == nil {
		fmt.Printf("config already exists: %s\n", cfgPath)
		return nil
	}
	if err := config.WriteExample(cfgPath); err != nil {
		return err
	}
	fmt.Printf("created %s\n\nNext steps:\n", cfgPath)
	fmt.Println("  1. edit the ⚠️ fields (service address, token, exchange keys)")
	fmt.Println("  2. strategy-trader test      # verify everything connects")
	fmt.Println("  3. strategy-trader           # start the UI (dry-run first!)")
	return nil
}

func cmdTest(cf *cmdFlags) error {
	if err := cf.parse(); err != nil {
		return err
	}
	cfgPath := cf.path()
	ring := app.NewLogRing(100)
	app.SetupLogging(ring, "")
	cfg, err := loadRequired(cfgPath)
	if err != nil {
		return err
	}
	rt, err := app.New(cfgPath, cfg, ring)
	if err != nil {
		return err
	}
	defer rt.Close()
	fmt.Printf("server:    %s\n", cfg.Server.BaseURL)
	fmt.Printf("strategy:  %s\n", cfg.Strategy)
	fmt.Printf("exchange:  %s\n", cfg.Exchange.Name)
	fmt.Printf("mode:      %s%s\n", cfg.Trading.Mode, dryRunNote(cfg))
	fmt.Println()
	res := rt.Verify(context.Background())
	for _, s := range res.Steps {
		mark := "PASS"
		if !s.OK {
			mark = "FAIL"
		}
		fmt.Printf("  [%s] %-16s %s\n", mark, s.Name, s.Detail)
	}
	fmt.Println()
	if res.OK {
		fmt.Println("all checks passed — you are ready to run (start with dry_run: true)")
		return nil
	}
	return fmt.Errorf("some checks failed — fix the fields above and retry")
}

func dryRunNote(cfg *config.Config) string {
	if cfg.Trading.DryRun {
		return " (dry-run)"
	}
	return ""
}

func cmdRun(cf *cmdFlags) error {
	if err := cf.parse(); err != nil {
		return err
	}
	cfgPath := cf.path()
	ring := app.NewLogRing(500)
	app.SetupLogging(ring, logPathFor(cfgPath))
	cfg, err := loadRequired(cfgPath)
	if err != nil {
		return err
	}
	rt, err := app.New(cfgPath, cfg, ring)
	if err != nil {
		return err
	}
	defer rt.Close()
	if err := rt.Start(); err != nil {
		return err
	}
	slog.Info("trader running", "strategy", cfg.Strategy, "exchange", cfg.Exchange.Name, "dry_run", cfg.Trading.DryRun, "state_dir", rt.StateDir())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	fmt.Println("shutting down")
	rt.Stop()
	return nil
}

func cmdStatus(cf *cmdFlags) error {
	if err := cf.parse(); err != nil {
		return err
	}
	cfgPath := cf.path()
	ring := app.NewLogRing(100)
	app.SetupLogging(ring, "")
	cfg, err := loadRequired(cfgPath)
	if err != nil {
		return err
	}
	rt, err := app.New(cfgPath, cfg, ring)
	if err != nil {
		return err
	}
	defer rt.Close()
	snap := rt.Snapshot(context.Background())
	fmt.Printf("strategy:  %s @ %s\n", cfg.Strategy, cfg.Exchange.Name)
	fmt.Printf("status:    %s%s\n", snap.Status, dryRunNote(cfg))
	fmt.Printf("seq:       %d\n", snap.AppliedSeq)
	if snap.BarCloseTime != nil {
		fmt.Printf("bar:       %s\n", snap.BarCloseTime.Local().Format("2006-01-02 15:04 MST"))
	}
	if snap.ExpiresAt != nil {
		fmt.Printf("expires:   %s\n", snap.ExpiresAt.Local().Format("2006-01-02"))
	}
	if snap.Equity != nil {
		fmt.Printf("equity:    %s USDT\n", *snap.Equity)
	}
	fmt.Println("targets:")
	for _, t := range snap.Targets {
		fmt.Printf("  %-12s pos=%-2d weight=%.4f\n", t.Symbol, t.TargetPos, t.Weight)
	}
	if len(snap.Targets) == 0 {
		fmt.Println("  (none yet)")
	}
	fmt.Println("positions:")
	if len(snap.Positions) == 0 {
		fmt.Println("  (flat)")
	}
	for _, p := range snap.Positions {
		fmt.Printf("  %-12s side=%-2d qty=%s entry=%s\n", p.Symbol, p.Side, p.Qty, p.EntryPx)
	}
	if snap.LastError != "" {
		fmt.Printf("last error: %s\n", snap.LastError)
	}
	return nil
}

func cmdFlatten(cf *cmdFlags) error {
	if err := cf.parse(); err != nil {
		return err
	}
	cfgPath := cf.path()
	if !*cf.yes {
		fmt.Print("this sends reduceOnly flatten orders for ALL tracked positions. continue? [y/N] ")
		var answer string
		fmt.Scanln(&answer)
		if answer != "y" && answer != "Y" {
			return errors.New("aborted")
		}
	}
	ring := app.NewLogRing(100)
	app.SetupLogging(ring, "")
	cfg, err := loadRequired(cfgPath)
	if err != nil {
		return err
	}
	rt, err := app.New(cfgPath, cfg, ring)
	if err != nil {
		return err
	}
	defer rt.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	fmt.Println("sending reduceOnly flatten orders…")
	if err := rt.Flatten(ctx); err != nil {
		return err
	}
	fmt.Println("done — all tracked positions flattened")
	return nil
}
