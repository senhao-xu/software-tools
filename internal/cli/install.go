package cli

import (
	"bufio"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"xsh/internal/archiveinstall"
	"xsh/internal/exec"
	"xsh/internal/log"
)

// installAliases maps friendly names to the Debian-family package set they
// expand to. New aliases are one-line additions here.
var installAliases = map[string][]string{
	"python": {"python3", "python3-pip", "python-is-python3"},
	"nodejs": {"nodejs"}, // NodeSource repo, not distro apt; see installPreHooks.
}

// installPreHooks maps user-facing names to a shell snippet that must run
// before `apt-get install` (e.g. third-party repo setup). Names without an
// entry install straight from distro apt; new hooks are one-line additions
// here. Snippets run via `bash -c`, following the aptrepo curl|gpg pattern.
var installPreHooks = map[string]string{
	// A failed download must stop apt from installing from a stale NodeSource repo.
	"nodejs": "set -o pipefail && curl -fsSL https://deb.nodesource.com/setup_24.x | bash -",
}

// installReserved lists names owned by dedicated subcommands; `xsh install`
// refuses them so it never shadows `xsh docker` / `xsh k8s`.
var installReserved = map[string]string{
	"docker": "xsh docker",
	"k8s":    "xsh k8s",
}

// InstallOptions holds flags for `xsh install`.
type InstallOptions struct {
	NoUpdate bool
	Yes      bool
	Force    bool
}

// NewInstallCmd builds the archive and apt installer.
func NewInstallCmd() *cobra.Command {
	opts := &InstallOptions{}

	cmd := &cobra.Command{
		Use:   "install [name...]",
		Short: "Install Go, Java and Maven archives or apt packages",
		Long: `Install Go, Java and Maven from verified tar.gz archives without apt.
Other packages are installed with apt.

Aliases:
  go     -> Go ` + archiveinstall.GoVersion + ` (linux/amd64 and linux/arm64)
  python -> python3, python3-pip, python-is-python3
  nodejs -> nodejs (via the NodeSource 24.x repo)
  java   -> Oracle JDK 8u511 (linux/amd64)
  maven  -> Apache Maven ` + archiveinstall.MavenVersion + ` (requires Java 8+, or install java together)

Existing archive installations are detected before changes. Matching versions
are skipped. For other versions, choose whether to skip, install alongside,
set the new version as the login default, or cancel the entire batch.
Use --force to back up and replace a recognized target directory.

Unknown names pass through verbatim to apt-get install. Reserved names are
handled by their own subcommands: "docker" by "xsh docker" and "k8s" by
"xsh k8s"; run those instead.`,
		Example: `  xsh install go
  xsh install python nodejs
  xsh install -y java maven`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := resolveInstallPlan(args)
			if err != nil {
				return err
			}
			actions, ok := selectInstalls(cmd.InOrStdin(), cmd.ErrOrStderr(), plan, *opts, archiveinstall.Tool.Detect)
			if !ok {
				log.Info("cancelled by user")
				return nil
			}
			for _, action := range actions {
				if err := action.tool.Install(action.mode); err != nil {
					return fmt.Errorf("install %s: %w", action.tool.Name, err)
				}
			}
			if len(plan.packages) == 0 {
				return nil
			}

			pkgs := plan.packages
			// Flow: initial apt-get update -> ensure hook deps (if hooks) ->
			// run hooks -> post-hook update (if hooks) -> install.
			if !opts.NoUpdate {
				if err := exec.Run("apt-get", "update"); err != nil {
					return fmt.Errorf("apt-get update: %w", err)
				}
			}

			hooks := collectInstallPreHooks(args)

			// Hooks shell out to curl/gpg, which a fresh minimal Debian/Ubuntu
			// host may not have; install them first (mirrors aptrepo's
			// installRepoDeps). Skipped for hookless installs so `xsh install
			// python` pays no extra cost.
			if len(hooks) > 0 {
				if err := ensureInstallHooksDeps(); err != nil {
					return err
				}
			}

			for _, hook := range hooks {
				if err := exec.Run("bash", "-c", hook); err != nil {
					return fmt.Errorf("pre-install hook failed: %w", err)
				}
			}

			// Hooks may add apt sources; refresh the index so the install step
			// can see them. Independent of --no-update, which only skips the
			// initial update above.
			if needsPostHookUpdate(hooks) {
				if err := exec.Run("apt-get", "update"); err != nil {
					return fmt.Errorf("apt-get update (post-hook): %w", err)
				}
			}

			installArgs := append([]string{"install", "-y"}, pkgs...)
			if err := exec.Run("apt-get", installArgs...); err != nil {
				return fmt.Errorf("apt-get install: %w", err)
			}
			log.Info("install: done -- %s", strings.Join(pkgs, " "))
			return nil
		},
	}

	f := cmd.Flags()
	f.BoolVar(&opts.NoUpdate, "no-update", false, "skip the apt-get update step")
	f.BoolVarP(&opts.Yes, "yes", "y", false, "skip prompts and keep existing archive installations unless --force is set")
	f.BoolVar(&opts.Force, "force", false, "install requested archives as defaults and back up recognized target directories before replacing them")

	return cmd
}

type installPlan struct {
	archives []archiveinstall.Tool
	packages []string
}

// Resolve every argument before making changes. Java must precede Maven even
// when the request lists Maven first.
func resolveInstallPlan(args []string) (installPlan, error) {
	var plan installPlan
	seen := make(map[string]bool)
	for _, tool := range []archiveinstall.Tool{archiveinstall.Java, archiveinstall.Maven, archiveinstall.Go} {
		if slices.Contains(args, tool.Name) {
			plan.archives = append(plan.archives, tool)
			seen[tool.Name] = true
		}
	}
	for _, arg := range args {
		if hint, reserved := installReserved[arg]; reserved {
			return installPlan{}, fmt.Errorf("%q is handled by %q; run that command instead", arg, hint)
		}
		names, ok := installAliases[arg]
		if !ok {
			names = []string{arg}
		}
		for _, name := range names {
			if !seen[name] {
				seen[name] = true
				plan.packages = append(plan.packages, name)
			}
		}
	}
	return plan, nil
}

// collectInstallPreHooks returns the pre-install snippets (in first-seen
// order, deduplicated) for those user-supplied names that have one. Reserved
// and unknown names have no hooks; reserved names are rejected earlier by
// resolveInstallPlan.
func collectInstallPreHooks(args []string) []string {
	seen := make(map[string]bool)
	var hooks []string
	for _, arg := range args {
		hook, ok := installPreHooks[arg]
		if !ok || seen[arg] {
			continue
		}
		seen[arg] = true
		hooks = append(hooks, hook)
	}
	return hooks
}

// needsPostHookUpdate reports whether an `apt-get update` must run after the
// pre-install hooks: any hook may have added apt sources (e.g. NodeSource), and
// without a refresh `apt-get install` would not see the new packages. This is
// independent of the --no-update flag, which only governs the initial update.
func needsPostHookUpdate(hooks []string) bool {
	return len(hooks) > 0
}

// ensureInstallHooksDeps installs the helper packages the pre-install hooks
// shell out to (curl + gpg, plus ca-certificates for TLS). Mirrors aptrepo's
// installRepoDeps: runs `apt-get update` first so the install can resolve
// from a stale cache; that update may legitimately fail on hosts whose
// existing sources are broken (e.g. EOL distro) and is downgraded to a WARN.
func ensureInstallHooksDeps() error {
	log.Info("install: ensuring hook helper packages: ca-certificates, curl, gnupg")
	if err := exec.Run("apt-get", "update"); err != nil {
		log.Warn("apt-get update (pre-hooks): %v", err)
	}
	if err := exec.Run("apt-get", "install", "-y",
		"ca-certificates", "curl", "gnupg"); err != nil {
		return fmt.Errorf("apt-get install deps: %w", err)
	}
	return nil
}

type archiveAction struct {
	tool archiveinstall.Tool
	mode archiveinstall.Mode
}

// Resolve every conflict before the first download or apt command. A single
// reader preserves buffered answers across prompts, including piped input.
func selectInstalls(in io.Reader, out io.Writer, plan installPlan, opts InstallOptions,
	detect func(archiveinstall.Tool) []archiveinstall.Installation) ([]archiveAction, bool) {
	reader := bufio.NewReader(in)
	var actions []archiveAction
	var labels []string
	for _, tool := range plan.archives {
		found := detect(tool)
		match := false
		for _, item := range found {
			fmt.Fprintf(out, "Detected %s version %s at %s (%s)\n", tool.Name, strings.TrimPrefix(item.Version, "go"), item.Path, item.Source)
			match = match || item.Matches
		}
		mode := archiveinstall.Default
		switch {
		case opts.Force:
			mode = archiveinstall.Force
			labels = append(labels, tool.Label+" (force, back up existing target)")
		case len(found) == 0:
			labels = append(labels, tool.Label)
		case match || opts.Yes:
			fmt.Fprintf(out, "Keeping existing %s installation, skipping %s\n", tool.Name, tool.Label)
			continue
		default:
			switch chooseArchive(reader, out, tool.Label) {
			case "1":
				continue
			case "2":
				mode = archiveinstall.Alongside
			case "3":
				mode = archiveinstall.Activate
			default:
				return nil, false
			}
		}
		actions = append(actions, archiveAction{tool, mode})
	}
	labels = append(labels, plan.packages...)
	if len(labels) > 0 && !opts.Yes && !confirmInstall(reader, out, labels) {
		return nil, false
	}
	return actions, true
}

func chooseArchive(reader *bufio.Reader, out io.Writer, label string) string {
	fmt.Fprintf(out, "Target: %s\n", label)
	fmt.Fprintln(out, "  1. Skip and keep the existing version")
	fmt.Fprintln(out, "  2. Install alongside without changing the login profile")
	fmt.Fprintln(out, "  3. Install alongside and make it the login default")
	fmt.Fprintln(out, "  4. Cancel the entire installation")
	for attempt := 0; attempt < 3; attempt++ {
		fmt.Fprint(out, "Choose [1]: ")
		line, err := reader.ReadString('\n')
		if err != nil {
			return "4"
		}
		switch choice := strings.TrimSpace(line); choice {
		case "":
			return "1"
		case "1", "2", "3", "4":
			return choice
		}
		fmt.Fprintln(out, "Please enter 1, 2, 3 or 4.")
	}
	return "4"
}

func confirmInstall(reader *bufio.Reader, out io.Writer, pkgs []string) bool {
	fmt.Fprintf(out, "The following packages will be installed:\n  %s\n", strings.Join(pkgs, ", "))
	for attempt := 0; attempt < 3; attempt++ {
		fmt.Fprint(out, "Install? [Y/n]: ")
		line, err := reader.ReadString('\n')
		if err != nil {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "", "y", "yes":
			return true
		case "n", "no":
			return false
		}
		fmt.Fprintln(out, "  please answer Y (yes) or n (no)")
	}
	return false
}
