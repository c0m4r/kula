// Command kula-hub shows many Kula instances in one place: an overview of all,
// and the dashboard of any. See internal/hub.
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"kula"
	"kula/internal/cli"
	"kula/internal/config"
	"kula/internal/hub"
	"kula/internal/sandbox"
	"kula/internal/web"
)

// exampleConfig seeds a config file that -config names and that does not
// exist, as kula does with its own.
//
//go:embed config.example.yaml
var exampleConfig []byte

const defaultConfigPath = "kula-hub.yaml"

func usage(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Kula Hub v%s (beta) — many Kula instances in one place

Its settings, files and API may still change.

Usage:
  kula-hub [flags] [command]

Commands:
  serve          Start the hub (default)
  hash-password  Generate an Argon2 password hash for web.auth of the config

Flags, before or after the command:
  -config string  Path to configuration file (default %q)
  -h, --help      Show this help message
  -v, -version    Print the version and exit

`, kula.Version, defaultConfigPath)
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// options is a parsed command line.
type options struct {
	command     string
	config      string
	configGiven bool
	version     bool
}

func parse(args []string, stderr io.Writer) (options, error) {
	opts := options{command: "serve"}
	flags := flag.NewFlagSet("kula-hub", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { usage(stderr) }
	flags.StringVar(&opts.config, "config", defaultConfigPath, "")
	flags.BoolVar(&opts.version, "version", false, "")
	flags.BoolVar(&opts.version, "v", false, "")
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	if flags.NArg() > 0 {
		opts.command = flags.Arg(0)
		// The flags may follow the command as well.
		if err := flags.Parse(flags.Args()[1:]); err != nil {
			return opts, err
		}
	}
	flags.Visit(func(f *flag.Flag) { opts.configGiven = opts.configGiven || f.Name == "config" })
	if opts.command != "serve" && opts.command != "hash-password" {
		_, _ = fmt.Fprintf(stderr, "kula-hub: unknown command %q\n\n", opts.command)
		usage(stderr)
		return opts, errors.New("unknown command")
	}
	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "kula-hub: unexpected argument %q\n\n", flags.Arg(0))
		usage(stderr)
		return opts, errors.New("unexpected argument")
	}
	return opts, nil
}

func run(args []string, stdout, stderr io.Writer) int {
	opts, err := parse(args, stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	case opts.version:
		_, _ = fmt.Fprintf(stdout, "Kula Hub v%s (beta)\n", kula.Version)
		return 0
	}
	if opts.configGiven {
		if err := cli.SeedConfig(opts.config, exampleConfig); err != nil {
			log.Printf("Failed to load config: %v", err)
			return 1
		}
	}
	if opts.command == "hash-password" {
		return hashPassword(opts, stderr)
	}
	cfg, err := config.LoadHub(opts.config, opts.configGiven)
	if err != nil {
		log.Printf("Failed to load config: %v", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return serve(ctx, cfg, opts.config)
}

func hashPassword(opts options, stderr io.Writer) int {
	params, err := config.LoadHubArgon2(opts.config, opts.configGiven)
	if err != nil {
		log.Printf("Failed to load config: %v", err)
		return 1
	}
	password := cli.ReadPassword()
	if password == "" {
		_, _ = fmt.Fprintln(stderr, "kula-hub hash-password: the password is empty")
		return 1
	}
	web.PrintHashedPassword(password, params)
	return 0
}

// serve runs the hub until ctx ends, and returns the exit code.
func serve(ctx context.Context, cfg *config.HubConfig, configPath string) int {
	log.Printf("Kula Hub v%s (beta) starting...", kula.Version)

	// As for kula serve: a hardening layer, not a requirement.
	if err := sandbox.EnforceHub(configPath, cfg.Storage.Directory, cfg.Server(), cfg.Instances.CAFile); err != nil {
		log.Printf("Warning: Landlock sandbox not enforced, Kula Hub runs unconfined: %v", err)
	}
	h, err := hub.New(cfg, kula.Version)
	if err != nil {
		log.Printf("Failed to start: %v", err)
		return 1
	}
	if err := h.Listen(); err != nil {
		log.Printf("Web server error: %v", err)
		return 1
	}
	failed := make(chan error, 1)
	go func() {
		if err := h.Serve(); err != nil {
			failed <- err
		}
	}()
	h.Start()
	log.Printf("Kula Hub v%s started", kula.Version)

	code := 0
	select {
	case <-ctx.Done():
		log.Println("Shutting down...")
	case err := <-failed:
		log.Printf("Web server error: %v", err)
		code = 1
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.Shutdown(shutdown); err != nil {
		log.Printf("Web server shutdown error: %v", err)
	}
	return code
}
