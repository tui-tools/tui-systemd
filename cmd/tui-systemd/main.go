// Command tui-systemd is a terminal UI for systemd units. It shows what is
// loaded, what is running and what failed, and previews the exact command line
// of every change before running it.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/tui-tools/tui-kit/config"
	"github.com/tui-tools/tui-kit/theme"
	"github.com/tui-tools/tui-systemd/internal/systemd"
)

// toolName is the binary name, which is also the configuration directory:
// /etc/tui-systemd/config.toml and ~/.config/tui-systemd/config.toml.
const toolName = "tui-systemd"

// keyJournalLines is the configuration key for the journal backlog size.
const keyJournalLines = "journal_lines"

// version is stamped by the release build (-ldflags "-X main.version=…").
var version = "dev"

// defaults declares the configuration keys tui-systemd understands. Only these
// are read from the environment (TUI_SYSTEMD_SUDO, …).
func defaults() map[string]string {
	return map[string]string{
		config.KeySudo:  "sudo -n",
		config.KeyTheme: "",
		keyJournalLines: fmt.Sprint(systemd.DefaultJournalLines),
	}
}

// options holds the parsed command line.
type options struct {
	demo        bool
	check       bool
	report      bool
	filter      string
	themePath   string
	sudo        string
	showVersion bool
	// sudoSet records whether -sudo was passed, so `--sudo ""` can disable
	// escalation instead of reading as "not given".
	sudoSet bool
}

// parseFlags defines and reads the command line.
func parseFlags(args []string, out *os.File) (options, error) {
	var opts options
	fs := flag.NewFlagSet(toolName, flag.ContinueOnError)
	fs.SetOutput(out)
	fs.BoolVar(&opts.demo, "demo", false,
		"run against a sample machine, without touching the real one")
	fs.BoolVar(&opts.check, "check", false,
		"read the machine and print the parsed model as JSON, then exit "+
			"(no UI, no changes); exit 1 if the backend cannot be read")
	fs.BoolVar(&opts.report, "report", false, reportUsage)
	fs.StringVar(&opts.filter, "filter", "",
		"start with this filter; commas separate alternatives, e.g. \"nginx,docker.\"")
	fs.StringVar(&opts.themePath, "theme", "",
		"path to an Omarchy-style colors.toml (overrides the config file)")
	fs.StringVar(&opts.sudo, "sudo", "",
		"privilege escalation prefix, e.g. \"sudo -n\" or \"\" to disable")
	fs.BoolVar(&opts.showVersion, "version", false, "print the version and exit")
	fs.Usage = func() {
		_, _ = fmt.Fprintf(out, "tui-systemd — a terminal UI for systemd units\n\n"+
			"Usage:\n  tui-systemd [flags]\n\nFlags:\n")
		fs.PrintDefaults()
		_, _ = fmt.Fprintf(out, "\nConfiguration is read from %s, then %s, "+
			"then TUI_SYSTEMD_* in the environment.\n",
			config.SystemPathFor(toolName), config.UserPathFor(toolName))
	}
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "sudo" {
			opts.sudoSet = true
		}
	})
	return opts, nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, toolName+":", err)
		os.Exit(1)
	}
}

// run wires the configuration, the backend and the Bubble Tea program.
func run(args []string) error {
	opts, err := parseFlags(args, os.Stdout)
	if err != nil {
		// flag already printed the reason and the usage.
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if opts.showVersion {
		fmt.Println(toolName, version)
		return nil
	}

	cfg, err := config.Load(config.Options{Tool: toolName, Defaults: defaults()})
	if err != nil {
		return err
	}
	applyOverrides(&cfg, opts)

	// The configured theme is handed to the kit through the same variable the
	// user could set by hand, so precedence stays in one place. It is set
	// before the backend is built so --report can name the theme the UI would
	// have used even on a machine where no backend can be.
	if path := cfg.Theme(); path != "" {
		if err := os.Setenv("TUI_THEME", path); err != nil {
			return err
		}
	}

	// --report is the non-interactive path that must work everywhere. It
	// reads nothing and it survives a host with no systemd at all, because
	// "there is nothing here to drive" is one of the things a bug report has
	// to be able to say. So it comes before the backend is required.
	if opts.report {
		return runReport(cfg, opts, os.Stdout)
	}

	backend, err := pickBackend(cfg, opts)
	if err != nil {
		return err
	}

	// --check is the non-interactive path: it reads the machine and prints,
	// and never starts a terminal program.
	// The systemd version is probed once, here, and used by both paths: the
	// header shows it, the app gates its version-dependent views on it, and
	// --check reports it so the smoke test can record it.
	backendCompat := probeCompat(context.Background(), opts.demo)

	if opts.check {
		return runCheck(backend, backendCompat, os.Stdout)
	}

	// The unit file check reads Documentation= man pages unless told not to,
	// and fails on a machine that has none; --man=no exists from systemd 235.
	if real, ok := backend.(*systemd.Real); ok && backendCompat.Caps().Has(featureVerifyNoMan) {
		real.SkipManCheck()
	}
	// The check also reports on every host unit the staged ones pull in, and
	// a host whose vendor units use an option its systemd dropped makes that
	// noise on every run. --recursive-errors=no limits it to the staged units
	// and exists from systemd 250; below that the check sorts the lines by
	// path on its own (see systemd.verify).
	if real, ok := backend.(*systemd.Real); ok && backendCompat.Caps().Has(featureVerifyOwnErrors) {
		real.OwnErrorsOnly()
	}

	app := newApp(backend, theme.New(),
		cfg.Int(keyJournalLines, systemd.DefaultJournalLines), backendCompat)
	app.filter = opts.filter
	program := tea.NewProgram(app, tea.WithAltScreen())
	_, err = program.Run()
	return err
}

// applyOverrides folds the command line into the configuration, which is the
// last and highest-precedence layer.
func applyOverrides(cfg *config.Config, opts options) {
	if opts.themePath != "" {
		cfg.Set(config.KeyTheme, opts.themePath)
	}
	// An explicitly empty -sudo disables escalation, so the flag is applied
	// whenever it was passed, empty value included.
	if opts.sudoSet {
		cfg.Set(config.KeySudo, opts.sudo)
	}
}

// pickBackend returns the demo backend or the real one.
func pickBackend(cfg config.Config, opts options) (systemd.Backend, error) {
	if opts.demo {
		return systemd.NewFake(), nil
	}
	return systemd.New(cfg.SudoPrefix())
}
