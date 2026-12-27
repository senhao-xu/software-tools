package cli

import (
	"bufio"
	"fmt"
	"os"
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
  maven  -> Apache Maven 3.9.16 (requires Java 8+, or install java together)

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
			var labels []string
			for _, tool := range plan.archives {
				labels = append(labels, tool.Label)
			}
			labels = append(labels, plan.packages...)
			log.Info("install: resolved packages: %s", strings.Join(labels, ", "))

			if !opts.Yes {
				cont, err := confirmInstall(labels)
				if err != nil {
					return err
				}
				if !cont {
					log.Info("cancelled by user")
					return nil
				}
			}

			for _, tool := range plan.archives {
				if err := tool.Install(); err != nil {
					return fmt.Errorf("install %s: %w", tool.Name, err)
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
	f.BoolVarP(&opts.Yes, "yes", "y", false, "skip the install confirmation prompt")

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

// confirmInstall lists the resolved packages once and prompts [Y/n]. EOF or
// invalid input defaults to cancel, mirroring detect.Confirm conventions.
func confirmInstall(pkgs []string) (bool, error) {
	fmt.Fprintf(os.Stderr, "The following packages will be installed:\n  %s\n", strings.Join(pkgs, " "))

	reader := bufio.NewReader(os.Stdin)
	for attempt := 0; attempt < 3; attempt++ {
		fmt.Fprint(os.Stderr, "Install? [Y/n]: ")
		line, err := reader.ReadString('\n')
		if err != nil {
			// EOF / closed stdin: default to cancel.
			log.Warn("no input available (non-interactive?); use -y to skip the prompt")
			return false, nil
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "", "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
		fmt.Fprintln(os.Stderr, "  please answer Y (yes) or n (no)")
	}
	log.Warn("no valid answer after 3 attempts, defaulting to cancel")
	return false, nil
}
