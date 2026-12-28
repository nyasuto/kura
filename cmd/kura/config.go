package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"
)

const (
	defaultAddr      = "127.0.0.1:8090" // moz-server uses 8080
	defaultMaxObject = 1 << 30

	defaultCheckInterval = 24 * time.Hour
	defaultSweepInterval = time.Hour

	maxKeyFile = 4096
)

type serveConfig struct {
	addr      string
	dataDir   string
	key       string // Clients send it as "Authorization: Bearer <key>"
	maxObject int64  // Size limit of one object in bytes

	checkInterval time.Duration
	sweepInterval time.Duration
}

// parseServeConfig reads the options of "kura serve" and the files they name.
// Help goes to help.
func parseServeConfig(args []string, help io.Writer) (serveConfig, error) {
	var config serveConfig
	flags := newFlagSet("serve")
	dataFlag(flags, &config.dataDir)
	flags.StringVar(&config.addr, "addr", defaultAddr,
		"address to listen on; use :8090 to accept connections from other machines")
	keyFile := flags.String("key-file", "",
		"file with the key that clients must send as \"Authorization: Bearer KEY\" (required)")
	flags.Int64Var(&config.maxObject, "max-object", defaultMaxObject, "size limit of one object in bytes")
	flags.DurationVar(&config.checkInterval, "check-interval", defaultCheckInterval,
		"time from one check of all objects to the next; the first one runs at the start")
	flags.DurationVar(&config.sweepInterval, "sweep-interval", defaultSweepInterval,
		"time from one removal of unused contents to the next; the first one runs at the start")

	if err := parseFlags(flags, args, help); err != nil {
		return serveConfig{}, err
	}
	if *keyFile == "" {
		return serveConfig{}, usageError{errors.New("-key-file is required")}
	}
	if config.maxObject <= 0 {
		return serveConfig{}, usageError{fmt.Errorf("-max-object must be positive: %d", config.maxObject)}
	}
	if config.checkInterval <= 0 {
		return serveConfig{}, usageError{fmt.Errorf("-check-interval must be positive: %v", config.checkInterval)}
	}
	if config.sweepInterval <= 0 {
		return serveConfig{}, usageError{fmt.Errorf("-sweep-interval must be positive: %v", config.sweepInterval)}
	}
	if _, port, err := net.SplitHostPort(config.addr); err != nil {
		return serveConfig{}, usageError{fmt.Errorf("invalid -addr: %w", err)}
	} else if port == "" { // Would listen on a random port
		return serveConfig{}, usageError{fmt.Errorf("invalid -addr %q: missing port", config.addr)}
	} else if _, err := net.LookupPort("tcp", port); err != nil {
		return serveConfig{}, usageError{fmt.Errorf("invalid -addr: %w", err)}
	}

	key, err := readKey(*keyFile)
	if err != nil {
		return serveConfig{}, err
	}
	config.key = key
	return config, nil
}

// parseCheckConfig reads the options of "kura check" and returns the data
// directory.
func parseCheckConfig(args []string, help io.Writer) (dataDir string, err error) {
	flags := newFlagSet("check")
	dataFlag(flags, &dataDir)
	if err := parseFlags(flags, args, help); err != nil {
		return "", err
	}
	return dataDir, nil
}

func newFlagSet(command string) *flag.FlagSet {
	flags := flag.NewFlagSet("kura "+command, flag.ContinueOnError)
	flags.SetOutput(io.Discard) // run reports the error
	return flags
}

func dataFlag(flags *flag.FlagSet, dataDir *string) {
	flags.StringVar(dataDir, "data", "", "directory that holds the objects; it must exist (required)")
}

// parseFlags parses args, which must set -data and consist of flags only.
func parseFlags(flags *flag.FlagSet, args []string, help io.Writer) error {
	err := flags.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		_, _ = fmt.Fprintf(help, "Usage of %s:\n", flags.Name())
		flags.SetOutput(help)
		flags.PrintDefaults()
		return err
	case err != nil:
		return usageError{err}
	case flags.NArg() > 0:
		return usageError{fmt.Errorf("unexpected argument: %s", flags.Arg(0))}
	case flags.Lookup("data").Value.String() == "":
		return usageError{errors.New("-data is required")}
	}
	return nil
}

// readKey returns the key in the file at path without the trailing line break.
func readKey(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("failed to read key file: %w", err)
	}
	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(io.LimitReader(file, maxKeyFile+1))
	if err != nil {
		return "", fmt.Errorf("failed to read key file: %w", err)
	}
	if len(data) > maxKeyFile {
		return "", fmt.Errorf("key file is larger than %d bytes: %s", maxKeyFile, path)
	}
	key := strings.TrimRight(string(data), "\r\n")
	if strings.TrimSpace(key) == "" {
		return "", fmt.Errorf("key file is empty: %s", path)
	}
	// Clients could not send such a key in a header
	if strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", fmt.Errorf("key file must hold one line of printable ASCII without spaces: %s", path)
	}
	return key, nil
}
